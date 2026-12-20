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
	"errors"
	"io"
	"testing"
	"time"

	"github.com/reugn/go-quartz/quartz"
	"github.com/stretchr/testify/require"

	gerrors "github.com/tochemey/goakt/v4/errors"
	"github.com/tochemey/goakt/v4/internal/pause"
	"github.com/tochemey/goakt/v4/log"
)

func TestGrainTimersScheduleOnce(t *testing.T) {
	timers, deliveries := newTestGrainTimers()
	timers.start()

	message := "tick"
	reference, err := timers.scheduleOnce(message, 10*time.Millisecond)
	require.NoError(t, err)
	require.NotEmpty(t, reference)

	entry := expectDelivery(t, deliveries)
	require.Equal(t, message, entry.message)
	require.Equal(t, reference, entry.reference)

	// a one-shot is spent at fire time: it left the registry before delivery,
	// so cancelling it now reports it as gone
	require.Equal(t, 0, entriesLen(timers))
	require.ErrorIs(t, timers.cancel(reference), gerrors.ErrScheduledReferenceNotFound)
}

func TestGrainTimersScheduleOnceNonPositiveDelayFiresImmediately(t *testing.T) {
	timers, deliveries := newTestGrainTimers()
	timers.start()

	_, err := timers.scheduleOnce("tick", 0)
	require.NoError(t, err)

	expectDelivery(t, deliveries)
}

func TestGrainTimersScheduleInterval(t *testing.T) {
	timers, deliveries := newTestGrainTimers()
	timers.start()

	reference, err := timers.scheduleInterval("tick", 10*time.Millisecond)
	require.NoError(t, err)

	// fixed cadence: ticks keep coming without anyone acknowledging them
	first := expectDelivery(t, deliveries)
	second := expectDelivery(t, deliveries)
	require.Equal(t, reference, first.reference)
	require.Equal(t, reference, second.reference)

	// the entry survives ticks; it only goes away on cancel or close
	require.Equal(t, 1, entriesLen(timers))
	require.NoError(t, timers.cancel(reference))
	require.Equal(t, 0, entriesLen(timers))
}

func TestGrainTimersScheduleIntervalRejectsNonPositiveInterval(t *testing.T) {
	timers, _ := newTestGrainTimers()
	timers.start()

	_, err := timers.scheduleInterval("tick", 0)
	require.ErrorIs(t, err, gerrors.ErrInvalidTimerInterval)

	_, err = timers.scheduleInterval("tick", -time.Second)
	require.ErrorIs(t, err, gerrors.ErrInvalidTimerInterval)
}

func TestGrainTimersScheduleCronRejectsInvalidExpression(t *testing.T) {
	timers, _ := newTestGrainTimers()
	timers.start()

	_, err := timers.scheduleCron("tick", "not a cron expression")
	require.Error(t, err)
	require.Equal(t, 0, entriesLen(timers))
}

func TestGrainTimersCronFireRearmsAndDelivers(t *testing.T) {
	timers, deliveries := newTestGrainTimers()

	// registered on a registry that has not started so ticks can be driven
	// deterministically through fire without racing a real timer
	reference, err := timers.scheduleCron("tick", everySecondCron)
	require.NoError(t, err)
	entry := entryOf(t, timers, reference)

	// every fire re-arms for the next cron instant and delivers
	timers.fire(entry)
	expectDelivery(t, deliveries)
	require.True(t, entryTimerStarted(timers, reference))

	timers.fire(entry)
	expectDelivery(t, deliveries)
	require.Equal(t, 1, entriesLen(timers))
}

func TestGrainTimersCancelBeforeFire(t *testing.T) {
	timers, deliveries := newTestGrainTimers()
	timers.start()

	reference, err := timers.scheduleOnce("tick", 80*time.Millisecond)
	require.NoError(t, err)

	require.NoError(t, timers.cancel(reference))
	require.Equal(t, 0, entriesLen(timers))

	expectNoDelivery(t, deliveries, 200*time.Millisecond)
}

func TestGrainTimersCancelDuringInFlightTick(t *testing.T) {
	timers, deliveries := newTestGrainTimers()

	reference, err := timers.scheduleInterval("tick", time.Hour)
	require.NoError(t, err)
	entry := entryOf(t, timers, reference)

	// deliver a tick, then cancel while it is still being processed: the
	// cancelled flag is what makes the tick handler drop the in-flight tick
	timers.fire(entry)
	expectDelivery(t, deliveries)
	require.NoError(t, timers.cancel(reference))
	require.True(t, entry.cancelled.Load())

	require.Equal(t, 0, entriesLen(timers))
	expectNoDelivery(t, deliveries, 50*time.Millisecond)
}

