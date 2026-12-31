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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tochemey/goakt/v4/internal/pause"
)

// TestReadyQueueTakeReachesGlobalUnderLocalLoad checks that a worker whose
// local ring never empties still serves the global queue: every
// globalQueueCheckInterval takes it reads the global queue first.
func TestReadyQueueTakeReachesGlobalUnderLocalLoad(t *testing.T) {
	rq := newReadyQueue(1)
	hot := NewMockSchedulable(1)
	waiting := NewMockSchedulable(2)

	require.True(t, rq.locals[0].pushBack(hot))
	rq.push(waiting)

	for take := 1; take <= globalQueueCheckInterval; take++ {
		s, ok := rq.take(0)
		require.True(t, ok)
		if s == schedulable(waiting) {
			require.Equal(t, globalQueueCheckInterval, take)
			return
		}

		// the hot schedulable goes straight back onto the local ring, as a
		// busy actor that spent its budget does
		require.Same(t, hot, s.(*MockSchedulable))
		require.True(t, rq.locals[0].pushBack(hot))
	}

	t.Fatal("the global queue was never served")
}

func TestLocalQueuePushPop(t *testing.T) {
	q := &localQueue{}
	require.Equal(t, 0, q.length())

	a, b, c := NewMockSchedulable(1), NewMockSchedulable(2), NewMockSchedulable(3)
	require.True(t, q.pushBack(a))
	require.True(t, q.pushBack(b))
	require.True(t, q.pushBack(c))
	require.Equal(t, 3, q.length())

	require.Same(t, a, q.popFront().(*MockSchedulable))
	require.Same(t, b, q.popFront().(*MockSchedulable))
	require.Same(t, c, q.popFront().(*MockSchedulable))
	require.Nil(t, q.popFront())
}

func TestLocalQueueFull(t *testing.T) {
	q := &localQueue{}
	for i := range localQueueCap {
		require.True(t, q.pushBack(NewMockSchedulable(i)))
	}
	// Next push must fail.
	require.False(t, q.pushBack(NewMockSchedulable(-1)))
	// Drain and refill to exercise wraparound.
	for range localQueueCap / 2 {
		require.NotNil(t, q.popFront())
	}
	for range localQueueCap / 2 {
		require.True(t, q.pushBack(NewMockSchedulable(0)))
	}
	require.Equal(t, localQueueCap, q.length())
}

func TestLocalQueueStealHalf(t *testing.T) {
	src := &localQueue{}
	dst := &localQueue{}

	// Empty source -> nil.
	require.Nil(t, src.stealHalf(dst))

	for i := range 10 {
		require.True(t, src.pushBack(NewMockSchedulable(i)))
	}

	first := src.stealHalf(dst)
	require.NotNil(t, first)
	require.Equal(t, 0, first.(*MockSchedulable).id)
	// 10 items total, (10+1)/2 = 5 stolen: 1 returned directly + 4 in dst.
	require.Equal(t, 4, dst.length())
	require.Equal(t, 5, src.length())
}

func TestLocalQueueStealHalfDstFull(t *testing.T) {
	src := &localQueue{}
	dst := &localQueue{}
	// Fill dst completely.
	for i := range localQueueCap {
		require.True(t, dst.pushBack(NewMockSchedulable(i)))
	}
	// Put many items in src to force the dst-full branch.
	for i := range 10 {
		require.True(t, src.pushBack(NewMockSchedulable(100+i)))
	}
	first := src.stealHalf(dst)
	require.NotNil(t, first)
	// dst remained full; overflow stolen items were dropped by the stealer.
	require.Equal(t, localQueueCap, dst.length())
}

func TestLocalQueueStealHalfSameQueue(t *testing.T) {
	q := &localQueue{}
	require.Nil(t, q.stealHalf(q))
}

func TestLocalQueuePopFrontStaleAtomicSize(t *testing.T) {
	q := &localQueue{}
	q.sizeAtomic.Store(1)
	require.Nil(t, q.popFront())
}

