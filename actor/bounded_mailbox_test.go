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
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gerrors "github.com/tochemey/goakt/v4/errors"
	"github.com/tochemey/goakt/v4/internal/pause"
)

func TestBoundedMailbox(t *testing.T) {
	mailbox := NewBoundedMailbox(20)
	assert.Nil(t, mailbox.Dequeue())
	for range 20 {
		require.NoError(t, mailbox.Enqueue(&ReceiveContext{}))
	}
	assert.False(t, mailbox.IsEmpty())
	dequeue := mailbox.Dequeue()
	require.NotNil(t, dequeue)
	assert.EqualValues(t, 19, mailbox.Len())
	counter := 19
	for counter > 0 {
		mailbox.Dequeue()
		counter--
	}
	assert.True(t, mailbox.IsEmpty())
	mailbox.Dispose()
	err := mailbox.Enqueue(&ReceiveContext{})
	require.ErrorIs(t, err, gerrors.ErrMailboxDisposed)
}

// TestBoundedMailboxEnqueueRemoteMessage pins the one case where Enqueue does
// not block: a message that arrived over remoting is refused with
// ErrMailboxFull when the mailbox is full, queued while there is room, and
// fails once the mailbox is disposed. TestBoundedMailboxEnqueueBlocksLocalSender
// pins that a local sender still blocks.
func TestBoundedMailboxEnqueueRemoteMessage(t *testing.T) {
	remote := func() *ReceiveContext { return &ReceiveContext{remote: true} }

	t.Run("With room", func(t *testing.T) {
		mailbox := NewBoundedMailbox(2)
		require.NoError(t, mailbox.Enqueue(remote()))
		require.NoError(t, mailbox.Enqueue(remote()))
		assert.EqualValues(t, 2, mailbox.Len())
	})

	t.Run("With a full mailbox", func(t *testing.T) {
		mailbox := NewBoundedMailbox(2)
		require.NoError(t, mailbox.Enqueue(&ReceiveContext{}))
		require.NoError(t, mailbox.Enqueue(remote()))

		err := mailbox.Enqueue(remote())
		require.ErrorIs(t, err, gerrors.ErrMailboxFull)
		assert.EqualValues(t, 2, mailbox.Len())

		require.NotNil(t, mailbox.Dequeue())
		require.NoError(t, mailbox.Enqueue(remote()))
		assert.EqualValues(t, 2, mailbox.Len())
	})

	t.Run("With a disposed mailbox", func(t *testing.T) {
		mailbox := NewBoundedMailbox(2)
		mailbox.Dispose()

		err := mailbox.Enqueue(remote())
		require.ErrorIs(t, err, gerrors.ErrMailboxDisposed)
	})
}

// TestBoundedMailboxEnqueueBlocksLocalSender pins the blocking contract for
// a local sender: an Enqueue into a full mailbox does not return until the
// consumer frees a slot.
func TestBoundedMailboxEnqueueBlocksLocalSender(t *testing.T) {
	mailbox := NewBoundedMailbox(2)
	require.NoError(t, mailbox.Enqueue(&ReceiveContext{}))
	require.NoError(t, mailbox.Enqueue(&ReceiveContext{}))

	returned := make(chan error, 1)

	go func() {
		returned <- mailbox.Enqueue(&ReceiveContext{})
	}()

	pause.For(100 * time.Millisecond)

	select {
	case err := <-returned:
		t.Fatalf("a local Enqueue into a full mailbox must block, returned %v", err)
	default:
	}

	require.NotNil(t, mailbox.Dequeue())

	require.Eventually(t, func() bool {
		select {
		case err := <-returned:
			require.NoError(t, err)
			return true
		default:
			return false
		}
	}, time.Second, 10*time.Millisecond, "the blocked Enqueue must return once a slot frees")

	assert.EqualValues(t, 2, mailbox.Len())
}

// TestBoundedMailboxEnqueueRemoteUnderContention pins that a remote message
// is refused only by a full mailbox, never by losing the race for a slot to
// another producer: local producers and a remote one fill a mailbox that
// never reaches capacity, and every remote Enqueue must succeed.
func TestBoundedMailboxEnqueueRemoteUnderContention(t *testing.T) {
	const (
		capacity     = 1 << 16
		localSenders = 3
		perSender    = 10_000
	)

	mailbox := NewBoundedMailbox(capacity)

	var wg sync.WaitGroup
	wg.Add(localSenders)

	for range localSenders {
		go func() {
			defer wg.Done()

			for range perSender {
				_ = mailbox.Enqueue(&ReceiveContext{})
			}
		}()
	}

	refused := 0

	for range perSender {
		if err := mailbox.Enqueue(&ReceiveContext{remote: true}); err != nil {
			refused++
		}
	}

	wg.Wait()

	assert.Zero(t, refused, "a remote message must not be refused while the mailbox has room")
	assert.EqualValues(t, (localSenders+1)*perSender, mailbox.Len())
}