func TestGrainTimersCancelUnknownReference(t *testing.T) {
	timers, _ := newTestGrainTimers()
	timers.start()

	require.ErrorIs(t, timers.cancel("unknown"), gerrors.ErrScheduledReferenceNotFound)
}

func TestGrainTimersDuplicateReferenceReplaces(t *testing.T) {
	timers, deliveries := newTestGrainTimers()
	timers.start()

	_, err := timers.scheduleOnce("old", time.Hour, WithTimerReference("dup"))
	require.NoError(t, err)
	replaced := entryOf(t, timers, "dup")

	_, err = timers.scheduleOnce("new", 10*time.Millisecond, WithTimerReference("dup"))
	require.NoError(t, err)

	require.True(t, replaced.cancelled.Load())
	require.Equal(t, 1, entriesLen(timers))

	entry := expectDelivery(t, deliveries)
	require.Equal(t, "new", entry.message)
}

func TestGrainTimersDeferredStart(t *testing.T) {
	timers, deliveries := newTestGrainTimers()

	// registered before start: nothing may fire yet, even past the delay
	_, err := timers.scheduleOnce("tick", 10*time.Millisecond)
	require.NoError(t, err)
	expectNoDelivery(t, deliveries, 100*time.Millisecond)

	timers.start()
	expectDelivery(t, deliveries)
}

func TestGrainTimersStartIsIdempotent(t *testing.T) {
	timers, deliveries := newTestGrainTimers()

	_, err := timers.scheduleOnce("tick", 20*time.Millisecond)
	require.NoError(t, err)

	timers.start()
	timers.start()

	expectDelivery(t, deliveries)
	expectNoDelivery(t, deliveries, 100*time.Millisecond)
}

func TestGrainTimersStop(t *testing.T) {
	timers, deliveries := newTestGrainTimers()
	timers.start()

	_, err := timers.scheduleOnce("tick", 50*time.Millisecond)
	require.NoError(t, err)
	reference, err := timers.scheduleInterval("tick", 50*time.Millisecond)
	require.NoError(t, err)

	timers.stop()
	require.Equal(t, 0, entriesLen(timers))
	expectNoDelivery(t, deliveries, 150*time.Millisecond)

	// every operation on a stopped registry is rejected
	_, err = timers.scheduleOnce("tick", time.Second)
	require.ErrorIs(t, err, gerrors.ErrGrainTimersStopped)
	_, err = timers.scheduleInterval("tick", time.Second)
	require.ErrorIs(t, err, gerrors.ErrGrainTimersStopped)
	_, err = timers.scheduleCron("tick", everySecondCron)
	require.ErrorIs(t, err, gerrors.ErrGrainTimersStopped)
	require.ErrorIs(t, timers.cancel(reference), gerrors.ErrGrainTimersStopped)

	// close and start stay no-ops afterwards
	timers.stop()
	timers.start()
}

func TestGrainTimersStopBeforeStart(t *testing.T) {
	timers, deliveries := newTestGrainTimers()

	_, err := timers.scheduleOnce("tick", 10*time.Millisecond)
	require.NoError(t, err)

	timers.stop()
	timers.start()
	expectNoDelivery(t, deliveries, 100*time.Millisecond)
}

func TestGrainTimersFireOnCancelledOrClosed(t *testing.T) {
	timers, deliveries := newTestGrainTimers()

	reference, err := timers.scheduleOnce("tick", time.Hour)
	require.NoError(t, err)
	entry := entryOf(t, timers, reference)

	require.NoError(t, timers.cancel(reference))
	timers.fire(entry)
	expectNoDelivery(t, deliveries, 50*time.Millisecond)

	timers.stop()
	timers.fire(entry)
	expectNoDelivery(t, deliveries, 50*time.Millisecond)
}

func TestGrainTimersCronWithoutNextFireTimeIsRemoved(t *testing.T) {
	timers, deliveries := newTestGrainTimers()

	reference, err := timers.scheduleCron("tick", everySecondCron)
	require.NoError(t, err)
	entry := entryOf(t, timers, reference)

	// an expired run-once trigger errors on NextFireTime, standing in for a cron
	// trigger that has no future fire instants
	expired := quartz.NewRunOnceTrigger(time.Second)
	_, err = expired.NextFireTime(quartz.NowNano())
	require.NoError(t, err)
	entry.trigger = expired

	// the last due tick is still delivered, but the entry cannot fire again and
	// is removed when its next fire is scheduled
	timers.fire(entry)
	expectDelivery(t, deliveries)
	require.Equal(t, 0, entriesLen(timers))
}