func TestReadyQueuePushTake(t *testing.T) {
	rq := newReadyQueue(2)
	a, b := NewMockSchedulable(1), NewMockSchedulable(2)
	rq.push(a)
	rq.push(b)
	require.Equal(t, 2, rq.globalLen())

	got, ok := rq.take(0)
	require.True(t, ok)
	require.Same(t, a, got.(*MockSchedulable))

	got, ok = rq.take(1)
	require.True(t, ok)
	require.Same(t, b, got.(*MockSchedulable))
}

func TestReadyQueuePushLocalFastPath(t *testing.T) {
	rq := newReadyQueue(2)
	a := NewMockSchedulable(1)
	rq.pushLocal(0, a)
	require.Equal(t, 1, rq.locals[0].length())
	require.Equal(t, 0, rq.globalLen())

	got, ok := rq.take(0)
	require.True(t, ok)
	require.Same(t, a, got.(*MockSchedulable))
}

func TestReadyQueuePushLocalSpillsToGlobal(t *testing.T) {
	rq := newReadyQueue(1)
	for i := range localQueueCap {
		rq.pushLocal(0, NewMockSchedulable(i))
	}
	// Local full: next push spills to global.
	overflow := NewMockSchedulable(999)
	rq.pushLocal(0, overflow)
	require.Equal(t, localQueueCap, rq.locals[0].length())
	require.Equal(t, 1, rq.globalLen())
}

func TestReadyQueueStealWhenLocalAndGlobalEmpty(t *testing.T) {
	rq := newReadyQueue(3)
	// Seed worker 2's local queue.
	a, b := NewMockSchedulable(1), NewMockSchedulable(2)
	rq.pushLocal(2, a)
	rq.pushLocal(2, b)

	// Worker 0 has nothing locally, global is empty, must steal from worker 2.
	got, ok := rq.take(0)
	require.True(t, ok)
	require.Contains(t, []*MockSchedulable{a, b}, got.(*MockSchedulable))
}

func TestReadyQueueStealSingleWorker(t *testing.T) {
	rq := newReadyQueue(1)
	// Single worker: trySteal is a no-op; take must park without stealing.
	done := make(chan struct{})
	go func() {
		_, ok := rq.take(0)
		require.False(t, ok)
		close(done)
	}()
	// Give the goroutine a chance to park.
	waitParked(t, rq, 1)
	rq.close()
	<-done
}

func TestReadyQueueParkAndWake(t *testing.T) {
	rq := newReadyQueue(2)
	var got atomic.Value
	done := make(chan struct{})
	go func() {
		s, ok := rq.take(0)
		require.True(t, ok)
		got.Store(s)
		close(done)
	}()
	waitParked(t, rq, 1)

	a := NewMockSchedulable(42)
	rq.push(a)
	<-done
	require.Same(t, a, got.Load().(*MockSchedulable))
}

func TestReadyQueueNilHandoffRescans(t *testing.T) {
	rq := newReadyQueue(2)
	var got atomic.Value
	done := make(chan struct{})

	go func() {
		s, ok := rq.take(0)
		require.True(t, ok)
		got.Store(s)
		close(done)
	}()

	waitParked(t, rq, 1)

	// Queue an item without waking anyone, then wake the parked worker
	// with a nil handoff: it must re-run its take loop and find the
	// queued item. This is the wake path push uses when an item lands in
	// the global queue while a worker is publishing its idle flag.
	rq.parkMu.Lock()
	a := NewMockSchedulable(7)
	rq.global.push(a)
	rq.globalCount.Store(int32(rq.global.size))
	rq.parkMu.Unlock()

	require.True(t, rq.claimIdleWorker(nil))
	<-done
	require.Same(t, a, got.Load().(*MockSchedulable))
}

func TestReadyQueueCloseWakesParkedWorkers(t *testing.T) {
	rq := newReadyQueue(3)
	var wg sync.WaitGroup
	for i := range 3 {
		wg.Go(func() {
			_, ok := rq.take(i)
			require.False(t, ok)
		})
	}
	waitParked(t, rq, 3)
	rq.close()
	wg.Wait()
}