// TestBoundedMailboxEnqueueFrom verifies the enqueue of a sender running a
// turn: it hands the actor in the worker's run-next slot to another worker
// before it waits for room, and only then. The dispatcher is not started, so
// nothing else moves the actor out of the slot.
func TestBoundedMailboxEnqueueFrom(t *testing.T) {
	newTurnWorker := func(t *testing.T) (*worker, *localQueue) {
		t.Helper()
		pool := newDispatcher(2, dispatcherThroughput)
		t.Cleanup(pool.signalStop)
		turnWorker := pool.workers[0]
		turnWorker.scheduleLocal(NewMockSchedulable(1))
		return turnWorker, pool.readyQueue.locals[0]
	}

	t.Run("With room the run-next slot is left alone", func(t *testing.T) {
		turnWorker, local := newTurnWorker(t)
		mailbox := NewBoundedMailbox(2)

		require.NoError(t, mailbox.enqueueFrom(&ReceiveContext{}, turnWorker))
		require.EqualValues(t, 1, mailbox.Len())
		require.True(t, local.runnextSet.Load())
		require.Zero(t, local.length())
	})

	t.Run("With a full mailbox the slot is handed off before the wait", func(t *testing.T) {
		turnWorker, local := newTurnWorker(t)
		mailbox := NewBoundedMailbox(2)
		require.NoError(t, mailbox.Enqueue(&ReceiveContext{}))
		require.NoError(t, mailbox.Enqueue(&ReceiveContext{}))

		returned := make(chan error, 1)

		go func() {
			returned <- mailbox.enqueueFrom(&ReceiveContext{}, turnWorker)
		}()

		require.Eventually(t, func() bool { return local.length() == 1 }, time.Second, time.Millisecond,
			"the actor must leave the slot while the send waits")
		require.False(t, local.runnextSet.Load())
		require.Empty(t, returned, "the send must still be waiting for room")

		require.NotNil(t, mailbox.Dequeue())

		select {
		case err := <-returned:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("the waiting send must return once a slot frees")
		}

		require.EqualValues(t, 2, mailbox.Len())
	})

	t.Run("With a remote message a full mailbox refuses and hands off nothing", func(t *testing.T) {
		turnWorker, local := newTurnWorker(t)
		mailbox := NewBoundedMailbox(2)
		require.NoError(t, mailbox.Enqueue(&ReceiveContext{}))
		require.NoError(t, mailbox.Enqueue(&ReceiveContext{}))

		err := mailbox.enqueueFrom(&ReceiveContext{remote: true}, turnWorker)
		require.ErrorIs(t, err, gerrors.ErrMailboxFull)
		require.True(t, local.runnextSet.Load())
	})

	t.Run("With a disposed mailbox it fails and hands off nothing", func(t *testing.T) {
		turnWorker, local := newTurnWorker(t)
		mailbox := NewBoundedMailbox(2)
		mailbox.Dispose()

		require.ErrorIs(t, mailbox.enqueueFrom(&ReceiveContext{}, turnWorker), gerrors.ErrMailboxDisposed)
		require.True(t, local.runnextSet.Load())
	})
}

// TestBoundedMailboxCapacity verifies that the capacity is rounded up to a power
// of two, with a minimum of two, and that a full mailbox holds exactly that many.
func TestBoundedMailboxCapacity(t *testing.T) {
	for requested, capacity := range map[int]int{-1: 2, 0: 2, 1: 2, 2: 2, 3: 4, 10: 16, 16: 16} {
		mailbox := NewBoundedMailbox(requested)
		for range capacity {
			require.NoError(t, mailbox.Enqueue(&ReceiveContext{remote: true}))
		}

		require.ErrorIs(t, mailbox.Enqueue(&ReceiveContext{remote: true}), gerrors.ErrMailboxFull, "requested %d", requested)
		require.EqualValues(t, capacity, mailbox.Len())
	}
}

