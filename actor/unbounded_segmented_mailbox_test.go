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
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tochemey/goakt/v4/test/data/testpb"
)

func TestUnboundedSegmentedMailbox_Basic(t *testing.T) {
	mb := NewUnboundedSegmentedMailbox()

	in1 := &ReceiveContext{}
	in2 := &ReceiveContext{}

	require.NoError(t, enqueueContext(mb, in1))
	require.NoError(t, enqueueContext(mb, in2))

	out1 := dequeueContext(mb)
	out2 := dequeueContext(mb)

	assert.Equal(t, in1, out1)
	assert.Equal(t, in2, out2)
	assert.True(t, mb.IsEmpty())
	assert.Nil(t, dequeueContext(mb))
}

func TestUnboundedSegmentedMailbox_OneProducer(t *testing.T) {
	t.Helper()
	exp := 1000
	mb := NewUnboundedSegmentedMailbox()

	var wg sync.WaitGroup
	wg.Go(func() {
		cnt := 0
		for cnt < exp {
			if dequeueContext(mb) != nil {
				cnt++
			} else {
				runtime.Gosched()
			}
		}
	})

	for range exp {
		require.NoError(t, enqueueContext(mb, new(ReceiveContext)))
	}

	wg.Wait()
	assert.True(t, mb.IsEmpty())
}

func TestUnboundedSegmentedMailbox_MultipleProducers(t *testing.T) {
	t.Helper()
	producers := 4
	perProducer := 1000
	total := producers * perProducer

	mb := NewUnboundedSegmentedMailbox()

	var consumerWg sync.WaitGroup
	consumerWg.Go(func() {
		cnt := 0
		for cnt < total {
			if dequeueContext(mb) != nil {
				cnt++
			} else {
				runtime.Gosched()
			}
		}
	})

	var prodWg sync.WaitGroup
	prodWg.Add(producers)
	for range producers {
		go func() {
			defer prodWg.Done()
			for range perProducer {
				_ = enqueueContext(mb, new(ReceiveContext))
			}
		}()
	}

	prodWg.Wait()
	consumerWg.Wait()
	assert.True(t, mb.IsEmpty())
}

func TestUnboundedSegmentedMailbox_Dequeue_OrderAcrossSegments(t *testing.T) {
	mb := NewUnboundedSegmentedMailbox()

	total := mailboxSegmentSlots*3 + 10 // span 3 full segments plus a partial

	for i := range total {
		require.NoError(t, enqueueTell(mb, context.Background(), nil, i))
	}

	require.EqualValues(t, total, mb.Len())

	for i := range total {
		got := dequeueContext(mb)
		require.NotNil(t, got, "expected message at index %d", i)
		require.Equal(t, i, got.Message())
	}

	assert.True(t, mb.IsEmpty())
	assert.EqualValues(t, 0, mb.Len())
	assert.Nil(t, dequeueContext(mb))
}

func TestUnboundedSegmentedMailbox_Dequeue_Interleaved(t *testing.T) {
	mb := NewUnboundedSegmentedMailbox()

	total := mailboxSegmentSlots + 10 // force at least one segment rollover
	msgs := make([]*ReceiveContext, 0, total)

	half1 := total / 2
	for range half1 {
		rc := &ReceiveContext{}
		msgs = append(msgs, rc)
		require.NoError(t, enqueueContext(mb, rc))
	}

	quarter1 := half1 / 2
	for i := range quarter1 {
		got := dequeueContext(mb)
		require.NotNil(t, got)
		require.Equal(t, msgs[i], got)
	}

	// Enqueue the rest
	for i := half1; i < total; i++ {
		rc := &ReceiveContext{}
		msgs = append(msgs, rc)
		require.NoError(t, enqueueContext(mb, rc))
	}

	// Dequeue remaining and validate full global order
	for i := quarter1; i < total; i++ {
		got := dequeueContext(mb)
		require.NotNil(t, got)
		require.Equal(t, msgs[i], got, "mismatch at global index %d", i)
	}

	assert.True(t, mb.IsEmpty())
	assert.EqualValues(t, 0, mb.Len())
	assert.Nil(t, dequeueContext(mb))
}

