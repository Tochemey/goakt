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
	"sync/atomic"
	"unsafe"
)

// linkedQueue is a lock-free multi-producer, single-consumer (MPSC) FIFO queue of
// envelopes, each held by a node linked to the next. An empty one holds
// a single node and nothing else, so it serves where many queues exist and most
// are short: the stash of an actor and the per-sender queues of an
// UnboundedFairMailbox.
//
// The zero value is not usable; always construct via newLinkedQueue.
//
// Reference: Dmitry Vyukov's intrusive MPSC node-based queue.
type linkedQueue struct {
	// head is the node the consumer reads next, or stub. Only the consumer
	// moves it; it is atomic because IsEmpty may run elsewhere.
	head unsafe.Pointer // *envelopeNode
	// stub stands in the queue when it holds no message, so that producers always
	// find a node to link to.
	stub *envelopeNode
	_    CacheLinePadding
	// tail is the node enqueued last. The pads keep it off the consumer's line.
	tail unsafe.Pointer // *envelopeNode
	// nodes is where producers take a node.
	nodes *spareRing[envelopeNode]
	_     [48]byte
}

// newLinkedQueue returns a new, empty linkedQueue.
func newLinkedQueue() *linkedQueue {
	stub := new(envelopeNode)
	return &linkedQueue{
		head:  unsafe.Pointer(stub),
		stub:  stub,
		tail:  unsafe.Pointer(stub),
		nodes: nextEnvelopeNodeRing(),
	}
}

// Enqueue appends msg to the tail of the queue. Safe to call concurrently from
// multiple producers.
func (x *linkedQueue) Enqueue(msg Envelope) {
	node := x.nodes.pop()
	if node == nil {
		node = &envelopeNode{home: x.nodes}
	}

	node.envelope = msg
	x.link(node)
}

// Dequeue removes and returns the next message. ok is false when there is none that
// can be taken: the queue is empty, or a producer is still linking the node behind
// the next one. Must be called from a single consumer goroutine.
func (x *linkedQueue) Dequeue() (msg Envelope, ok bool) {
	first := (*envelopeNode)(atomic.LoadPointer(&x.head))
	next := atomic.LoadPointer(&first.next)

	if first == x.stub {
		if next == nil {
			return Envelope{}, false
		}

		first = (*envelopeNode)(next)
		atomic.StorePointer(&x.head, next)
		next = atomic.LoadPointer(&first.next)
	}

	// The last node can leave only once another one stands behind it.
	if next == nil {
		if atomic.LoadPointer(&x.tail) != unsafe.Pointer(first) {
			return Envelope{}, false
		}

		x.link(x.stub)
		if next = atomic.LoadPointer(&first.next); next == nil {
			return Envelope{}, false
		}
	}

	atomic.StorePointer(&x.head, next)
	msg = first.envelope
	first.envelope = Envelope{}
	first.home.push(first)
	return msg, true
}

// IsEmpty reports whether the queue currently holds no message. The result is a
// racy snapshot.
func (x *linkedQueue) IsEmpty() bool {
	return atomic.LoadPointer(&x.head) == unsafe.Pointer(x.stub) && atomic.LoadPointer(&x.stub.next) == nil
}

// link makes node, which must not be in any queue, the last one.
func (x *linkedQueue) link(node *envelopeNode) {
	atomic.StorePointer(&node.next, nil)
	prev := (*envelopeNode)(atomic.SwapPointer(&x.tail, unsafe.Pointer(node)))
	atomic.StorePointer(&prev.next, unsafe.Pointer(node))
}
