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
	assert.Nil(t, dequeueContext(mailbox))
	for range 20 {
		require.NoError(t, enqueueContext(mailbox, &ReceiveContext{}))
	}
	assert.False(t, mailbox.IsEmpty())
	dequeue := dequeueContext(mailbox)
	require.NotNil(t, dequeue)
	assert.EqualValues(t, 19, mailbox.Len())
	counter := 19
	for counter > 0 {
		dequeueContext(mailbox)
		counter--
	}
	assert.True(t, mailbox.IsEmpty())
	mailbox.Dispose()
	err := enqueueContext(mailbox, &ReceiveContext{})
	require.ErrorIs(t, err, gerrors.ErrMailboxDisposed)
}

// TestBoundedMailboxEnqueueRemoteMessage pins the one case where Enqueue does
// not block: a message that arrived over remoting is refused with
// ErrMailboxFull when the mailbox is full, queued while there is room, and
// fails once the mailbox is disposed. TestBoundedMailboxEnqueueBlocksLocalSender
// pins that a local sender still blocks.
func TestBoundedMailboxEnqueueRemoteMessage(t *testing.T) {
	t.Run("With room", func(t *testing.T) {
		mailbox := NewBoundedMailbox(2)
		require.NoError(t, enqueueRemote(mailbox, nil))
		require.NoError(t, enqueueRemote(mailbox, nil))
		assert.EqualValues(t, 2, mailbox.Len())
	})

	t.Run("With a full mailbox", func(t *testing.T) {
		mailbox := NewBoundedMailbox(2)
		require.NoError(t, enqueueContext(mailbox, &ReceiveContext{}))
		require.NoError(t, enqueueRemote(mailbox, nil))

		err := enqueueRemote(mailbox, nil)
		require.ErrorIs(t, err, gerrors.ErrMailboxFull)
		assert.EqualValues(t, 2, mailbox.Len())

		require.NotNil(t, dequeueContext(mailbox))
		require.NoError(t, enqueueRemote(mailbox, nil))
		assert.EqualValues(t, 2, mailbox.Len())
	})

	t.Run("With a disposed mailbox", func(t *testing.T) {
		mailbox := NewBoundedMailbox(2)
		mailbox.Dispose()

		err := enqueueRemote(mailbox, nil)
		require.ErrorIs(t, err, gerrors.ErrMailboxDisposed)
	})
}

// TestBoundedMailboxEnqueueBlocksLocalSender pins the blocking contract for
// a local sender: an Enqueue into a full mailbox does not return until the
// consumer frees a slot.
func TestBoundedMailboxEnqueueBlocksLocalSender(t *testing.T) {
	mailbox := NewBoundedMailbox(2)
	require.NoError(t, enqueueContext(mailbox, &ReceiveContext{}))
	require.NoError(t, enqueueContext(mailbox, &ReceiveContext{}))

	returned := make(chan error, 1)

	go func() {
		returned <- enqueueContext(mailbox, &ReceiveContext{})
	}()

	pause.For(100 * time.Millisecond)

	select {
	case err := <-returned:
		t.Fatalf("a local Enqueue into a full mailbox must block, returned %v", err)
	default:
	}

	require.NotNil(t, dequeueContext(mailbox))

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
				_ = enqueueContext(mailbox, &ReceiveContext{})
			}
		}()
	}

	refused := 0

	for range perSender {
		if err := enqueueRemote(mailbox, nil); err != nil {
			refused++
		}
	}

	wg.Wait()

	assert.Zero(t, refused, "a remote message must not be refused while the mailbox has room")
	assert.EqualValues(t, (localSenders+1)*perSender, mailbox.Len())
}

// TestBoundedMailboxEnqueueFromATurn verifies the enqueue of a sender running a
// turn: it hands the actor in the run-next slot of the sender's worker to another
// worker before it waits for room, and only then. The dispatcher is not started, so
// nothing else moves the actor out of the slot.
func TestBoundedMailboxEnqueueFromATurn(t *testing.T) {
	newSender := func(t *testing.T) (*PID, *localQueue) {
		t.Helper()
		pool := newDispatcher(2, dispatcherThroughput)
		t.Cleanup(pool.signalStop)
		turnWorker := pool.workers[0]
		turnWorker.scheduleLocal(NewMockSchedulable(1))

		sender := &PID{}
		sender.turnWorker.Store(turnWorker)
		return sender, pool.readyQueue.locals[0]
	}

	t.Run("With room the run-next slot is left alone", func(t *testing.T) {
		sender, local := newSender(t)
		mailbox := NewBoundedMailbox(2)

		require.NoError(t, enqueueContext(mailbox, &ReceiveContext{sender: sender}))
		require.EqualValues(t, 1, mailbox.Len())
		require.True(t, local.runnextSet.Load())
		require.Zero(t, local.length())
	})

	t.Run("With a full mailbox the slot is handed off before the wait", func(t *testing.T) {
		sender, local := newSender(t)
		mailbox := NewBoundedMailbox(2)
		require.NoError(t, enqueueContext(mailbox, &ReceiveContext{}))
		require.NoError(t, enqueueContext(mailbox, &ReceiveContext{}))

		returned := make(chan error, 1)

		go func() {
			returned <- enqueueContext(mailbox, &ReceiveContext{sender: sender})
		}()

		require.Eventually(t, func() bool { return local.length() == 1 }, time.Second, time.Millisecond,
			"the actor must leave the slot while the send waits")
		require.False(t, local.runnextSet.Load())
		require.Empty(t, returned, "the send must still be waiting for room")

		require.NotNil(t, dequeueContext(mailbox))

		select {
		case err := <-returned:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("the waiting send must return once a slot frees")
		}

		require.EqualValues(t, 2, mailbox.Len())
	})

	t.Run("With a remote message a full mailbox refuses and hands off nothing", func(t *testing.T) {
		sender, local := newSender(t)
		mailbox := NewBoundedMailbox(2)
		require.NoError(t, enqueueContext(mailbox, &ReceiveContext{}))
		require.NoError(t, enqueueContext(mailbox, &ReceiveContext{}))

		err := enqueueRemote(mailbox, sender)
		require.ErrorIs(t, err, gerrors.ErrMailboxFull)
		require.True(t, local.runnextSet.Load())
	})

	t.Run("With a disposed mailbox it fails and hands off nothing", func(t *testing.T) {
		sender, local := newSender(t)
		mailbox := NewBoundedMailbox(2)
		mailbox.Dispose()

		require.ErrorIs(t, enqueueContext(mailbox, &ReceiveContext{sender: sender}), gerrors.ErrMailboxDisposed)
		require.True(t, local.runnextSet.Load())
	})
}