func TestReadyQueueCloseBeforeTake(t *testing.T) {
	rq := newReadyQueue(1)
	rq.close()
	_, ok := rq.take(0)
	require.False(t, ok)
}

func TestReadyQueueClaimIdleWorkerWithoutPublishedFlag(t *testing.T) {
	rq := newReadyQueue(1)
	rq.idleCount.Store(1)
	require.False(t, rq.claimIdleWorker(NewMockSchedulable(1)))
}

func TestReadyQueueParkAndTakeFindsGlobalWorkAfterPublishing(t *testing.T) {
	rq := newReadyQueue(1)
	item := NewMockSchedulable(1)
	rq.push(item)

	got, ok := rq.parkAndTake(0)
	require.True(t, ok)
	require.Nil(t, got)
	require.Same(t, item, rq.popGlobal().(*MockSchedulable))
}

// TestReadyQueueParkAndTakeFindsLocalWorkAfterPublishing verifies that a
// worker publishing its park re-checks the local rings: an item a sibling
// pushed to its own ring while no worker was parked, and so woke nobody,
// sends the parking worker back to its take loop instead of to sleep.
func TestReadyQueueParkAndTakeFindsLocalWorkAfterPublishing(t *testing.T) {
	rq := newReadyQueue(2)
	item := NewMockSchedulable(1)
	require.True(t, rq.locals[1].pushBack(item))
	rq.wakeSearcher()
	require.False(t, rq.searching.Load(), "no worker was parked to wake")

	type result struct {
		s  schedulable
		ok bool
	}

	got := make(chan result, 1)
	go func() {
		s, ok := rq.parkAndTake(0)
		got <- result{s, ok}
	}()

	select {
	case r := <-got:
		require.True(t, r.ok)
		require.Nil(t, r.s)
	case <-time.After(2 * time.Second):
		t.Fatal("the parking worker slept with work on a local ring")
	}

	require.Zero(t, rq.parkedCount())
	require.Same(t, item, rq.trySteal(0))
}

// TestReadyQueueHasLocalWork verifies that local work is seen on any ring.
func TestReadyQueueHasLocalWork(t *testing.T) {
	rq := newReadyQueue(3)
	require.False(t, rq.hasLocalWork())

	require.True(t, rq.locals[2].pushBack(NewMockSchedulable(1)))
	require.True(t, rq.hasLocalWork())

	require.NotNil(t, rq.locals[2].popFront())
	require.False(t, rq.hasLocalWork())
}

func TestReadyQueueCloseIsIdempotent(t *testing.T) {
	rq := newReadyQueue(1)
	rq.close()
	rq.close()
	require.True(t, rq.closed.Load())
}

func TestReadyQueueTakeDrainsGlobalAfterPark(t *testing.T) {
	// Cover the "queue non-empty at park time" branch: push happens between
	// the lock-free scan and the park check. We force this by pushing directly
	// via the global path while a worker is on its way to parking. Using a
	// two-worker setup means worker 0 will steal from worker 1 first; we
	// keep worker 1 empty so the scan goes: local -> global -> steal -> park.
	rq := newReadyQueue(2)
	a := NewMockSchedulable(1)
	// Prepopulate global before take to avoid park path; exercises success path.
	rq.push(a)
	got, ok := rq.take(0)
	require.True(t, ok)
	require.Same(t, a, got.(*MockSchedulable))
}

func TestReadyQueueMultiProducerConsumer(t *testing.T) {
	const workers = 4
	const perProducer = 500
	const producers = 4
	rq := newReadyQueue(workers)
	var received atomic.Int64
	var consumers sync.WaitGroup
	for i := range workers {
		consumers.Go(func() {
			for {
				s, ok := rq.take(i)
				if !ok {
					return
				}
				_ = s
				received.Add(1)
			}
		})
	}

	var producersWG sync.WaitGroup
	for range producers {
		producersWG.Go(func() {
			for j := range perProducer {
				rq.push(NewMockSchedulable(j))
			}
		})
	}
	producersWG.Wait()

	assert.Eventually(t, func() bool {
		return received.Load() == int64(producers*perProducer)
	}, 5*time.Second, 10*time.Millisecond)

	rq.close()
	consumers.Wait()
}