func TestGrainTimersKeepAlivePropagates(t *testing.T) {
	timers, _ := newTestGrainTimers()

	reference, err := timers.scheduleOnce("tick", time.Hour, WithTimerKeepAlive())
	require.NoError(t, err)
	require.True(t, entryOf(t, timers, reference).keepAlive)

	reference, err = timers.scheduleInterval("tick", time.Hour)
	require.NoError(t, err)
	require.False(t, entryOf(t, timers, reference).keepAlive)
}

func TestGrainTimerScheduleOnceDeliversToGrain(t *testing.T) {
	fx := spawnTimerProbeGrain(t)

	_, err := fx.props.ScheduleOnce("tick-once", 20*time.Millisecond)
	require.NoError(t, err)

	require.Equal(t, "tick-once", expectGrainMessage(t, fx.grain))

	// a one-shot is spent at fire time: once its tick arrived, it is gone
	require.Equal(t, 0, entriesLen(fx.pid.getTimers()))
}

func TestGrainTimerIntervalDeliversUntilCancelled(t *testing.T) {
	fx := spawnTimerProbeGrain(t)

	reference, err := fx.props.Schedule("beat", 30*time.Millisecond)
	require.NoError(t, err)

	for range 3 {
		require.Equal(t, "beat", expectGrainMessage(t, fx.grain))
	}

	require.NoError(t, fx.props.CancelSchedule(reference))

	// drain any tick already in flight, then the beat must stop
	pause.For(100 * time.Millisecond)
	for len(fx.grain.received) > 0 {
		<-fx.grain.received
	}
	expectNoGrainMessage(t, fx.grain, 200*time.Millisecond)
}

func TestGrainTimerTickDoesNotPreventPassivation(t *testing.T) {
	fx := spawnTimerProbeGrain(t, WithGrainDeactivateAfter(300*time.Millisecond))

	_, err := fx.props.Schedule("beat", 50*time.Millisecond)
	require.NoError(t, err)

	// ticks are flowing, yet they do not reset the passivation clock, so the
	// grain must still passivate on schedule
	require.Equal(t, "beat", expectGrainMessage(t, fx.grain))
	require.Eventually(t, func() bool {
		return !fx.pid.isActive()
	}, 3*time.Second, 20*time.Millisecond)

	// deactivation stopped the registry: the beat must stop
	pause.For(100 * time.Millisecond)
	for len(fx.grain.received) > 0 {
		<-fx.grain.received
	}
	expectNoGrainMessage(t, fx.grain, 200*time.Millisecond)
}

func TestGrainTimerKeepAliveTickPreventsPassivation(t *testing.T) {
	fx := spawnTimerProbeGrain(t, WithGrainDeactivateAfter(400*time.Millisecond))

	reference, err := fx.props.Schedule("beat", 50*time.Millisecond, WithTimerKeepAlive())
	require.NoError(t, err)

	// each tick resets the passivation clock: well past the deactivate-after
	// window the grain must still be active
	require.Equal(t, "beat", expectGrainMessage(t, fx.grain))
	pause.For(3 * 400 * time.Millisecond)
	require.True(t, fx.pid.isActive())

	// once the keep-alive beat stops, passivation proceeds
	require.NoError(t, fx.props.CancelSchedule(reference))
	require.Eventually(t, func() bool {
		return !fx.pid.isActive()
	}, 3*time.Second, 20*time.Millisecond)
}

func TestGrainTimerTickPanicKeepsTimerRunning(t *testing.T) {
	fx := spawnTimerProbeGrain(t)

	_, err := fx.props.Schedule("panic", 30*time.Millisecond)
	require.NoError(t, err)

	// a panicking handler is recovered like any other turn and must not stop
	// the interval timer
	require.Equal(t, "panic", expectGrainMessage(t, fx.grain))
	require.Equal(t, "panic", expectGrainMessage(t, fx.grain))
}

func TestGrainTimerTickErrorKeepsTimerRunning(t *testing.T) {
	fx := spawnTimerProbeGrain(t)

	_, err := fx.props.Schedule("fail", 30*time.Millisecond)
	require.NoError(t, err)

	// a handler reporting an error only gets it logged; the timer keeps firing
	require.Equal(t, "fail", expectGrainMessage(t, fx.grain))
	require.Equal(t, "fail", expectGrainMessage(t, fx.grain))
}

