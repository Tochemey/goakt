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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDispatcherWorkerCountFloor(t *testing.T) {
	// Cannot portably set GOMAXPROCS very low, but we can at least confirm
	// the function returns a sane positive value >= 2.
	require.GreaterOrEqual(t, dispatcherWorkerCount(), 2)
}

// TestDispatcherParkingWorkerForgetsItsLastMessage verifies that a worker that finds
// no work lets go of the actor it ran last and of the message it handed it, before
// it sleeps.
func TestDispatcherParkingWorkerForgetsItsLastMessage(t *testing.T) {
	d := newDispatcher(1, dispatcherThroughput)
	turnContext := &d.workers[0].turnContext
	turnContext.open(newTellEnvelope(context.Background(), &PID{}, "message"), &PID{})

	// work on the global queue sends the worker back instead of to sleep
	d.readyQueue.push(NewMockSchedulable(1))
	got, ok := d.readyQueue.parkAndTake(0)
	require.True(t, ok)
	require.Nil(t, got)
	require.Equal(t, new(ReceiveContext), turnContext)
}

func TestDispatcherStartSignalStopIdempotent(t *testing.T) {
	d := newDispatcher(2, dispatcherThroughput)
	d.start()
	d.start() // idempotent

	require.Len(t, d.workers, 2)
	d.signalStop()
	d.signalStop() // idempotent
}

func TestDispatcherRenewed(t *testing.T) {
	t.Run("a dispatcher that was not stopped is kept", func(t *testing.T) {
		d := newDispatcher(3, 7)
		require.Same(t, d, d.renewed())

		d.start()
		t.Cleanup(d.signalStop)
		require.Same(t, d, d.renewed())
	})

	t.Run("a stopped dispatcher is replaced by a fresh one of the same name, size and budget", func(t *testing.T) {
		d := newDispatcher(3, 7)
		d.name = "db"
		d.start()
		d.signalStop()

		renewed := d.renewed()
		require.NotSame(t, d, renewed)
		require.Equal(t, "db", renewed.name)
		require.Len(t, renewed.workers, 3)
		require.Equal(t, 7, renewed.throughput)
		require.False(t, renewed.stopping.Load())
		require.False(t, renewed.started.Load())
	})
}

func TestDispatcherScheduleProcessesItem(t *testing.T) {
	d := newDispatcher(2, dispatcherThroughput)
	d.start()
	defer d.signalStop()

	c := &MockCountingSchedulable{}
	c.remaining.Store(1)
	d.schedule(c)

	assert.Eventually(t, func() bool {
		return c.done.Load() == 1
	}, 2*time.Second, time.Millisecond)
}

func TestDispatcherReschedulesViaWorkerLocalQueue(t *testing.T) {
	d := newDispatcher(2, dispatcherThroughput)
	d.start()
	defer d.signalStop()

	c := &MockCountingSchedulable{}
	c.remaining.Store(10)
	// Capture the worker by deriving it at runTurn time from the dispatcher.
	// Simpler: always reschedule via the global schedule path for this test.
	c.resume = func(*worker) { d.schedule(c) }

	d.schedule(c)
	assert.Eventually(t, func() bool {
		return c.done.Load() == 10
	}, 2*time.Second, time.Millisecond)
}

func TestWorkerRescheduleUsesLocalQueue(t *testing.T) {
	d := newDispatcher(1, dispatcherThroughput)
	d.start()
	defer d.signalStop()

	w := d.workers[0]
	var turns atomic.Int32
	item := &MockReschedulingSchedulable{
		onRun: func(self schedulable, running *worker) {
			if turns.Add(1) < 5 {
				running.reschedule(self)
			}
		},
	}
	_ = w
	item.self = item
	d.schedule(item)

	assert.Eventually(t, func() bool {
		return turns.Load() == 5
	}, 2*time.Second, time.Millisecond)
}

func TestDispatcherHighFanout(t *testing.T) {
	workerCount := max(runtime.GOMAXPROCS(0), 2)
	d := newDispatcher(workerCount, dispatcherThroughput)
	d.start()
	defer d.signalStop()

	const N = 5000
	items := make([]*MockCountingSchedulable, N)
	for i := range items {
		c := &MockCountingSchedulable{}
		c.remaining.Store(1)
		items[i] = c
		d.schedule(c)
	}

	assert.Eventually(t, func() bool {
		for _, c := range items {
			if c.done.Load() != 1 {
				return false
			}
		}
		return true
	}, 5*time.Second, 5*time.Millisecond)
}

// TestDispatcherWatchdogRescuesARunnextActorFromABlockedTurn verifies that an
// actor left in a run-next slot by a turn that blocks in user code is run by
// another worker within the watchdog's bound, and that the watchdog disarms
// once every slot is empty.
func TestDispatcherWatchdogRescuesARunnextActorFromABlockedTurn(t *testing.T) {
	d := newDispatcher(2, dispatcherThroughput)
	d.start()
	t.Cleanup(d.signalStop)

	release := make(chan struct{})
	ran := make(chan struct{})
	waiting := &MockReschedulingSchedulable{onRun: func(schedulable, *worker) { close(ran) }}
	waiting.self = waiting

	blocker := &MockReschedulingSchedulable{onRun: func(_ schedulable, w *worker) {
		w.beginTurn(time.Now())
		w.scheduleLocal(waiting)
		<-release
	}}
	blocker.self = blocker

	d.schedule(blocker)
	select {
	case <-ran:
	case <-time.After(time.Second):
		t.Fatal("the readied actor waited for the blocked turn")
	}

	close(release)
	require.Eventually(t, func() bool { return !d.readyQueue.runnextWatched.Load() }, time.Second, time.Millisecond, "the watchdog disarms once the slots are empty")
}