func TestReadyQueueClosePushRace(t *testing.T) {
	// Stress the close-vs-push protocol: producers keep pushing while
	// workers park and wake, and close fires mid-storm. The assertions
	// are termination ones: every worker exits, no producer blocks, and
	// the race detector sees no unsynchronized state. Items in flight at
	// close time may be dropped; that matches shutdown semantics.
	const workers = 4
	const producers = 4

	for range 50 {
		rq := newReadyQueue(workers)

		var consumers sync.WaitGroup
		for i := range workers {
			consumers.Go(func() {
				for {
					if _, ok := rq.take(i); !ok {
						return
					}
				}
			})
		}

		stop := make(chan struct{})
		var pushers sync.WaitGroup
		for range producers {
			pushers.Go(func() {
				for j := 0; ; j++ {
					select {
					case <-stop:
						return
					default:
						rq.push(NewMockSchedulable(j))
					}
				}
			})
		}

		rq.close()
		close(stop)
		pushers.Wait()
		consumers.Wait()
	}
}

func TestGlobalQueueGrowFromEmpty(t *testing.T) {
	var q globalQueue
	q.grow()
	require.Equal(t, globalQueueInitialCap, len(q.buf))
}

// TestReadyQueueWakeSearcher verifies the wake rule for work left on a local
// ring: one parked worker is woken to steal it, and no second one while the
// first is still looking.
func TestReadyQueueWakeSearcher(t *testing.T) {
	t.Run("does nothing without a parked worker", func(t *testing.T) {
		rq := newReadyQueue(2)
		rq.wakeSearcher()
		require.False(t, rq.searching.Load())
	})

	t.Run("a woken worker steals the local work and ends its search", func(t *testing.T) {
		rq := newReadyQueue(2)
		got := make(chan schedulable, 1)
		go func() {
			s, ok := rq.take(1)
			if ok {
				got <- s
			}
		}()
		waitParked(t, rq, 1)

		item := NewMockSchedulable(1)
		require.True(t, rq.locals[0].pushBack(item))
		rq.wakeSearcher()

		select {
		case s := <-got:
			require.Same(t, item, s)
		case <-time.After(2 * time.Second):
			t.Fatal("the parked worker never stole the local work")
		}

		require.False(t, rq.searching.Load(), "the woken worker must end its search")
		rq.close()
	})

	t.Run("one searcher at a time", func(t *testing.T) {
		rq := newReadyQueue(2)
		go func() { _, _ = rq.take(1) }()
		waitParked(t, rq, 1)

		rq.searching.Store(true)
		rq.wakeSearcher()
		require.Equal(t, 1, rq.parkedCount(), "no worker must be woken while one searches")
		rq.close()
	})

	t.Run("a failed claim lets the next wake go out", func(t *testing.T) {
		rq := newReadyQueue(2)
		// a worker counted as idle that is not claimable yet
		rq.idleCount.Store(1)
		rq.wakeSearcher()
		require.False(t, rq.searching.Load())
	})

	t.Run("a woken worker that finds nothing ends its search and parks again", func(t *testing.T) {
		rq := newReadyQueue(2)
		go func() { _, _ = rq.take(1) }()
		waitParked(t, rq, 1)

		rq.wakeSearcher()
		require.Eventually(t, func() bool {
			return !rq.searching.Load() && rq.parkedCount() == 1
		}, 2*time.Second, time.Millisecond)
		rq.close()
	})
}