// TestUnboundedSegmentedMailbox_CrossWorkerHandoff exercises the race that
// occurs when dispatcher ownership of a mailbox is handed from one worker
// goroutine to another. The outgoing worker calls IsEmpty() (reads the read index
// and head) while the incoming worker calls Dequeue() (writes both).
// Run with: go test -race -count=5 -run TestUnboundedSegmentedMailbox_CrossWorkerHandoff
func TestUnboundedSegmentedMailbox_CrossWorkerHandoff(t *testing.T) {
	mb := NewUnboundedSegmentedMailbox()

	const rounds = 10000
	const producers = 4

	// Producers enqueue continuously
	var prodWg sync.WaitGroup
	prodWg.Add(producers)
	stop := make(chan struct{})
	for range producers {
		go func() {
			defer prodWg.Done()
			var spins uint32
			for {
				select {
				case <-stop:
					return
				default:
					_ = enqueueContext(mb, new(ReceiveContext))
					spins++
					if spins%64 == 0 {
						runtime.Gosched()
					}
				}
			}
		}()
	}

	// Simulate two "workers" alternately calling Dequeue and IsEmpty,
	// which is what happens during dispatcher worker handoff.
	var handoffWg sync.WaitGroup
	handoffWg.Add(2)

	// Worker A: dequeue
	go func() {
		defer handoffWg.Done()
		for range rounds {
			dequeueContext(mb)
		}
	}()

	// Worker B: IsEmpty (read-side of the race)
	go func() {
		defer handoffWg.Done()
		for range rounds {
			mb.IsEmpty()
		}
	}()

	handoffWg.Wait()
	close(stop)
	prodWg.Wait()
}

func BenchmarkUnboundedSegmentedMailbox(b *testing.B) {
	mb := NewUnboundedSegmentedMailbox()

	var processed int64
	done := make(chan struct{})

	// single consumer
	go func(target int64) {
		for atomic.LoadInt64(&processed) < target {
			if r := dequeueContext(mb); r != nil {
				atomic.AddInt64(&processed, 1)
			} else {
				runtime.Gosched()
			}
		}
		close(done)
	}(int64(b.N))

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			enqueueTell(mb, context.Background(), nil, nil)
		}
	})
	<-done
	b.StopTimer()

	opsPerSec := float64(b.N) / b.Elapsed().Seconds()
	b.ReportMetric(opsPerSec, "ops/sec")
}

// TestUnboundedSegmentedMailbox_ConcurrentMailboxesLoseNothing runs several
// mailboxes, each with many producers and one consumer, and checks that every
// mailbox delivers exactly what was enqueued into it.
func TestUnboundedSegmentedMailbox_ConcurrentMailboxesLoseNothing(t *testing.T) {
	const (
		boxes     = 4
		producers = 16
		perProd   = 20000
	)

	mailboxes := make([]*UnboundedSegmentedMailbox, boxes)
	for i := range mailboxes {
		mailboxes[i] = NewUnboundedSegmentedMailbox()
	}

	var done [boxes]atomic.Bool
	var received [boxes]atomic.Int64
	var consumers, producersWG sync.WaitGroup

	for b := range boxes {
		consumers.Go(func() {
			for {
				if _, ok := mailboxes[b].Dequeue(); ok {
					received[b].Add(1)
					continue
				}

				if done[b].Load() && mailboxes[b].IsEmpty() {
					return
				}

				runtime.Gosched()
			}
		})

		var perBox sync.WaitGroup
		for range producers {
			perBox.Add(1)
			producersWG.Go(func() {
				defer perBox.Done()
				for range perProd {
					_ = mailboxes[b].Enqueue(Envelope{})
				}
			})
		}

		go func() {
			perBox.Wait()
			done[b].Store(true)
		}()
	}

	producersWG.Wait()
	consumers.Wait()

	for b := range boxes {
		require.EqualValues(t, producers*perProd, received[b].Load(), "mailbox %d", b)
	}
}

// TestUnboundedSegmentedMailbox_SpawnBindsIt verifies that an actor spawned on
// the mailbox sees itself in the messages it handles, both a Tell, stored as
// values, and an Ask, which travels in a context.
func TestUnboundedSegmentedMailbox_SpawnBindsIt(t *testing.T) {
	system, ctx := newReentrancySystem(t)
	selves := make(chan *PID, 1)

	pid := spawnReentrancyActor(t, system, ctx, "segmented", func(rctx *ReceiveContext) {
		switch rctx.Message().(type) {
		case *testpb.TestSend:
			selves <- rctx.Self()
		case *testpb.TestReply:
			rctx.Response(rctx.Self().Name())
		}
	}, WithMailbox(NewUnboundedSegmentedMailbox()))

	require.NoError(t, Tell(ctx, pid, new(testpb.TestSend)))
	select {
	case self := <-selves:
		require.Same(t, pid, self)
	case <-time.After(time.Second):
		require.FailNow(t, "the actor handled no message")
	}

	reply, err := Ask(ctx, pid, new(testpb.TestReply), time.Second)
	require.NoError(t, err)
	require.Equal(t, pid.Name(), reply)
}
