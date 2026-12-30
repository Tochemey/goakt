// MIT License
//
// Copyright (c) 2022-2026 GoAkt Team
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in all
// copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
// SOFTWARE.

package actor

import (
	"context"
	"runtime"
	"sync/atomic"

	gerrors "github.com/tochemey/goakt/v4/errors"
)

// boundedSlot is one cell of a BoundedMailbox. Like a slot of the default
// mailbox, it holds a Tell as values, so a local Tell takes no pooled
// ReceiveContext, and a message that needs a full context (an Ask, a remote
// message, a stash replay) in received. It fills one 64-byte cache line.
type boundedSlot struct {
	// position hands the slot over. It equals a producer's position when the
	// slot is free for that producer, and one more once the message is stored.
	position atomic.Uint64
	// received is the context of a message that came in through Enqueue, nil
	// for a message stored as values.
	received *ReceiveContext
	// ctx is the send context of a value message.
	ctx context.Context
	// message is the payload of a value message.
	message any
	// sender is the sender of a value message.
	sender *PID
	// self is the actor a value message is for. It is stored with the message
	// because the mailbox is created before the actor it belongs to.
	self *PID
}

// BoundedMailbox is a bounded, blocking multi-producer, single-consumer (MPSC)
// mailbox backed by a fixed ring of slots, after Dmitry Vyukov's bounded queue.
//
// Characteristics
//   - Bounded capacity: the queue has a fixed size, the requested capacity
//     rounded up to the next power of two, and at least two
//     (NewBoundedMailbox(10) holds 16 messages).
//   - Blocking enqueue for local senders: Enqueue blocks when the mailbox is
//     full until space becomes available or the mailbox is disposed. The
//     sender's goroutine spins meanwhile; when the sender is an actor, that is
//     a dispatcher worker.
//   - Non-blocking enqueue for remote messages: a message that arrived over
//     remoting is refused with ErrMailboxFull when the mailbox is full, like a
//     NonBlockingBoundedMailbox, and the runtime routes it to dead letters. Its
//     producer is the connection's inbound dispatcher, and blocking it would
//     stall every receiver sharing the connection.
//   - Non-blocking dequeue: Dequeue returns nil when the mailbox is empty, as
//     the dispatcher requires.
//   - No allocation per message: a local Tell is stored as values in the ring,
//     and a message that travels in a context has that context recycled.
//
// - Concurrency: safe for multiple producers (MPSC) and a single consumer.
// - FIFO ordering: messages are dequeued in the order they were enqueued.
//
// Use this mailbox when you want strict, blocking backpressure with bounded
// capacity. The zero value is not usable; construct it with NewBoundedMailbox.
type BoundedMailbox struct {
	// slots and mask never change after construction, and disposed changes
	// once, so producers and the consumer share their cache line.
	slots    []boundedSlot
	mask     uint64
	disposed atomic.Bool
	_        CacheLinePadding
	// enqueuePos is the position the next producer claims.
	enqueuePos atomic.Uint64
	_          CacheLinePadding
	// dequeuePos is the position the consumer reads next. Only the consumer
	// writes it; it is atomic because Len and IsEmpty may run elsewhere.
	dequeuePos atomic.Uint64
	// held is the pooled context the previous Dequeue returned, recycled by the
	// next one. Consumer only.
	held *ReceiveContext
	// turnContext is handed out for every message stored as values, refilled
	// each time. Consumer only.
	turnContext ReceiveContext
}

// enforce compilation error
var _ Mailbox = (*BoundedMailbox)(nil)

// NewBoundedMailbox creates a new bounded, blocking mailbox with the given
// capacity. Capacity must be a positive integer, and is rounded up to the next
// power of two, with a minimum of two.
//
// Behavior
//   - When the mailbox reaches capacity, Enqueue blocks a local sender until
//     space becomes available (or the mailbox is disposed) and refuses a
//     message that arrived over remoting with ErrMailboxFull.
//   - When the mailbox is empty, Dequeue returns nil.
func NewBoundedMailbox(capacity int) *BoundedMailbox {
	size := nextPowerOfTwo(capacity)
	slots := make([]boundedSlot, size)
	for i := range slots {
		slots[i].position.Store(uint64(i))
	}

	return &BoundedMailbox{
		slots: slots,
		mask:  size - 1,
	}
}

// Enqueue inserts a message into the mailbox.
//
// Semantics
//   - A message from a local sender blocks when the mailbox is full until
//     space is available or the mailbox is disposed.
//   - A message that arrived over remoting never blocks: when the mailbox is
//     full it is refused with ErrMailboxFull, and the runtime routes it to
//     dead letters and repays its credit. Blocking here would hold the
//     connection's inbound dispatcher, and with it every receiver sharing
//     the connection.
//   - Returns ErrMailboxDisposed when the mailbox has been disposed.
//
// Concurrency
// - Safe for concurrent producers.
func (mailbox *BoundedMailbox) Enqueue(msg *ReceiveContext) error {
	return mailbox.enqueueFrom(msg, nil)
}