// TestReadyQueueEndSearch verifies that a worker woken to search clears the
// search when it takes work and passes the wake on only when an actor is still
// waiting on some ring, and that a worker that was not woken leaves the search
// alone.
func TestReadyQueueEndSearch(t *testing.T) {
	item := NewMockSchedulable(1)

	waiting := map[string]func(rq *readyQueue, s schedulable){
		"on the ring of a sibling": func(rq *readyQueue, s schedulable) { rq.pushLocal(2, s) },
		"on its own ring":          func(rq *readyQueue, s schedulable) { rq.pushLocal(0, s) },
		"on the global ring":       func(rq *readyQueue, s schedulable) { rq.pushGlobal(s) },
	}
	for name, push := range waiting {
		t.Run("when an actor waits "+name, func(t *testing.T) {
			rq := newReadyQueue(3)
			t.Cleanup(rq.close)
			taken := make(chan schedulable, 1)

			go func() {
				s, _ := rq.take(1)
				taken <- s
			}()

			waitParked(t, rq, 1)

			// worker 0 is searching, so the push wakes nobody and counts on it,
			// and then worker 0 takes another item, whose turn may block for ever
			left := NewMockSchedulable(2)
			rq.searching.Store(true)
			push(rq, left)
			rq.wakeSearcher()
			require.Equal(t, 1, rq.parkedCount(), "a push during a search wakes nobody")

			s, ok := rq.endSearch(item, true)
			require.True(t, ok)
			require.Same(t, item, s)
			select {
			case got := <-taken:
				require.Same(t, left, got)
			case <-time.After(2 * time.Second):
				t.Fatal("the parked worker must be woken for the actor left waiting")
			}
		})
	}

	t.Run("when nothing more is waiting", func(t *testing.T) {
		rq := newReadyQueue(2)
		rq.searching.Store(true)
		_, ok := rq.endSearch(item, true)
		require.True(t, ok)
		require.False(t, rq.searching.Load())
	})

	t.Run("when not woken", func(t *testing.T) {
		rq := newReadyQueue(2)
		rq.searching.Store(true)
		_, ok := rq.endSearch(item, false)
		require.True(t, ok)
		require.True(t, rq.searching.Load())
	})
}

// TestReadyQueueStealWakesForTheRest verifies that a worker which steals several
// actors without having been woken to search wakes a parked sibling for those it
// does not run at once: its next turn may block.
func TestReadyQueueStealWakesForTheRest(t *testing.T) {
	rq := newReadyQueue(3)
	t.Cleanup(rq.close)
	taken := make(chan schedulable, 1)

	go func() {
		s, _ := rq.take(2)
		taken <- s
	}()

	waitParked(t, rq, 1)
	for id := range 3 {
		rq.pushLocal(1, NewMockSchedulable(id))
	}

	require.Equal(t, 1, rq.parkedCount(), "pushLocal wakes nobody")
	_, ok := rq.take(0)
	require.True(t, ok)

	select {
	case s := <-taken:
		require.NotNil(t, s)
	case <-time.After(2 * time.Second):
		t.Fatal("the parked worker must be woken for the rest of what was stolen")
	}
}

// TestReadyQueuePushWakesOneSearcher verifies the wake rule for a push: the
// item goes to the global ring and one parked worker is woken to look for it,
// and a second push while that worker is still looking wakes nobody else.
func TestReadyQueuePushWakesOneSearcher(t *testing.T) {
	rq := newReadyQueue(3)
	for _, id := range []int{1, 2} {
		go func() {
			for {
				if _, ok := rq.take(id); !ok {
					return
				}
			}
		}()
	}
	waitParked(t, rq, 2)

	// hold the search so the pushes meet a searcher that has not looked yet
	rq.searching.Store(true)
	rq.push(NewMockSchedulable(1))
	rq.push(NewMockSchedulable(2))
	require.Equal(t, 2, rq.globalLen(), "a push goes to the global ring, not to a parked worker")
	require.Equal(t, 2, rq.parkedCount(), "no worker is woken while one searches")

	rq.searching.Store(false)
	rq.push(NewMockSchedulable(3))
	require.Eventually(t, func() bool { return rq.globalLen() == 0 }, 2*time.Second, time.Millisecond,
		"the woken searcher must drain the ring, passing the wake on for the backlog")
	require.Eventually(t, func() bool { return rq.parkedCount() == 2 && !rq.searching.Load() }, 2*time.Second, time.Millisecond)
	rq.close()
}