// TestBoundedMailboxPut verifies a message stored as values: it comes out in the
// mailbox's own context with what the sender gave, in order with the messages
// that travel in a context, and the slot keeps no reference to it.
func TestBoundedMailboxPut(t *testing.T) {
	ctx := context.WithValue(context.Background(), mailboxTestCtxKey{}, "v")
	sender, self := &PID{}, &PID{}

	t.Run("hands the values over and clears the slot", func(t *testing.T) {
		mailbox := NewBoundedMailbox(2)
		require.NoError(t, mailbox.put(ctx, sender, self, "first", nil))

		received := mailbox.Dequeue()
		require.Same(t, &mailbox.turnContext, received)
		require.Equal(t, "first", received.Message())
		require.Same(t, sender, received.Sender())
		require.Same(t, self, received.Self())
		require.Equal(t, "v", received.Context().Value(mailboxTestCtxKey{}))
		require.Nil(t, mailbox.slots[0].message)
		require.Nil(t, mailbox.slots[0].ctx)
		require.Nil(t, mailbox.slots[0].sender)
		require.True(t, mailbox.IsEmpty())
	})

	t.Run("keeps its order with enqueued contexts, lap after lap", func(t *testing.T) {
		mailbox := NewBoundedMailbox(4)
		for lap := range 10 {
			require.NoError(t, mailbox.put(ctx, sender, self, lap, nil))
			require.NoError(t, mailbox.Enqueue(&ReceiveContext{message: -lap}))
			require.NoError(t, mailbox.put(ctx, sender, self, lap+100, nil))

			require.Equal(t, lap, mailbox.Dequeue().Message())
			require.Equal(t, -lap, mailbox.Dequeue().Message())
			require.Equal(t, lap+100, mailbox.Dequeue().Message())
			require.Nil(t, mailbox.Dequeue())
		}
	})

	t.Run("fails on a disposed mailbox", func(t *testing.T) {
		mailbox := NewBoundedMailbox(2)
		mailbox.Dispose()
		require.ErrorIs(t, mailbox.put(ctx, sender, self, "late", nil), gerrors.ErrMailboxDisposed)
		require.True(t, mailbox.IsEmpty())
	})

	t.Run("allocates nothing", func(t *testing.T) {
		require.EqualValues(t, 64, unsafe.Sizeof(boundedSlot{}), "a slot fills one cache line")
		mailbox := NewBoundedMailbox(4)
		require.Zero(t, testing.AllocsPerRun(1000, func() {
			_ = mailbox.put(ctx, sender, self, "message", nil)
			_ = mailbox.Dequeue()
		}))
	})
}

// TestBoundedMailboxRecyclesTheHeldContext verifies that a context handed out by
// Dequeue stays intact until the next Dequeue, which resets it for reuse.
func TestBoundedMailboxRecyclesTheHeldContext(t *testing.T) {
	mailbox := NewBoundedMailbox(2)
	message := &ReceiveContext{message: "held"}
	require.NoError(t, mailbox.Enqueue(message))

	require.Same(t, message, mailbox.Dequeue())
	require.Equal(t, "held", message.message)
	require.Same(t, message, mailbox.held)

	require.Nil(t, mailbox.Dequeue())
	require.Nil(t, mailbox.held)
	require.Nil(t, message.message)
}

// TestBoundedMailboxDequeueSkipsAnUnpublishedSlot verifies that Dequeue does not
// wait for a producer that has claimed a slot and not stored its message yet.
func TestBoundedMailboxDequeueSkipsAnUnpublishedSlot(t *testing.T) {
	mailbox := NewBoundedMailbox(2)
	slot, position, err := mailbox.claim(false, nil)
	require.NoError(t, err)

	require.Nil(t, mailbox.Dequeue())
	require.False(t, mailbox.IsEmpty(), "a claimed slot counts, so the turn comes back for it")

	slot.received = &ReceiveContext{message: "late"}
	slot.position.Store(position + 1)
	require.Equal(t, "late", mailbox.Dequeue().Message())
}

// TestBoundedMailboxDisposeUnblocksSenders verifies that senders waiting for room
// return with an error once the mailbox is disposed.
func TestBoundedMailboxDisposeUnblocksSenders(t *testing.T) {
	mailbox := newFullBoundedMailbox(t)
	failures := make(chan error, 2)

	go func() { failures <- mailbox.Enqueue(&ReceiveContext{}) }()
	go func() { failures <- mailbox.put(context.Background(), nil, nil, "message", nil) }()

	pause.For(20 * time.Millisecond)
	require.Empty(t, failures)
	mailbox.Dispose()

	for range 2 {
		select {
		case err := <-failures:
			require.ErrorIs(t, err, gerrors.ErrMailboxDisposed)
		case <-time.After(5 * time.Second):
			t.Fatal("a waiting sender must return once the mailbox is disposed")
		}
	}
}

// TestBoundedMailboxConcurrentProducers verifies that producers which keep
// filling a small mailbox lose and duplicate nothing, and that each one's
// messages come out in order, stored as values or in contexts.
func TestBoundedMailboxConcurrentProducers(t *testing.T) {
	const (
		producers   = 8
		perProducer = 5_000
	)

	type numbered struct{ producer, sequence int }

	mailbox := NewBoundedMailbox(8)

	for producer := range producers {
		go func() {
			for sequence := range perProducer {
				if message := (numbered{producer, sequence}); sequence%2 == 0 {
					_ = mailbox.put(context.Background(), nil, nil, message, nil)
				} else {
					_ = mailbox.Enqueue(&ReceiveContext{message: message})
				}
			}
		}()
	}

	var next [producers]int
	deadline := time.Now().Add(30 * time.Second)

	for handled := 0; handled < producers*perProducer; {
		received := mailbox.Dequeue()
		if received == nil {
			require.True(t, time.Now().Before(deadline), "lost messages: %d handled", handled)
			runtime.Gosched()
			continue
		}

		message := received.Message().(numbered)
		require.Equal(t, next[message.producer], message.sequence)
		next[message.producer]++
		handled++
	}

	require.True(t, mailbox.IsEmpty())
}