func TestGrainActivationFailureClosesTimers(t *testing.T) {
	ctx := context.Background()
	grain := NewMockTimerProbeGrain()
	pid := newTestGrainPID(grain, "activation-failure")

	// OnActivate registers a timer and then fails: the timer must never fire
	var registry *grainTimers
	var entry *grainTimerEntry

	grain.onActivate = func(props *GrainProps) error {
		reference, err := props.ScheduleOnce("never", 10*time.Millisecond)
		require.NoError(t, err)
		registry = pid.getTimers()
		entry = entryOf(t, registry, reference)
		return errors.New("boom")
	}

	require.ErrorIs(t, pid.activate(ctx), gerrors.ErrGrainActivationFailure)

	// the failed activation dropped its registry, and the one OnActivate created
	// is stopped with its entry cancelled
	require.Nil(t, pid.getTimers())
	require.Equal(t, 0, entriesLen(registry))
	require.True(t, entry.cancelled.Load())

	// late scheduling finds no activation to create a registry for
	_, err := newGrainProps(pid.identity, pid.actorSystem, nil, pid).ScheduleOnce("late", time.Second)
	require.ErrorIs(t, err, gerrors.ErrGrainTimersStopped)
}

func TestGrainActivationPanicClosesTimers(t *testing.T) {
	ctx := context.Background()
	grain := NewMockTimerProbeGrain()
	pid := newTestGrainPID(grain, "activation-panic")

	var registry *grainTimers
	var entry *grainTimerEntry

	grain.onActivate = func(props *GrainProps) error {
		reference, err := props.ScheduleOnce("never", 10*time.Millisecond)
		require.NoError(t, err)
		registry = pid.getTimers()
		entry = entryOf(t, registry, reference)
		panic("boom")
	}

	require.ErrorIs(t, pid.activate(ctx), gerrors.ErrGrainActivationFailure)

	require.Nil(t, pid.getTimers())
	require.Equal(t, 0, entriesLen(registry))
	require.True(t, entry.cancelled.Load())

	_, err := newGrainProps(pid.identity, pid.actorSystem, nil, pid).ScheduleOnce("late", time.Second)
	require.ErrorIs(t, err, gerrors.ErrGrainTimersStopped)
}

func TestGrainTimerRegisteredInOnActivateStaysDormantUntilActive(t *testing.T) {
	ctx := context.Background()
	grain := NewMockTimerProbeGrain()
	pid := newTestGrainPID(grain, "dormant-until-active")

	// registered from OnActivate the timer must stay dormant: were it started
	// right away, a short delay could fire into the not-yet-active grain
	var reference string
	grain.onActivate = func(props *GrainProps) error {
		var err error
		reference, err = props.ScheduleOnce("tick", time.Hour)
		require.NoError(t, err)
		require.False(t, entryTimerStarted(pid.getTimers(), reference))
		return nil
	}

	require.NoError(t, pid.activate(ctx))
	require.True(t, entryTimerStarted(pid.getTimers(), reference))
}

func TestGrainTimerLateRegistrationFromOnDeactivateRejected(t *testing.T) {
	ctx := context.Background()
	fx := spawnTimerProbeGrain(t)

	// the registry closes before OnDeactivate runs, so the hook cannot plant a
	// timer into the deactivated grain
	var hookErr error
	fx.grain.onDeactivate = func(*GrainProps) error {
		_, hookErr = fx.props.ScheduleOnce("late", time.Second)
		return nil
	}

	require.NoError(t, fx.pid.deactivate(ctx))
	require.ErrorIs(t, hookErr, gerrors.ErrGrainTimersStopped)
}

func TestGrainTimerFreshRegistryAcrossReactivation(t *testing.T) {
	ctx := context.Background()
	fx := spawnTimerProbeGrain(t)

	_, err := fx.props.Schedule("beat", time.Hour)
	require.NoError(t, err)
	oldRegistry := fx.pid.getTimers()
	require.NotNil(t, oldRegistry)

	// a reused grainPID must not carry the previous activation's registry
	require.NoError(t, fx.pid.deactivate(ctx))
	require.NoError(t, fx.pid.activate(ctx))

	// the new activation starts with none: its first schedule call creates one
	require.Nil(t, fx.pid.getTimers())

	_, err = fx.props.ScheduleOnce("fresh", time.Hour)
	require.NoError(t, err)

	newRegistry := fx.pid.getTimers()
	require.NotSame(t, oldRegistry, newRegistry)
	require.Equal(t, 1, entriesLen(newRegistry))

	// the old registry stays stopped
	_, err = oldRegistry.scheduleOnce("stale", time.Second)
	require.ErrorIs(t, err, gerrors.ErrGrainTimersStopped)
}