// TestReadyQueueTakePassesTheWakeOnForABacklog verifies that a woken worker
// that pops the global ring and leaves items behind wakes the next worker,
// so a backlog is drained by more than one worker.
func TestReadyQueueTakePassesTheWakeOnForABacklog(t *testing.T) {
	rq := newReadyQueue(3)
	var took [3]atomic.Int32
	for _, id := range []int{1, 2} {
		go func() {
			for {
				if _, ok := rq.take(id); !ok {
					return
				}

				took[id].Add(1)
				// a turn long enough for the wake to reach the other worker
				pause.For(20 * time.Millisecond)
			}
		}()
	}
	waitParked(t, rq, 2)

	// queue a backlog without waking anyone, then wake a single searcher
	rq.parkMu.Lock()
	rq.global.push(NewMockSchedulable(1))
	rq.global.push(NewMockSchedulable(2))
	rq.globalCount.Store(int32(rq.global.size))
	rq.parkMu.Unlock()
	rq.wakeSearcher()

	require.Eventually(t, func() bool { return took[1].Load() == 1 && took[2].Load() == 1 }, 2*time.Second, time.Millisecond,
		"the woken worker takes one item and the wake must be passed on to the second worker for the other")
	require.Eventually(t, func() bool { return rq.parkedCount() == 2 && !rq.searching.Load() }, 2*time.Second, time.Millisecond)
	rq.close()
}

// TestReadyQueuePushHandsTheSearchOverUntilTheWorkerWakes verifies that a
// push that hands its item to a parked worker hands the search with it, and
// that the worker ends the search when it wakes with the item, before running
// it: a worker whose turn then blocks must not keep every other wake from
// going out.
func TestReadyQueuePushHandsTheSearchOverUntilTheWorkerWakes(t *testing.T) {
	rq := newReadyQueue(2)
	got := make(chan schedulable, 1)
	go func() {
		// one take only, as a worker whose next turn blocks
		s, _ := rq.take(1)
		got <- s
	}()
	waitParked(t, rq, 1)

	item := NewMockSchedulable(1)
	rq.push(item)
	require.Zero(t, rq.globalLen(), "the item must not go through the global ring")
	require.Same(t, item, <-got)
	require.False(t, rq.searching.Load(), "the search must end when the worker wakes, not at its next take")
	require.False(t, rq.locals[1].handedSearch.Load())
	rq.close()
}

// TestReadyQueuePushHandoff verifies that a push for a caller that blocks
// hands its item to a parked worker whatever the search, without making that
// worker the searcher, and falls back to the ring and one wake otherwise.
func TestReadyQueuePushHandoff(t *testing.T) {
	t.Run("hands off while another worker searches", func(t *testing.T) {
		rq := newReadyQueue(2)
		got := make(chan schedulable, 1)
		go func() {
			s, _ := rq.take(1)
			got <- s
		}()
		waitParked(t, rq, 1)

		rq.searching.Store(true)
		item := NewMockSchedulable(1)
		rq.pushHandoff(item)
		require.Same(t, item, <-got)
		require.Zero(t, rq.globalLen())
		require.False(t, rq.locals[1].handedSearch.Load(), "a hand-off for a blocking caller does not pass the search")
		require.True(t, rq.searching.Load(), "the other worker's search is untouched")
		rq.searching.Store(false)
		rq.close()
	})

	t.Run("goes to the ring when no worker is parked", func(t *testing.T) {
		rq := newReadyQueue(2)
		rq.pushHandoff(NewMockSchedulable(1))
		require.Equal(t, 1, rq.globalLen())
	})
}

// TestLocalQueueRunnext verifies the run-next slot holds one actor, which the
// owner takes back, and that the atomic mirror follows it.
func TestLocalQueueRunnext(t *testing.T) {
	q := &localQueue{}
	a, b := NewMockSchedulable(1), NewMockSchedulable(2)

	require.Nil(t, q.popRunnext())
	require.True(t, q.pushRunnext(a))
	require.True(t, q.runnextSet.Load())
	require.False(t, q.pushRunnext(b), "the slot holds one actor")
	require.Same(t, a, q.popRunnext().(*MockSchedulable))
	require.False(t, q.runnextSet.Load())
	require.Nil(t, q.popRunnext())
}