// Dequeue removes and returns the next message from the mailbox, or nil when
// the mailbox is empty. It never blocks: a message whose producer has claimed a
// slot but not finished writing it is not there yet.
//
// The returned context is valid until the next Dequeue, which reuses it. The
// caller must not keep or release it.
//
// Semantics
//   - FIFO order is preserved.
//
// Concurrency
// - Intended for a single consumer.
func (mailbox *BoundedMailbox) Dequeue() (msg *ReceiveContext) {
	if held := mailbox.held; held != nil {
		mailbox.held = nil
		recycleContext(held)
	}

	position := mailbox.dequeuePos.Load()
	slot := &mailbox.slots[position&mailbox.mask]
	if slot.position.Load() != position+1 {
		return nil
	}

	if msg = slot.received; msg != nil {
		slot.received = nil
		mailbox.held = msg
	} else {
		msg = &mailbox.turnContext
		msg.reuse(slot.ctx, slot.sender, slot.self, slot.message)
		slot.ctx, slot.message, slot.sender = nil, nil, nil
	}

	// The position moves first, so Len never exceeds the capacity: a producer
	// can claim the slot again only after the store that follows.
	mailbox.dequeuePos.Store(position + 1)
	slot.position.Store(position + uint64(len(mailbox.slots)))
	return msg
}

// IsEmpty reports whether the mailbox currently has no messages.
// This check is a snapshot and may change immediately under concurrency.
func (mailbox *BoundedMailbox) IsEmpty() bool {
	return mailbox.Len() == 0
}

// Len returns the current number of messages in the mailbox.
// The value is a snapshot and may change immediately after the call under
// concurrency.
func (mailbox *BoundedMailbox) Len() int64 {
	// The consumer's position is read first: it never passes the producers',
	// so the difference is never negative.
	dequeued := mailbox.dequeuePos.Load()
	return int64(mailbox.enqueuePos.Load() - dequeued)
}

// Dispose makes every later Enqueue fail with ErrMailboxDisposed and unblocks
// the senders waiting for room, whose Enqueue fails too. It is final. The actor
// calls it on a terminal stop only, not when it restarts.
func (mailbox *BoundedMailbox) Dispose() {
	mailbox.disposed.Store(true)
}

// enqueueFrom is Enqueue for a sender that may be running a turn on turnWorker,
// nil when it is not (see claim).
func (mailbox *BoundedMailbox) enqueueFrom(msg *ReceiveContext, turnWorker *worker) error {
	slot, position, err := mailbox.claim(msg.remote, turnWorker)
	if err != nil {
		return err
	}

	slot.received = msg
	slot.position.Store(position + 1)
	return nil
}

// put appends a message for self stored as values: the send context, the sender
// and the payload. It is the path of a local Tell, and waits for room as Enqueue
// does. turnWorker is as in enqueueFrom.
func (mailbox *BoundedMailbox) put(ctx context.Context, sender, self *PID, message any, turnWorker *worker) error {
	slot, position, err := mailbox.claim(false, turnWorker)
	if err != nil {
		return err
	}

	slot.ctx = ctx
	slot.message = message
	slot.sender = sender
	slot.self = self
	slot.position.Store(position + 1)
	return nil
}

// claim reserves the next free slot for the calling producer and returns it with
// its position; the caller writes the slot and publishes it by storing the
// position plus one. When the mailbox is full a remote message is refused and a
// local one waits.
//
// Before a sender running a turn on turnWorker waits, the actor in that worker's
// run-next slot is handed to another worker: it may be the very actor whose
// mailbox is full, and the worker cannot run it while the sender occupies it.
//
// A producer that loses a slot to another one yields its processor before it
// tries again. Retrying at once makes many senders fight over enqueuePos, and
// with eight of them a send then takes several times longer.
func (mailbox *BoundedMailbox) claim(remote bool, turnWorker *worker) (*boundedSlot, uint64, error) {
	for {
		if mailbox.disposed.Load() {
			return nil, 0, gerrors.ErrMailboxDisposed
		}

		position := mailbox.enqueuePos.Load()
		slot := &mailbox.slots[position&mailbox.mask]
		free := int64(slot.position.Load() - position)
		if free == 0 && mailbox.enqueuePos.CompareAndSwap(position, position+1) {
			return slot, position, nil
		}

		// The slot still holds the message stored one lap ago. The length is
		// checked too, so a remote message is not refused in the moment between
		// the consumer taking a message and freeing its slot.
		if free < 0 {
			if remote && mailbox.Len() >= int64(len(mailbox.slots)) {
				return nil, 0, gerrors.ErrMailboxFull
			}

			if turnWorker != nil {
				turnWorker.handoffRunnext()
			}
		}

		runtime.Gosched()
	}
}