// TestBoundedMailboxCapacity verifies that the capacity is rounded up to a power
// of two, with a minimum of two, and that a full mailbox holds exactly that many.
func TestBoundedMailboxCapacity(t *testing.T) {
	for requested, capacity := range map[int]int{-1: 2, 0: 2, 1: 2, 2: 2, 3: 4, 10: 16, 16: 16} {
		mailbox := NewBoundedMailbox(requested)
		for range capacity {
			require.NoError(t, enqueueRemote(mailbox, nil))
		}

		require.ErrorIs(t, enqueueRemote(mailbox, nil), gerrors.ErrMailboxFull, "requested %d", requested)
		require.EqualValues(t, capacity, mailbox.Len())
	}
}

// TestBoundedMailboxStoresTheEnvelope verifies that a message comes out as it went
// in, in order with the messages that travel in a context, and that the slot
// keeps no reference to it.
func TestBoundedMailboxStoresTheEnvelope(t *testing.T) {
	ctx := context.WithValue(context.Background(), mailboxTestCtxKey{}, "v")
	sender := &PID{}

	t.Run("hands the values over and clears the slot", func(t *testing.T) {
		mailbox := NewBoundedMailbox(2)
		require.NoError(t, enqueueTell(mailbox, ctx, sender, "first"))

		received := dequeueContext(mailbox)
		require.Equal(t, "first", received.Message())
		require.Same(t, sender, received.Sender())
		require.Equal(t, "v", received.Context().Value(mailboxTestCtxKey{}))
		require.Equal(t, Envelope{}, mailbox.slots[0].envelope)
		require.True(t, mailbox.IsEmpty())
	})

	t.Run("keeps its order with enqueued contexts, lap after lap", func(t *testing.T) {
		mailbox := NewBoundedMailbox(4)
		for lap := range 10 {
			require.NoError(t, enqueueTell(mailbox, ctx, sender, lap))
			require.NoError(t, enqueueContext(mailbox, &ReceiveContext{message: -lap}))
			require.NoError(t, enqueueTell(mailbox, ctx, sender, lap+100))

			require.Equal(t, lap, dequeueContext(mailbox).Message())
			require.Equal(t, -lap, dequeueContext(mailbox).Message())
			require.Equal(t, lap+100, dequeueContext(mailbox).Message())
			require.Nil(t, dequeueContext(mailbox))
		}
	})

	t.Run("fails on a disposed mailbox", func(t *testing.T) {
		mailbox := NewBoundedMailbox(2)
		mailbox.Dispose()
		require.ErrorIs(t, enqueueTell(mailbox, ctx, sender, "late"), gerrors.ErrMailboxDisposed)
		require.True(t, mailbox.IsEmpty())
	})

	t.Run("allocates nothing", func(t *testing.T) {
		require.EqualValues(t, 64, unsafe.Sizeof(boundedSlot{}), "a slot fills one cache line")
		mailbox := NewBoundedMailbox(4)
		msg := newTellEnvelope(ctx, sender, "message")
		require.Zero(t, testing.AllocsPerRun(1000, func() {
			_ = mailbox.Enqueue(msg)
			_, _ = mailbox.Dequeue()
		}))
	})
}

// TestBoundedMailboxDequeueSkipsAnUnpublishedSlot verifies that Dequeue does not
// wait for a producer that has claimed a slot and not stored its message yet.
func TestBoundedMailboxDequeueSkipsAnUnpublishedSlot(t *testing.T) {
	mailbox := NewBoundedMailbox(2)
	slot, position, err := mailbox.claim(Envelope{})
	require.NoError(t, err)

	require.Nil(t, dequeueContext(mailbox))
	require.False(t, mailbox.IsEmpty(), "a claimed slot counts, so the turn comes back for it")

	slot.envelope = Envelope{message: "late"}
	slot.position.Store(position + 1)
	require.Equal(t, "late", dequeueContext(mailbox).Message())
}

// TestBoundedMailboxDisposeUnblocksSenders verifies that senders waiting for room
// return with an error once the mailbox is disposed.
func TestBoundedMailboxDisposeUnblocksSenders(t *testing.T) {
	mailbox := newFullBoundedMailbox(t)
	failures := make(chan error, 2)

	go func() { failures <- enqueueContext(mailbox, &ReceiveContext{}) }()
	go func() { failures <- enqueueTell(mailbox, context.Background(), nil, "message") }()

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
					_ = enqueueTell(mailbox, context.Background(), nil, message)
				} else {
					_ = enqueueContext(mailbox, &ReceiveContext{message: message})
				}
			}
		}()
	}

	var next [producers]int
	deadline := time.Now().Add(30 * time.Second)

	for handled := 0; handled < producers*perProducer; {
		received := dequeueContext(mailbox)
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