// TestReadyQueueTakeRunsRunnextBeforeTheRing verifies that the owner runs the
// actor in its run-next slot before the actors on its ring.
func TestReadyQueueTakeRunsRunnextBeforeTheRing(t *testing.T) {
	rq := newReadyQueue(1)
	ring, next := NewMockSchedulable(1), NewMockSchedulable(2)
	require.True(t, rq.locals[0].pushBack(ring))
	require.True(t, rq.locals[0].pushRunnext(next))

	s, ok := rq.take(0)
	require.True(t, ok)
	require.Same(t, next, s.(*MockSchedulable))

	s, ok = rq.take(0)
	require.True(t, ok)
	require.Same(t, ring, s.(*MockSchedulable))
}

// TestReadyQueueStealsRunnextOnlyFromALongTurn verifies that a thief leaves
// the run-next actor of a turn that just started, and takes it once the turn
// has run for runnextStealAge, which is also when the slot counts as stale.
func TestReadyQueueStealsRunnextOnlyFromALongTurn(t *testing.T) {
	rq := newReadyQueue(2)
	item := NewMockSchedulable(1)
	owner := rq.locals[0]
	// a turn that starts a second from now stays younger than the steal age
	// for the whole test, however slow the machine
	owner.turnStart.Store(monotonicNanos() + int64(time.Second))
	require.True(t, owner.pushRunnext(item))

	rq.runnextWatched.Store(true)
	require.Nil(t, rq.trySteal(1), "a turn that just started keeps its run-next actor")
	require.False(t, rq.hasStaleRunnext(monotonicNanos()))

	owner.turnStart.Store(monotonicNanos() - 2*int64(runnextStealAge))
	require.True(t, rq.hasStaleRunnext(monotonicNanos()))
	require.Same(t, item, rq.trySteal(1).(*MockSchedulable))
	require.False(t, owner.runnextSet.Load())
	require.Nil(t, rq.trySteal(1))

	// the slots are not probed while no watchdog watches them
	require.True(t, owner.pushRunnext(item))
	rq.runnextWatched.Store(false)
	require.Nil(t, rq.trySteal(1), "an unwatched slot is left to its owner")
}

// TestReadyQueueHasRunnext verifies hasRunnext follows the slots.
func TestReadyQueueHasRunnext(t *testing.T) {
	rq := newReadyQueue(2)
	require.False(t, rq.hasRunnext())
	require.True(t, rq.locals[1].pushRunnext(NewMockSchedulable(1)))
	require.True(t, rq.hasRunnext())
	rq.locals[1].popRunnext()
	require.False(t, rq.hasRunnext())
}

// TestReadyQueueRunnextChainYieldsToTheRing verifies that a worker whose
// run-next slot is refilled at every take, as two actors exchanging messages
// do, serves its ring after runnextChainLimit takes from the slot, and runs
// the slot's actor behind the ring's.
func TestReadyQueueRunnextChainYieldsToTheRing(t *testing.T) {
	rq := newReadyQueue(1)
	hot, waiting := NewMockSchedulable(1), NewMockSchedulable(2)
	require.True(t, rq.locals[0].pushBack(waiting))

	for take := 1; take <= runnextChainLimit; take++ {
		require.True(t, rq.locals[0].pushRunnext(hot))
		s, ok := rq.take(0)
		require.True(t, ok)
		require.Same(t, hot, s.(*MockSchedulable), "take %d", take)
	}

	require.True(t, rq.locals[0].pushRunnext(hot))
	s, ok := rq.take(0)
	require.True(t, ok)
	require.Same(t, waiting, s.(*MockSchedulable), "the ring is served after the chain limit")

	s, ok = rq.take(0)
	require.True(t, ok)
	require.Same(t, hot, s.(*MockSchedulable), "the slot's actor went to the back of the ring")
	require.Zero(t, rq.globalLen())
}