func TestGrainTimerStopsOnSystemShutdown(t *testing.T) {
	fx := spawnTimerProbeGrain(t)

	_, err := fx.props.Schedule("beat", 30*time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, "beat", expectGrainMessage(t, fx.grain))

	// shutdown deactivates the grain through the PoisonPill path, which must
	// close the registry like any other deactivation
	require.NoError(t, fx.system.Stop(context.Background()))
	require.False(t, fx.pid.isActive())

	_, err = fx.props.ScheduleOnce("late", time.Second)
	require.ErrorIs(t, err, gerrors.ErrGrainTimersStopped)
}

func TestGrainTimerScheduledFromOnActivate(t *testing.T) {
	ctx := context.Background()

	sys, err := NewActorSystem("grainTimersSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, sys.Start(ctx))
	t.Cleanup(func() { _ = sys.Stop(context.Background()) })

	// the canonical heartbeat pattern: OnActivate starts the periodic timer
	grain := NewMockTimerProbeGrain()
	grain.onActivate = func(props *GrainProps) error {
		_, err := props.Schedule("activate-beat", 30*time.Millisecond)
		return err
	}

	_, err = sys.GrainIdentity(ctx, "on-activate-timer", func(context.Context) (Grain, error) {
		return grain, nil
	})
	require.NoError(t, err)

	require.Equal(t, "activate-beat", expectGrainMessage(t, grain))
	require.Equal(t, "activate-beat", expectGrainMessage(t, grain))
}

func TestGrainTimerScheduleFromOnReceive(t *testing.T) {
	fx := spawnTimerProbeGrain(t)

	// a grain schedules a timer to itself from its own message handler
	scheduled := make(chan error, 1)
	fx.grain.onReceive = func(ctx *GrainContext) bool {
		if ctx.Message() == "kick" {
			_, err := ctx.ScheduleOnce("ctx-tick", 20*time.Millisecond)
			scheduled <- err
			ctx.NoErr()
			return true
		}
		return false
	}

	require.NoError(t, fx.system.TellGrain(context.Background(), fx.identity, "kick"))
	require.NoError(t, <-scheduled)

	require.Equal(t, "kick", expectGrainMessage(t, fx.grain))
	require.Equal(t, "ctx-tick", expectGrainMessage(t, fx.grain))
}

func TestGrainContextTimerAPI(t *testing.T) {
	fx := spawnTimerProbeGrain(t)

	gctx := getGrainContext(0).build(context.Background(), fx.pid, fx.system, fx.identity, "probe", grainTell)

	reference, err := gctx.ScheduleOnce("once", time.Hour, WithTimerReference("ctx-once"))
	require.NoError(t, err)
	require.Equal(t, "ctx-once", reference)
	require.NoError(t, gctx.CancelSchedule(reference))

	reference, err = gctx.Schedule("beat", time.Hour)
	require.NoError(t, err)
	require.NoError(t, gctx.CancelSchedule(reference))

	_, err = gctx.Schedule("beat", 0)
	require.ErrorIs(t, err, gerrors.ErrInvalidTimerInterval)

	reference, err = gctx.ScheduleWithCron("cron", everySecondCron)
	require.NoError(t, err)
	require.NoError(t, gctx.CancelSchedule(reference))

	_, err = gctx.ScheduleWithCron("cron", "not a cron expression")
	require.Error(t, err)
}

func TestGrainPropsTimerAPI(t *testing.T) {
	fx := spawnTimerProbeGrain(t)

	reference, err := fx.props.ScheduleOnce("once", time.Hour, WithTimerReference("props-once"))
	require.NoError(t, err)
	require.Equal(t, "props-once", reference)
	require.NoError(t, fx.props.CancelSchedule(reference))

	reference, err = fx.props.Schedule("beat", time.Hour)
	require.NoError(t, err)
	require.NoError(t, fx.props.CancelSchedule(reference))

	reference, err = fx.props.ScheduleWithCron("cron", everySecondCron)
	require.NoError(t, err)
	require.NoError(t, fx.props.CancelSchedule(reference))
}

func TestGrainContextTimersOnDeactivatedGrain(t *testing.T) {
	ctx := context.Background()
	fx := spawnTimerProbeGrain(t)

	require.NoError(t, fx.pid.deactivate(ctx))

	// every scheduling operation on a deactivated grain is rejected
	gctx := getGrainContext(0).build(ctx, fx.pid, fx.system, fx.identity, "probe", grainTell)

	_, err := gctx.ScheduleOnce("tick", time.Second)
	require.ErrorIs(t, err, gerrors.ErrGrainTimersStopped)

	_, err = gctx.Schedule("tick", time.Second)
	require.ErrorIs(t, err, gerrors.ErrGrainTimersStopped)

	_, err = gctx.ScheduleWithCron("tick", everySecondCron)
	require.ErrorIs(t, err, gerrors.ErrGrainTimersStopped)

	require.ErrorIs(t, gctx.CancelSchedule("tick"), gerrors.ErrGrainTimersStopped)
}

func TestGrainContextTimersOnNeverActivatedGrain(t *testing.T) {
	grain := NewMockTimerProbeGrain()
	pid := newTestGrainPID(grain, "never-activated")

	// a grain process that never activated has no registry to schedule into
	gctx := getGrainContext(0).build(context.Background(), pid, nil, pid.getIdentity(), "probe", grainTell)

	_, err := gctx.ScheduleOnce("tick", time.Second)
	require.ErrorIs(t, err, gerrors.ErrGrainTimersStopped)

	_, err = gctx.Schedule("tick", time.Second)
	require.ErrorIs(t, err, gerrors.ErrGrainTimersStopped)

	_, err = gctx.ScheduleWithCron("tick", everySecondCron)
	require.ErrorIs(t, err, gerrors.ErrGrainTimersStopped)

	require.ErrorIs(t, gctx.CancelSchedule("tick"), gerrors.ErrGrainTimersStopped)
}

func TestGrainPIDDeliverTimerTickInactiveGrain(t *testing.T) {
	pid := &grainPID{}
	pid.attachMailbox(0)

	// an inactive grain drops the tick before it ever reaches the mailbox
	pid.deliverTimerTick(&grainTimerEntry{reference: "tick"})
	require.True(t, pid.mailboxEmpty())
}

func TestGrainPIDDeliverTimerTickMailboxFull(t *testing.T) {
	grain := NewMockTimerProbeGrain()
	pid := &grainPID{
		grain:       grain,
		identity:    newGrainIdentity(grain, "mailbox-full"),
		actorSystem: &actorSystem{logger: log.NewSlog(log.WarningLevel, io.Discard)},
	}
	pid.attachMailbox(1)
	pid.activated.Store(true)

	// a full mailbox loses only this tick; the drop is logged
	require.NoError(t, pid.boundedMailbox.Enqueue(&GrainContext{}))
	pid.deliverTimerTick(&grainTimerEntry{reference: "tick"})
	require.EqualValues(t, 1, pid.boundedMailbox.Len())

	// The dropped tick returns its acknowledgment channel, so a later drop
	// reuses it and allocates nothing. The pool is per processor and may drop
	// a channel at any time, so reuse is looked for over a run of drops.
	pid.actorSystem = &actorSystem{logger: log.DiscardLogger}
	entry := &grainTimerEntry{reference: "tick"}

	require.Eventually(t, func() bool {
		return testing.AllocsPerRun(1, func() { pid.deliverTimerTick(entry) }) == 0
	}, time.Second, time.Millisecond, "a dropped tick must return its acknowledgment channel")
}

func TestGrainPIDReportTimerTickFailure(t *testing.T) {
	grain := NewMockTimerProbeGrain()
	pid := &grainPID{
		grain:       grain,
		identity:    newGrainIdentity(grain, "tick-failure"),
		actorSystem: &actorSystem{logger: log.NewSlog(log.WarningLevel, io.Discard)},
	}

	entry := &grainTimerEntry{reference: "tick"}
	grainContext := getGrainContext(0)
	grainContext.build(context.Background(), pid, nil, pid.getIdentity(), &grainTimerTick{entry: entry}, grainTell)

	// an error reported during the tick is drained and logged
	grainContext.Err(errors.New("boom"))
	pid.reportTimerTickFailure(grainContext, entry)

	// nothing pending is a no-op
	pid.reportTimerTickFailure(grainContext, entry)
}

func TestGrainPIDHandleTimerTickDrops(t *testing.T) {
	grain := NewMockTimerProbeGrain()
	pid := &grainPID{
		grain:       grain,
		identity:    newGrainIdentity(grain, "drops"),
		actorSystem: &actorSystem{logger: log.DiscardLogger},
	}
	pid.activated.Store(true)

	tickContext := func(entry *grainTimerEntry) *GrainContext {
		grainContext := getGrainContext(0)
		return grainContext.build(context.Background(), pid, nil, pid.getIdentity(), &grainTimerTick{entry: entry}, grainTell)
	}

	// cancelled entry: the tick was in the mailbox when its timer was cancelled
	cancelled := &grainTimerEntry{reference: "tick", message: "m"}
	cancelled.cancelled.Store(true)
	cancelledContext := tickContext(cancelled)
	pid.handleTimerTick(cancelledContext, time.Now())
	require.Empty(t, grain.received)
	require.Nil(t, cancelledContext.err, "a dropped tick must return its acknowledgment channel")

	// inactive grain: the tick arrived while the grain deactivates
	pid.activated.Store(false)
	inactiveContext := tickContext(&grainTimerEntry{reference: "tick", message: "m"})
	pid.handleTimerTick(inactiveContext, time.Now())
	require.Empty(t, grain.received)
	require.Nil(t, inactiveContext.err, "a dropped tick must return its acknowledgment channel")

	require.Zero(t, pid.processedCount.Load())
}

// TestGrainPIDHandleTimerTickReturnsItsAckChannel verifies that a handled tick
// gives its acknowledgment channel back to the pool, empty and detached from
// the context, whether the handler succeeded, failed or reported nothing.
func TestGrainPIDHandleTimerTickReturnsItsAckChannel(t *testing.T) {
	failure := errors.New("boom")
	outcomes := map[string]func(*GrainContext){
		"success":  func(gctx *GrainContext) { gctx.NoErr() },
		"failure":  func(gctx *GrainContext) { gctx.Err(failure) },
		"no reply": func(*GrainContext) {},
	}

	for name, receive := range outcomes {
		t.Run(name, func(t *testing.T) {
			grain := &MockScriptedGrain{receive: receive}
			pid := &grainPID{
				grain:       grain,
				identity:    newGrainIdentity(grain, "tick-channel"),
				actorSystem: &actorSystem{logger: log.DiscardLogger},
			}
			pid.activated.Store(true)

			entry := &grainTimerEntry{reference: "tick", message: "m"}
			grainContext := getGrainContext(0)
			grainContext.build(context.Background(), pid, nil, pid.getIdentity(), &grainTimerTick{entry: entry}, grainTell)
			ack := grainContext.err

			pid.handleTimerTick(grainContext, time.Now())

			require.Nil(t, grainContext.err, "a handled tick must detach its acknowledgment channel")
			require.Empty(t, ack, "the channel must go back to the pool empty")

			// a context kept past its turn can no longer reach the channel
			grainContext.Err(failure)
			require.Empty(t, ack)
		})
	}
}

func TestGrainPIDHandleTimerTickActivityMarking(t *testing.T) {
	grain := NewMockTimerProbeGrain()
	pid := &grainPID{
		grain:       grain,
		identity:    newGrainIdentity(grain, "activity"),
		actorSystem: &actorSystem{logger: log.DiscardLogger},
	}
	pid.activated.Store(true)

	tickContext := func(entry *grainTimerEntry) *GrainContext {
		grainContext := getGrainContext(0)
		return grainContext.build(context.Background(), pid, nil, pid.getIdentity(), &grainTimerTick{entry: entry}, grainTell)
	}

	// a plain tick is delivered with the timer's message but does not count as
	// passivation activity
	pid.handleTimerTick(tickContext(&grainTimerEntry{reference: "plain", message: "hello"}), time.Now())
	require.Equal(t, "hello", <-grain.received)
	require.Zero(t, pid.latestReceiveTimeNano.Load())

	// a keep-alive tick does
	pid.handleTimerTick(tickContext(&grainTimerEntry{reference: "keep", message: "hello", keepAlive: true}), time.Now())
	require.Equal(t, "hello", <-grain.received)
	require.NotZero(t, pid.latestReceiveTimeNano.Load())
	require.EqualValues(t, 2, pid.processedCount.Load())
}

func TestGrainTimersCronEndToEnd(t *testing.T) {
	timers, deliveries := newTestGrainTimers()
	timers.start()

	// a real cron fire takes up to a full second to come due
	reference, err := timers.scheduleCron("tick", everySecondCron)
	require.NoError(t, err)

	entry := expectDelivery(t, deliveries)
	require.Equal(t, reference, entry.reference)

	// the entry survives ticks and stays registered
	require.Equal(t, 1, entriesLen(timers))
	require.NoError(t, timers.cancel(reference))
}

// TestGrainTimersMapAllocatedByFirstRegistration checks that a registry pays
// for its entry map only once a timer is actually scheduled into it.
func TestGrainTimersMapAllocatedByFirstRegistration(t *testing.T) {
	timers := newGrainTimers(NewMockTimerSink())

	// a registry nobody scheduled into carries no entry map
	require.Nil(t, timers.entries)
	require.ErrorIs(t, timers.cancel("missing"), gerrors.ErrScheduledReferenceNotFound)

	// starting and stopping an empty registry ranges over the absent map
	timers.start()
	timers.stop()

	_, err := timers.scheduleOnce("tick", time.Hour)
	require.ErrorIs(t, err, gerrors.ErrGrainTimersStopped)
	require.Nil(t, timers.entries)

	// the first registration is what allocates the map
	fresh := newGrainTimers(NewMockTimerSink())
	_, err = fresh.scheduleOnce("tick", time.Hour)
	require.NoError(t, err)
	require.NotNil(t, fresh.entries)
	require.Equal(t, 1, entriesLen(fresh))
}

// TestGrainTimerRegistryOnDemand checks that the timer registry is created by
// the first schedule call of an activation, rejected outside one, and that the
// phase tracks the activation lifecycle.
func TestGrainTimerRegistryOnDemand(t *testing.T) {
	ctx := context.Background()

	// activateGrain starts a system and returns the process of an activated grain.
	activateGrain := func(t *testing.T, name string, grain Grain) *grainPID {
		t.Helper()

		sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))
		t.Cleanup(func() { _ = sys.Stop(context.Background()) })

		identity, err := sys.GrainIdentity(ctx, name, func(context.Context) (Grain, error) {
			return grain, nil
		})
		require.NoError(t, err)

		pid, ok := sys.(*actorSystem).grains.Get(identity.String())
		require.True(t, ok)
		require.True(t, pid.isActive())

		return pid
	}

	t.Run("nil until the first schedule", func(t *testing.T) {
		pid := activateGrain(t, "on-demand", NewMockTimerProbeGrain())

		// an activation that never scheduled a timer carries no registry
		require.Nil(t, pid.getTimers())

		registry, err := pid.timerRegistry()
		require.NoError(t, err)
		require.NotNil(t, registry)

		// the activation keeps the registry its first schedule call created
		again, err := pid.timerRegistry()
		require.NoError(t, err)
		require.Same(t, registry, again)
		require.Same(t, registry, pid.getTimers())

		// created while the grain is active, so its timers are armed at once
		reference, err := registry.scheduleOnce("tick", time.Hour)
		require.NoError(t, err)
		require.True(t, entryTimerStarted(registry, reference))
	})

	t.Run("rejected outside an activation", func(t *testing.T) {
		never := newTestGrainPID(NewMockGrain(), "idle")

		_, err := never.timerRegistry()
		require.ErrorIs(t, err, gerrors.ErrGrainTimersStopped)
		require.Nil(t, never.getTimers())

		deactivated := activateGrain(t, "deactivated", NewMockTimerProbeGrain())
		require.NoError(t, deactivated.deactivate(ctx))

		_, err = deactivated.timerRegistry()
		require.ErrorIs(t, err, gerrors.ErrGrainTimersStopped)
		require.Nil(t, deactivated.getTimers())
	})

	t.Run("phase moves with the activation", func(t *testing.T) {
		grain := NewMockTimerProbeGrain()
		pid := newTestGrainPID(grain, "phases")

		pid.mu.Lock()
		phase := pid.phase
		pid.mu.Unlock()
		require.Equal(t, grainInactive, phase)

		var hookPhase grainPhase
		grain.onActivate = func(*GrainProps) error {
			pid.mu.Lock()
			hookPhase = pid.phase
			pid.mu.Unlock()
			return nil
		}

		require.NoError(t, pid.activate(ctx))
		require.Equal(t, grainActivating, hookPhase)

		pid.mu.Lock()
		phase = pid.phase
		pid.mu.Unlock()
		require.Equal(t, grainActive, phase)

		// deactivation puts the process back outside an activation
		deactivated := activateGrain(t, "phase-deactivated", NewMockTimerProbeGrain())
		require.NoError(t, deactivated.deactivate(ctx))

		deactivated.mu.Lock()
		phase = deactivated.phase
		deactivated.mu.Unlock()
		require.Equal(t, grainInactive, phase)
	})
}
