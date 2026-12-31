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
	"bytes"
	"context"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	noopmetric "go.opentelemetry.io/otel/metric/noop"
	"go.uber.org/atomic"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"

	"github.com/tochemey/goakt/v4/breaker"
	"github.com/tochemey/goakt/v4/errors"
	"github.com/tochemey/goakt/v4/extension"
	"github.com/tochemey/goakt/v4/internal/address"
	"github.com/tochemey/goakt/v4/internal/commands"
	"github.com/tochemey/goakt/v4/internal/internalpb"
	"github.com/tochemey/goakt/v4/internal/metric"
	dynaport "github.com/tochemey/goakt/v4/internal/net"
	"github.com/tochemey/goakt/v4/internal/pause"
	"github.com/tochemey/goakt/v4/internal/types"
	"github.com/tochemey/goakt/v4/internal/xsync"
	"github.com/tochemey/goakt/v4/log"
	mockscluster "github.com/tochemey/goakt/v4/mocks/cluster"
	testkit "github.com/tochemey/goakt/v4/mocks/discovery"
	mocksremote "github.com/tochemey/goakt/v4/mocks/remoteclient"
	"github.com/tochemey/goakt/v4/passivation"
	"github.com/tochemey/goakt/v4/reentrancy"
	"github.com/tochemey/goakt/v4/remote"
	"github.com/tochemey/goakt/v4/supervisor"
	"github.com/tochemey/goakt/v4/test/data/testpb"
)

func TestReceive(t *testing.T) {
	t.Run("With happy path", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)
		host := "127.0.0.1"

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the actor ref
		pid, err := actorSystem.Spawn(ctx, "name", NewMockActor())
		require.NoError(t, err)
		assert.NotNil(t, pid)

		pause.For(time.Second)

		// let us send 10 messages to the actor
		count := 10
		for range count {
			envelope := newTellEnvelope(ctx, actorSystem.NoSender(), new(testpb.TestSend))

			pid.doReceive(envelope)
		}

		pause.For(500 * time.Millisecond)
		assert.Zero(t, pid.ChildrenCount())
		assert.NotZero(t, pid.LatestProcessedDuration())
		assert.EqualValues(t, 10, pid.ProcessedCount()-1) // 1 because of the PostStart message
		metric := pid.Metric(ctx)
		require.NotNil(t, metric)
		assert.NotZero(t, metric.LatestProcessedDuration())
		assert.Zero(t, metric.ChidrenCount())
		assert.EqualValues(t, 10, metric.ProcessedCount())
		assert.NotZero(t, metric.Uptime())
		assert.Zero(t, metric.RestartCount())
		assert.Zero(t, metric.StashSize())
		assert.Zero(t, metric.DeadlettersCount())
		assert.Zero(t, metric.FailureCount())
		assert.Zero(t, metric.ReinstateCount())
		assert.Zero(t, metric.UnhandledCount())

		// stop the actor
		err = pid.Shutdown(ctx)
		assert.NoError(t, err)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("When mailbox returns an error", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)
		host := "127.0.0.1"

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		consumer, err := actorSystem.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, consumer)

		// this mailbox cannot enqueue messages, so any message sent to the actor
		// is turned into a deadletter
		mailbox := NewMockFailingMailbox()
		pid, err := actorSystem.Spawn(ctx, "name", NewMockActor(), WithMailbox(mailbox))
		require.NoError(t, err)
		require.NotNil(t, pid)

		message := new(testpb.TestSend)
		err = Tell(ctx, pid, message)
		require.NoError(t, err)

		pause.For(time.Second)

		var items []*Deadletter
		for message := range consumer.Iterator() {
			payload := message.Payload()
			// only listening to deadletter
			deadletter, ok := payload.(*Deadletter)
			if ok {
				items = append(items, deadletter)
			}
		}

		// unsubscribe the consumer
		err = actorSystem.Unsubscribe(consumer)
		require.NoError(t, err)
		require.NotEmpty(t, items)
		deadletter := items[0]
		actual, ok := deadletter.Message().(*testpb.TestSend)
		require.True(t, ok)
		require.NotNil(t, actual)

		assert.NoError(t, actorSystem.Stop(ctx))
	})
}

func TestMessageOrdering(t *testing.T) {
	ctx := context.Background()
	actorSystem, err := NewActorSystem("fifo", WithLogger(log.DiscardLogger))
	require.NoError(t, err)

	require.NoError(t, actorSystem.Start(ctx))
	defer func() { _ = actorSystem.Stop(ctx) }()

	expected := 128
	fifoActor := NewMockOrderRecordingActor(expected)
	pidName := "fifo-" + uuid.NewString()
	pid, err := actorSystem.Spawn(ctx, pidName, fifoActor)
	require.NoError(t, err)
	defer func() { _ = pid.Shutdown(ctx) }()

	for i := range expected {
		msg := testpb.TestCount_builder{Value: int32(i)}.Build()
		require.NoError(t, Tell(ctx, pid, msg))
	}

	select {
	case <-fifoActor.Done():
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for FIFO actor to receive %d messages", expected)
	}

	require.Len(t, fifoActor.Seen(), expected)
	expectedOrder := make([]int32, expected)
	for i := range expectedOrder {
		expectedOrder[i] = int32(i)
	}
	assert.Equal(t, expectedOrder, fifoActor.Seen())
}

func TestPassivation(t *testing.T) {
	t.Run("With actor shutdown failure", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))
		pause.For(time.Second)

		// create the actor path
		pid, err := actorSystem.Spawn(ctx, "test", &MockPostStopFailingActor{},
			WithPassivationStrategy(passivation.NewTimeBasedStrategy(passivateAfter)),
		)
		require.NoError(t, err)
		assert.NotNil(t, pid)

		// let us sleep for some time to make the actor idle
		wg := sync.WaitGroup{}
		wg.Go(func() {
			pause.For(receivingDelay)
		})
		// block until timer is up
		wg.Wait()

		// let us send a message to the actor
		err = Tell(ctx, pid, new(testpb.TestSend))
		assert.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrDead)

		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With Pause/Resume path", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)
		host := "127.0.0.1"

		// passivation timeout
		timeout := 500 * time.Millisecond

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))
		pause.For(time.Second)

		// create the actor path
		pid, err := actorSystem.Spawn(ctx, "test", NewMockActor(),
			WithPassivationStrategy(passivation.NewTimeBasedStrategy(timeout)))
		require.NoError(t, err)
		assert.NotNil(t, pid)

		pause.For(100 * time.Millisecond)

		// Pause the passivation
		err = Tell(ctx, pid, new(PausePassivation))
		require.NoError(t, err)

		// let us sleep for some time to make the actor idle
		wg := sync.WaitGroup{}
		wg.Go(func() {
			pause.For(time.Second)
		})
		// block until timer is up
		wg.Wait()
		require.True(t, pid.IsRunning())

		// Resume passivation
		err = Tell(ctx, pid, new(ResumePassivation))
		require.NoError(t, err)

		wg = sync.WaitGroup{}
		wg.Go(func() {
			pause.For(time.Second)
		})
		// block until timer is up
		wg.Wait()
		// let us send a message to the actor
		err = Tell(ctx, pid, new(testpb.TestSend))
		assert.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrDead)

		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With Long lived passivation", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)
		host := "127.0.0.1"

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the actor path
		pid, err := actorSystem.Spawn(ctx, "test1", NewMockActor(),
			WithPassivationStrategy(passivation.NewLongLivedStrategy()))
		require.NoError(t, err)
		assert.NotNil(t, pid)

		pid2, err := actorSystem.Spawn(ctx, "test2", NewMockActor(),
			WithPassivationStrategy(passivation.NewTimeBasedStrategy(passivateAfter)))
		require.NoError(t, err)
		assert.NotNil(t, pid)

		// let us sleep for some time to make the actor idle
		wg := sync.WaitGroup{}
		wg.Go(func() {
			pause.For(receivingDelay)
		})
		// block until timer is up
		wg.Wait()

		require.True(t, pid.IsRunning())

		// let us send a message to the actor
		err = Tell(ctx, pid2, new(testpb.TestSend))
		assert.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrDead)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With Messages Count-based passivation", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)
		host := "127.0.0.1"

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the actor path
		pid, err := actorSystem.Spawn(ctx, "test", NewMockActor(),
			WithPassivationStrategy(passivation.NewMessageCountBasedStrategy(2)))
		require.NoError(t, err)
		assert.NotNil(t, pid)

		// create two messages
		for range 2 {
			err = Tell(ctx, pid, new(testpb.TestSend))
			require.NoError(t, err)
		}

		pause.For(time.Second)

		// let us send a message to the actor
		err = Tell(ctx, pid, new(testpb.TestSend))
		assert.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrDead)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("Message-count passivation honors pause", func(t *testing.T) {
		ctx := context.TODO()

		system, err := NewActorSystem("pause-passivation", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, system.Start(ctx))
		t.Cleanup(func() { _ = system.Stop(ctx) })

		pid, err := system.Spawn(ctx, "pause-test", NewMockActor(),
			WithPassivationStrategy(passivation.NewMessageCountBasedStrategy(1)))
		require.NoError(t, err)
		require.NotNil(t, pid)

		require.NoError(t, Tell(ctx, pid, new(testpb.TestSend)))
		require.True(t, pid.IsRunning())

		require.NoError(t, Tell(ctx, pid, new(PausePassivation)))

		require.Eventually(t, func() bool {
			return pid.passivationManager != nil &&
				len(pid.passivationManager.messageTriggers) == 0
		}, time.Second, 5*time.Millisecond)

		require.True(t, pid.IsRunning())
	})
	t.Run("With Time-based passivation", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)
		host := "127.0.0.1"

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		// create a subscriber
		consumer, err := actorSystem.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, consumer)

		// create the actor path
		pid, err := actorSystem.Spawn(ctx, "test", NewMockActor(),
			WithPassivationStrategy(passivation.NewTimeBasedStrategy(passivateAfter)))
		require.NoError(t, err)
		assert.NotNil(t, pid)

		// let us sleep for some time to make the actor idle
		wg := sync.WaitGroup{}
		wg.Go(func() {
			pause.For(receivingDelay)
		})
		// block until timer is up
		wg.Wait()

		var passivated []*ActorPassivated
		for event := range consumer.Iterator() {
			payload := event.Payload()
			if actorPassivated, ok := payload.(*ActorPassivated); ok {
				passivated = append(passivated, actorPassivated)
			}
		}

		require.NotEmpty(t, passivated)
		require.Len(t, passivated, 1)
		require.Equal(t, pid.ID(), passivated[0].ActorPath().String())
		require.NotZero(t, passivated[0].PassivatedAt())

		// let us send a message to the actor
		err = Tell(ctx, pid, new(testpb.TestSend))
		assert.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrDead)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With passivation releasing the name", func(t *testing.T) {
		singleProcessor(t)
		ctx := context.Background()
		system, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, system.Start(ctx))
		t.Cleanup(func() { require.NoError(t, system.Stop(ctx)) })

		pid, err := system.Spawn(ctx, "worker", NewMockActor(), WithPassivationStrategy(passivation.NewTimeBasedStrategy(50*time.Millisecond)))
		require.NoError(t, err)
		actors := system.NumActors()

		require.Eventually(t, func() bool { return !pid.IsRunning() }, 2*time.Second, 10*time.Millisecond)

		_, err = system.ActorOf(ctx, "worker")
		require.ErrorIs(t, err, errors.ErrActorNotFound)
		require.Equal(t, actors-1, system.NumActors())
	})
}

func TestRestart(t *testing.T) {
	t.Run("With restart a stopped actor", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		pid, err := actorSystem.Spawn(ctx, "test", NewMockActor(),
			WithPassivationStrategy(passivation.NewTimeBasedStrategy(10*time.Second)),
		)

		require.NoError(t, err)
		assert.NotNil(t, pid)

		pause.For(time.Second)

		assert.NotZero(t, pid.Uptime())

		// stop the actor
		err = pid.Shutdown(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)
		assert.Zero(t, pid.Uptime())

		// let us send a message to the actor
		err = Tell(ctx, pid, new(testpb.TestSend))
		assert.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrDead)

		// restart the actor
		err = pid.Restart(ctx)
		assert.NoError(t, err)
		assert.True(t, pid.IsRunning())
		// the uptime starts again with the new incarnation
		assert.Less(t, pid.Uptime(), int64(2))
		// let us send 10 messages to the actor
		count := 10
		for range count {
			err = Tell(ctx, pid, new(testpb.TestSend))
			assert.NoError(t, err)
		}

		// stop the actor
		err = pid.Shutdown(ctx)
		assert.NoError(t, err)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With restart an actor", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		pid, err := actorSystem.Spawn(ctx, "test", NewMockActor())

		require.NoError(t, err)
		assert.NotNil(t, pid)
		count := 10
		for range count {
			err := Tell(ctx, pid, new(testpb.TestSend))
			assert.NoError(t, err)
		}

		// restart the actor
		err = pid.Restart(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		assert.True(t, pid.IsRunning())

		assert.EqualValues(t, 1, pid.RestartCount())
		// let us send 10 messages to the actor
		for range count {
			err = Tell(ctx, pid, new(testpb.TestSend))
			assert.NoError(t, err)
		}

		// stop the actor
		err = pid.Shutdown(ctx)
		assert.NoError(t, err)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With restart an actor and its descendants", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		pid, err := actorSystem.Spawn(ctx, "test", NewMockActor())
		require.NoError(t, err)
		require.NotNil(t, pid)

		pause.For(time.Second)

		cid, err := pid.SpawnChild(ctx, "child", NewMockActor())
		require.NoError(t, err)
		require.NotNil(t, cid)
		pause.For(500 * time.Millisecond)

		gcid, err := cid.SpawnChild(ctx, "grandchild", NewMockActor())
		require.NoError(t, err)
		require.NotNil(t, gcid)
		pause.For(500 * time.Millisecond)

		metric := actorSystem.Metric(ctx)
		require.NotNil(t, metric)
		require.EqualValues(t, 3, metric.ActorsCount())

		require.EqualValues(t, 1, pid.ChildrenCount())

		// let us send 10 messages to the actor
		count := 10
		for range count {
			err := Tell(ctx, pid, new(testpb.TestSend))
			require.NoError(t, err)
		}

		// restart the actor
		err = pid.Restart(ctx)
		require.NoError(t, err)
		require.True(t, pid.IsRunning())

		pause.For(time.Second)

		metric = actorSystem.Metric(ctx)
		require.NotNil(t, metric)
		require.EqualValues(t, 3, metric.ActorsCount())

		require.EqualValues(t, 1, pid.RestartCount())
		require.EqualValues(t, 1, pid.ChildrenCount())
		require.EqualValues(t, 1, cid.RestartCount())
		require.EqualValues(t, 1, gcid.RestartCount())

		// let us send 10 messages to the actor
		for range count {
			err = Tell(ctx, pid, new(testpb.TestSend))
			assert.NoError(t, err)
		}

		// stop the actor
		err = pid.Shutdown(ctx)
		assert.NoError(t, err)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With restart an actor and its suspended descendant", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		pid, err := actorSystem.Spawn(ctx, "test", NewMockActor())
		require.NoError(t, err)
		require.NotNil(t, pid)

		child, err := pid.SpawnChild(ctx, "child", NewMockSupervised())
		require.NoError(t, err)
		require.NotNil(t, child)

		pause.For(time.Second)

		child.supervisor = newBareSupervisor(supervisor.OneForOneStrategy)

		require.NoError(t, Tell(ctx, child, new(testpb.TestPanic)))
		pause.For(time.Second)

		require.False(t, child.IsRunning())
		require.True(t, child.IsSuspended())

		err = pid.Restart(ctx)
		require.NoError(t, err)
		pause.For(time.Second)

		require.True(t, pid.IsRunning())
		require.True(t, child.IsRunning())
		require.False(t, child.IsSuspended())
		require.EqualValues(t, 1, pid.ChildrenCount())
		require.EqualValues(t, 1, child.RestartCount())

		err = pid.Shutdown(ctx)
		assert.NoError(t, err)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With restart an actor and its descendant failure", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		pid, err := actorSystem.Spawn(ctx, "test", NewMockActor())
		require.NoError(t, err)
		require.NotNil(t, pid)

		child, err := pid.SpawnChild(ctx, "child", NewMockActor())
		require.NoError(t, err)
		require.NotNil(t, child)
		pause.For(500 * time.Millisecond)

		grandchild, err := child.SpawnChild(ctx, "grandchild", NewMockRestartFailingActor())
		require.NoError(t, err)
		require.NotNil(t, grandchild)
		pause.For(500 * time.Millisecond)

		err = pid.Restart(ctx)
		require.Error(t, err)
		require.False(t, pid.IsRunning())

		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With restart subtree reattaches existing nodes", func(t *testing.T) {
		ctx := context.TODO()

		sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)

		system := sys.(*actorSystem)
		system.noSender.Store(&PID{actorSystem: system})
		system.noSender.Load().setState(runningState, true)
		system.dispatcher.start()
		t.Cleanup(func() { system.dispatcher.signalStop() })

		rootAddr := system.actorAddress("root")
		root, err := newPID(ctx, rootAddr, NewMockActor(), &pidSettings{actorSystem: system})
		require.NoError(t, err)

		childAddr := address.NewWithParent("child", rootAddr.System(), rootAddr.Host(), rootAddr.Port(), rootAddr)
		child, err := newPID(ctx, childAddr, NewMockActor(), &pidSettings{actorSystem: system})
		require.NoError(t, err)

		tree := system.tree()
		require.NoError(t, tree.addRootNode(root))
		require.NoError(t, tree.addNode(root, child))

		parentNode, ok := tree.node(root.ID())
		require.True(t, ok)
		delete(parentNode.descendants, child.ID())
		delete(parentNode.watchees, child.ID())

		childNode, ok := tree.node(child.ID())
		require.True(t, ok)
		childNode.parentNode = nil

		child.setState(runningState, false)

		err = restartSubtree(ctx, &restartNode{pid: child}, root, tree, system)
		require.NoError(t, err)

		require.Len(t, root.Children(), 1)
		require.Equal(t, root.ID(), child.Parent().ID())
	})
	t.Run("With restart subtree ignores non-running descendants", func(t *testing.T) {
		ctx := context.TODO()

		sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)

		system := sys.(*actorSystem)
		system.noSender.Store(&PID{actorSystem: system})
		system.noSender.Load().setState(runningState, true)
		system.dispatcher.start()
		t.Cleanup(func() { system.dispatcher.signalStop() })

		rootAddr := system.actorAddress("root")
		root, err := newPID(ctx, rootAddr, NewMockActor(), &pidSettings{actorSystem: system})
		require.NoError(t, err)

		childAddr := address.NewWithParent("child", rootAddr.System(), rootAddr.Host(), rootAddr.Port(), rootAddr)
		child, err := newPID(ctx, childAddr, NewMockActor(), &pidSettings{actorSystem: system})
		require.NoError(t, err)

		tree := system.tree()
		require.NoError(t, tree.addRootNode(root))
		require.NoError(t, tree.addNode(root, child))

		child.setState(runningState, false)

		require.Len(t, tree.descendants(root), 1)
		subtree := buildRestartSubtree(root, tree)
		require.Empty(t, subtree.children)
	})
	t.Run("With restart an actor with PreStart failure", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx),
			WithPassivationStrategy(passivation.NewTimeBasedStrategy(time.Minute)),
		)

		pause.For(time.Second)

		// create a Ping actor
		actor := NewMockRestartFailingActor()
		assert.NotNil(t, actor)

		pid, err := actorSystem.Spawn(ctx, "test", actor,
			WithPassivationStrategy(passivation.NewTimeBasedStrategy(time.Minute)),
		)

		require.NoError(t, err)
		assert.NotNil(t, pid)

		// wait awhile for a proper start
		assert.True(t, pid.IsRunning())

		// restart the actor
		err = pid.Restart(ctx)
		assert.Error(t, err)
		assert.False(t, pid.IsRunning())

		// stop the actor
		err = pid.Shutdown(ctx)
		assert.NoError(t, err)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("noSender cannot be restarted", func(t *testing.T) {
		pid := &PID{
			fieldsLocker: sync.RWMutex{},
		}
		err := pid.Restart(context.TODO())
		assert.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrUndefinedActor)
	})
	t.Run("With restart failed due to PostStop failure", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx),
			WithPassivationStrategy(passivation.NewTimeBasedStrategy(passivateAfter)),
		)

		pause.For(time.Second)

		// create a Ping actor
		actor := &MockPostStopFailingActor{}
		assert.NotNil(t, actor)

		pid, err := actorSystem.Spawn(ctx, "test", actor,
			WithPassivationStrategy(passivation.NewTimeBasedStrategy(passivateAfter)),
		)
		require.NoError(t, err)
		assert.NotNil(t, pid)

		require.NoError(t, err)
		assert.NotNil(t, pid)
		// let us send 10 messages to the actor
		count := 10
		for range count {
			err := Tell(ctx, pid, new(testpb.TestSend))
			assert.NoError(t, err)
		}

		// restart the actor
		err = pid.Restart(ctx)
		assert.Error(t, err)
		assert.False(t, pid.IsRunning())
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With restart an actor and its children failure", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		pid, err := actorSystem.Spawn(ctx, "test", NewMockActor())
		require.NoError(t, err)
		require.NotNil(t, pid)

		pause.For(time.Second)

		cid, err := pid.SpawnChild(ctx, "child", NewMockRestartFailingActor())
		require.NoError(t, err)
		require.NotNil(t, cid)
		pause.For(500 * time.Millisecond)

		require.EqualValues(t, 1, pid.ChildrenCount())

		pause.For(time.Second)

		// restart the actor
		err = pid.Restart(ctx)
		require.Error(t, err)
		require.False(t, pid.IsRunning())

		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With restart an actor with PostStart message", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		pid, err := actorSystem.Spawn(ctx, "test", NewMockPostStartCountingActor())
		require.NoError(t, err)
		require.NotNil(t, pid)

		pause.For(time.Second)

		require.EqualValues(t, 1, postStartCount.Load())
		// restart the actor
		err = pid.Restart(ctx)
		require.NoError(t, err)
		pause.For(time.Second)

		require.True(t, pid.IsRunning())

		require.EqualValues(t, 2, postStartCount.Load())

		assert.EqualValues(t, 1, pid.RestartCount())

		// stop the actor
		err = pid.Shutdown(ctx)
		assert.NoError(t, err)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With a restart keeping the actor and its children in the tree", func(t *testing.T) {
		singleProcessor(t)
		ctx := context.Background()
		system, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, system.Start(ctx))
		t.Cleanup(func() { require.NoError(t, system.Stop(ctx)) })

		pid, err := system.Spawn(ctx, "worker", NewMockActor())
		require.NoError(t, err)
		child, err := pid.SpawnChild(ctx, "child", NewMockActor())
		require.NoError(t, err)
		actors := system.NumActors()

		restarted, err := system.ReSpawn(ctx, "worker")
		require.NoError(t, err)
		require.Same(t, pid, restarted)

		// the death watch has handled the Terminated of the restart teardown
		pause.For(100 * time.Millisecond)

		found, err := system.ActorOf(ctx, "worker")
		require.NoError(t, err)
		require.Same(t, pid, found)
		require.True(t, found.IsRunning())

		found, err = system.ActorOf(ctx, "worker/child")
		require.NoError(t, err)
		require.Same(t, child, found)
		require.True(t, found.IsRunning())
		require.Equal(t, actors, system.NumActors())
	})
	t.Run("With a restart tearing its children down as part of the restart", func(t *testing.T) {
		ctx := context.Background()
		system, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, system.Start(ctx))
		t.Cleanup(func() { require.NoError(t, system.Stop(ctx)) })

		parent, err := system.Spawn(ctx, "worker", NewMockActor())
		require.NoError(t, err)

		marker := &MockRestartMarkerActor{}
		child, err := parent.SpawnChild(ctx, "child", marker)
		require.NoError(t, err)
		marker.self.Store(child)

		require.NoError(t, parent.Restart(ctx))

		// the child was stopped by its parent's teardown, and that stop must be
		// seen as a restart so the child keeps its name while it is down
		require.True(t, marker.markedAtStop.Load())
		require.False(t, parent.isStateSet(restartingState))
		require.False(t, child.isStateSet(restartingState))

		found, err := system.ActorOf(ctx, "worker/child")
		require.NoError(t, err)
		require.Same(t, child, found)
		require.True(t, child.IsRunning())
		require.Len(t, parent.Children(), 1)
	})
	t.Run("With a failed restart stopping the subtree and freeing its names", func(t *testing.T) {
		ctx := context.Background()
		system, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, system.Start(ctx))
		t.Cleanup(func() { require.NoError(t, system.Stop(ctx)) })

		watcher := NewMockLifecycleOrderActor()
		watcherPID, err := system.Spawn(ctx, "watcher", watcher)
		require.NoError(t, err)
		require.Equal(t, "PostStart", nextHandled(t, watcher))

		parent, err := system.Spawn(ctx, "worker", NewMockRestartFailingActor())
		require.NoError(t, err)
		child, err := parent.SpawnChild(ctx, "child", NewMockActor())
		require.NoError(t, err)
		watcherPID.Watch(parent)
		actors := system.NumActors()

		require.Error(t, parent.Restart(ctx))

		require.False(t, parent.IsRunning())
		require.False(t, child.IsRunning())
		require.False(t, parent.isStateSet(restartingState))
		require.False(t, child.isStateSet(restartingState))
		require.Equal(t, "Terminated", nextHandled(t, watcher))

		for _, name := range []string{"worker", "worker/child"} {
			_, err = system.ActorOf(ctx, name)
			require.ErrorIs(t, err, errors.ErrActorNotFound)
		}

		require.Equal(t, actors-2, system.NumActors())

		// the name is free: a spawn creates a new running actor
		spawned, err := system.Spawn(ctx, "worker", NewMockActor())
		require.NoError(t, err)
		require.NotSame(t, parent, spawned)
		require.True(t, spawned.IsRunning())
	})
	t.Run("With a failed child restart stopping the children restarted before it", func(t *testing.T) {
		ctx := context.Background()
		system, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, system.Start(ctx))
		t.Cleanup(func() { require.NoError(t, system.Stop(ctx)) })

		parent, err := system.Spawn(ctx, "worker", NewMockActor())
		require.NoError(t, err)
		healthy, err := parent.SpawnChild(ctx, "healthy", NewMockActor())
		require.NoError(t, err)
		failing, err := parent.SpawnChild(ctx, "failing", NewMockRestartFailingActor())
		require.NoError(t, err)
		actors := system.NumActors()

		require.Error(t, parent.Restart(ctx))

		for _, pid := range []*PID{parent, healthy, failing} {
			require.False(t, pid.IsRunning(), pid.Name())
			require.False(t, pid.isStateSet(restartingState), pid.Name())
		}

		for _, name := range []string{"worker", "worker/healthy", "worker/failing"} {
			_, err = system.ActorOf(ctx, name)
			require.ErrorIs(t, err, errors.ErrActorNotFound)
		}

		require.Equal(t, actors-3, system.NumActors())
	})
	t.Run("With a restart keeping its registry records in cluster mode", func(t *testing.T) {
		ctx := context.Background()
		sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))

		// the strict mock fails the test on any registry call that is not expected
		clusterMock := mockscluster.NewCluster(t)
		system := sys.(*actorSystem)
		system.locker.Lock()
		system.cluster = clusterMock
		system.locker.Unlock()
		system.clusterEnabled.Store(true)

		t.Cleanup(func() {
			system.clusterEnabled.Store(false)
			system.locker.Lock()
			system.cluster = nil
			system.locker.Unlock()
			require.NoError(t, sys.Stop(ctx))
		})

		// one claim per spawn and one update per restarted actor; no removal is
		// expected, so the records stay in the registry throughout the restart
		clusterMock.EXPECT().ActorExists(mock.Anything, "worker").Return(false, nil).Once()
		clusterMock.EXPECT().PutActor(mock.Anything, mock.Anything).Return(nil).Times(4)

		parent, err := system.Spawn(ctx, "worker", NewMockActor())
		require.NoError(t, err)
		child, err := parent.SpawnChild(ctx, "child", NewMockActor())
		require.NoError(t, err)

		require.NoError(t, parent.Restart(ctx))

		// give the death watch time to act on a Terminated it must not receive
		pause.For(200 * time.Millisecond)
		require.True(t, parent.IsRunning())
		require.True(t, child.IsRunning())
	})
	t.Run("With a failed restart removing its registry records in cluster mode", func(t *testing.T) {
		ctx := context.Background()
		sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))

		// the strict mock fails the test on any registry call that is not expected
		clusterMock := mockscluster.NewCluster(t)
		system := sys.(*actorSystem)
		system.locker.Lock()
		system.cluster = clusterMock
		system.locker.Unlock()
		system.clusterEnabled.Store(true)

		t.Cleanup(func() {
			system.clusterEnabled.Store(false)
			system.locker.Lock()
			system.cluster = nil
			system.locker.Unlock()
			require.NoError(t, sys.Stop(ctx))
		})

		clusterMock.EXPECT().ActorExists(mock.Anything, "worker").Return(false, nil).Once()
		clusterMock.EXPECT().PutActor(mock.Anything, mock.Anything).Return(nil).Twice()

		parent, err := system.Spawn(ctx, "worker", NewMockRestartFailingActor())
		require.NoError(t, err)
		child, err := parent.SpawnChild(ctx, "child", NewMockActor())
		require.NoError(t, err)

		removed := make(chan string, 2)
		remove := func(_ context.Context, name, incarnationID string) (*internalpb.Actor, error) {
			removed <- name + "@" + incarnationID
			return nil, nil
		}
		clusterMock.EXPECT().RemoveActor(mock.Anything, "worker", mock.Anything).RunAndReturn(remove).Once()
		clusterMock.EXPECT().RemoveActor(mock.Anything, "worker/child", mock.Anything).RunAndReturn(remove).Once()

		require.Error(t, parent.Restart(ctx))

		// each removal is fenced by the incarnation of the actor that died
		got := []string{}
		for range 2 {
			select {
			case removal := <-removed:
				got = append(got, removal)
			case <-time.After(3 * time.Second):
				require.FailNow(t, "the death watch did not remove the registry records")
			}
		}

		require.ElementsMatch(t, []string{
			"worker@" + parent.incarnationID(),
			"worker/child@" + child.incarnationID(),
		}, got)
	})
}

func TestSupervisorStrategy(t *testing.T) {
	t.Run("With stop as supervisor directive", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		parent, err := actorSystem.Spawn(ctx, "test", NewMockSupervisor())
		require.NoError(t, err)
		require.NotNil(t, parent)

		// create the child actor
		stopStrategy := supervisor.NewSupervisor(supervisor.WithDirective(&errors.PanicError{}, supervisor.StopDirective))

		child, err := parent.SpawnChild(ctx, "SpawnChild", NewMockSupervised(), WithSupervisor(stopStrategy))
		require.NoError(t, err)
		require.NotNil(t, child)
		require.Equal(t, parent.ID(), child.Parent().ID())

		require.Len(t, parent.Children(), 1)
		actors := actorSystem.NumActors()
		require.NoError(t, Tell(ctx, child, new(testpb.TestPanic)))

		pause.For(time.Second)
		require.Zero(t, parent.ChildrenCount())

		// the stopped child left the tree and the live actors count exactly once
		require.Equal(t, actors-1, actorSystem.NumActors())
		exists, err := actorSystem.ActorExists(ctx, "test/SpawnChild")
		require.NoError(t, err)
		require.False(t, exists)

		//stop the actor
		err = parent.Shutdown(ctx)
		assert.NoError(t, err)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	// Ensures that when a child panics and receives a Resume directive, the first
	// time-based passivation decision immediately following reinstate is skipped,
	// so the child remains running instead of being stopped due to a race.
	t.Run("With resume + time-based passivation skips immediate stop after reinstate", func(t *testing.T) {
		ctx := context.Background()

		actorSystem, err := NewActorSystem("reinstate-passivation-skip", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))
		t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

		parent, err := actorSystem.Spawn(ctx, "resume-parent", NewMockSupervisor())
		require.NoError(t, err)
		require.NotNil(t, parent)

		// Use a short time-based passivation to trigger quickly
		passiveAfter := 200 * time.Millisecond
		resumeStrategy := supervisor.NewSupervisor(supervisor.WithDirective(&errors.PanicError{}, supervisor.ResumeDirective))

		child, err := parent.SpawnChild(
			ctx,
			"resume-child",
			NewMockSupervised(),
			WithSupervisor(resumeStrategy),
			WithPassivationStrategy(passivation.NewTimeBasedStrategy(passiveAfter)),
		)
		require.NoError(t, err)
		require.NotNil(t, child)

		require.Len(t, parent.Children(), 1)

		// Force a panic; supervisor directive is Resume
		require.NoError(t, Tell(ctx, child, new(testpb.TestPanic)))

		// Wait until the child is running (reinstate completed)
		require.Eventually(t, func() bool { return child.IsRunning() }, 3*time.Second, 20*time.Millisecond)

		// Now wait until just beyond the passivation timeout and assert the actor remains running.
		require.Eventually(t, func() bool {
			return child.IsRunning() && len(parent.Children()) == 1
		}, 3*time.Second, 20*time.Millisecond)

		// Cleanup
		require.NoError(t, parent.Shutdown(ctx))
	})
	t.Run("With stop as supervisor directive with ONE_FOR_ALL", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		parent, err := actorSystem.Spawn(ctx, "test", NewMockSupervisor())
		require.NoError(t, err)
		require.NotNil(t, parent)

		// create the child actor
		stopStrategy := supervisor.NewSupervisor(
			supervisor.WithStrategy(supervisor.OneForAllStrategy),
			supervisor.WithDirective(&errors.PanicError{}, supervisor.StopDirective),
		)

		child, err := parent.SpawnChild(ctx, "SpawnChild", NewMockSupervised(), WithSupervisor(stopStrategy))
		require.NoError(t, err)
		require.NotNil(t, child)
		require.Equal(t, parent.ID(), child.Parent().ID())

		pause.For(500 * time.Millisecond)

		child2, err := parent.SpawnChild(ctx, "SpawnChild2", NewMockSupervised(), WithSupervisor(stopStrategy))
		require.NoError(t, err)
		require.NotNil(t, child2)
		require.Equal(t, parent.ID(), child2.Parent().ID())

		pause.For(500 * time.Millisecond)

		require.Len(t, parent.Children(), 2)
		actors := actorSystem.NumActors()
		require.NoError(t, Tell(ctx, child, new(testpb.TestPanic)))

		pause.For(time.Second)
		require.Zero(t, parent.ChildrenCount())

		// the faulty child and its sibling each left the tree and the live
		// actors count exactly once
		require.Equal(t, actors-2, actorSystem.NumActors())

		for _, name := range []string{"test/SpawnChild", "test/SpawnChild2"} {
			exists, err := actorSystem.ActorExists(ctx, name)
			require.NoError(t, err)
			require.False(t, exists, name)
		}

		//stop the actor
		err = parent.Shutdown(ctx)
		assert.NoError(t, err)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With the default supervisor directives: generic panic", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		parent, err := actorSystem.Spawn(ctx, "test", NewMockSupervisor())
		require.NoError(t, err)
		require.NotNil(t, parent)

		// create the child actor
		child, err := parent.SpawnChild(ctx, "SpawnChild", NewMockSupervised())
		require.NoError(t, err)
		require.NotNil(t, child)

		pause.For(time.Second)

		require.Len(t, parent.Children(), 1)
		// send a test panic message to the actor
		require.NoError(t, Tell(ctx, child, new(testpb.TestPanic)))

		// wait for the child to properly shutdown
		pause.For(time.Second)

		// assert the actor state
		require.False(t, child.IsRunning())
		require.Len(t, parent.Children(), 0)

		//stop the actor
		err = parent.Shutdown(ctx)
		assert.NoError(t, err)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With the default supervisor directives: panic with error", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		parent, err := actorSystem.Spawn(ctx, "test", NewMockSupervisor())
		require.NoError(t, err)
		require.NotNil(t, parent)

		// create the child actor
		child, err := parent.SpawnChild(ctx, "SpawnChild", NewMockSupervised())
		require.NoError(t, err)
		require.NotNil(t, child)

		pause.For(time.Second)

		require.Len(t, parent.Children(), 1)
		// send a test panic message to the actor
		require.NoError(t, Tell(ctx, child, new(testpb.TestPanicError)))

		// wait for the child to properly shutdown
		pause.For(time.Second)

		// assert the actor state
		require.False(t, child.IsRunning())
		require.Len(t, parent.Children(), 0)

		//stop the actor
		err = parent.Shutdown(ctx)
		assert.NoError(t, err)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With undefined directive suspends actor", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		parent, err := actorSystem.Spawn(ctx, "test", NewMockSupervisor())
		require.NoError(t, err)
		require.NotNil(t, parent)

		// Directive(4) is beyond the known constants (Stop=0, Resume=1, Restart=2, Escalate=3),
		// so handlePanicking falls through to the default case which suspends the actor.
		fakeStrategy := supervisor.NewSupervisor(supervisor.WithDirective(&errors.PanicError{}, 4))
		child, err := parent.SpawnChild(ctx, "SpawnChild", NewMockSupervised(), WithSupervisor(fakeStrategy))
		require.NoError(t, err)
		require.NotNil(t, child)

		pause.For(time.Second)

		require.Len(t, parent.Children(), 1)
		require.NoError(t, Tell(ctx, child, new(testpb.TestPanic)))

		pause.For(time.Second)

		require.False(t, child.IsRunning())
		require.True(t, child.IsSuspended())
		require.Len(t, parent.Children(), 0)

		require.Error(t, Tell(ctx, child, new(testpb.TestSend)))

		err = parent.Shutdown(ctx)
		require.NoError(t, err)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With directive not found suspends actor", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		parent, err := actorSystem.Spawn(ctx, "test", NewMockSupervisor())
		require.NoError(t, err)
		require.NotNil(t, parent)

		// create the child actor
		child, err := parent.SpawnChild(ctx, "SpawnChild", NewMockSupervised())
		require.NoError(t, err)
		require.NotNil(t, child)

		pause.For(time.Second)

		// bare supervisor
		child.supervisor = newBareSupervisor(supervisor.OneForOneStrategy)

		require.Len(t, parent.Children(), 1)
		// send a message to the actor which result in panic
		require.NoError(t, Tell(ctx, child, new(testpb.TestPanic)))

		// wait for the child to properly shutdown
		pause.For(time.Second)

		// assert the actor state
		require.False(t, child.IsRunning())
		require.True(t, child.IsSuspended())
		require.Len(t, parent.Children(), 0)

		//stop the actor
		err = parent.Shutdown(ctx)
		assert.NoError(t, err)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With stop as supervisor directive with child actor shutdown failure", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		parent, err := actorSystem.Spawn(ctx, "test", NewMockSupervisor())

		require.NoError(t, err)
		require.NotNil(t, parent)

		// create the child actor
		stopStrategy := supervisor.NewSupervisor(supervisor.WithDirective(&errors.PanicError{}, DefaultSupervisorDirective))
		child, err := parent.SpawnChild(ctx, "SpawnChild", &MockPostStopFailingActor{}, WithSupervisor(stopStrategy))
		require.NoError(t, err)
		require.NotNil(t, child)

		pause.For(time.Second)

		require.Len(t, parent.Children(), 1)
		actors := actorSystem.NumActors()
		// send a test panic message to the actor
		require.NoError(t, Tell(ctx, child, new(testpb.TestPanic)))

		// wait for the child to properly shutdown
		pause.For(time.Second)

		// assert the actor state
		require.False(t, child.IsRunning())
		require.Len(t, parent.Children(), 0)

		// a child whose PostStop fails is dead all the same: it left the tree
		// and the live actors count, and its name is free
		require.Equal(t, actors-1, actorSystem.NumActors())
		exists, err := actorSystem.ActorExists(ctx, "test/SpawnChild")
		require.NoError(t, err)
		require.False(t, exists)

		respawned, err := parent.SpawnChild(ctx, "SpawnChild", NewMockSupervised(), WithSupervisor(stopStrategy))
		require.NoError(t, err)
		require.NotSame(t, child, respawned)
		require.True(t, respawned.IsRunning())

		//stop the actor
		err = parent.Shutdown(ctx)
		require.NoError(t, err)
		require.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With stop as supervisor directive with ONE_FOR_ALL and a sibling shutdown failure", func(t *testing.T) {
		ctx := context.Background()
		actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))
		t.Cleanup(func() { require.NoError(t, actorSystem.Stop(ctx)) })

		parent, err := actorSystem.Spawn(ctx, "test", NewMockSupervisor())
		require.NoError(t, err)

		stopStrategy := supervisor.NewSupervisor(
			supervisor.WithStrategy(supervisor.OneForAllStrategy),
			supervisor.WithDirective(&errors.PanicError{}, supervisor.StopDirective),
		)

		child, err := parent.SpawnChild(ctx, "faulty", NewMockSupervised(), WithSupervisor(stopStrategy))
		require.NoError(t, err)
		sibling, err := parent.SpawnChild(ctx, "sibling", &MockPostStopFailingActor{}, WithSupervisor(stopStrategy))
		require.NoError(t, err)
		actors := actorSystem.NumActors()

		require.NoError(t, Tell(ctx, child, new(testpb.TestPanic)))
		require.Eventually(t, func() bool { return parent.ChildrenCount() == 0 }, 3*time.Second, 10*time.Millisecond)

		// the sibling is dead although its PostStop failed: it is neither
		// running nor reported as suspended, and both names are free
		require.False(t, sibling.IsRunning())
		require.False(t, sibling.IsSuspended())
		require.Equal(t, actors-2, actorSystem.NumActors())

		for _, name := range []string{"test/faulty", "test/sibling"} {
			_, err = actorSystem.ActorOf(ctx, name)
			require.ErrorIs(t, err, errors.ErrActorNotFound)
		}
	})
	t.Run("With restart as supervisor strategy of a child actor", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		parent, err := actorSystem.Spawn(ctx, "test", NewMockSupervisor())
		require.NoError(t, err)
		require.NotNil(t, parent)

		// create the child actor
		restartStrategy := supervisor.NewSupervisor(supervisor.WithDirective(&errors.PanicError{}, supervisor.RestartDirective))
		child, err := parent.SpawnChild(ctx, "SpawnChild", NewMockSupervised(), WithSupervisor(restartStrategy))
		require.NoError(t, err)
		require.NotNil(t, child)

		pause.For(time.Second)

		require.Len(t, parent.Children(), 1)
		// send a test panic message to the actor
		require.NoError(t, Tell(ctx, child, new(testpb.TestPanic)))

		// wait for the child to properly shutdown
		pause.For(time.Second)

		// assert the actor state
		require.True(t, child.IsRunning())

		// TODO: fix the child relationship supervisor mode
		// require.Len(t, parent.Children(), 1)

		//stop the actor
		err = parent.Shutdown(ctx)
		assert.NoError(t, err)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With restart as supervisor strategy with ONE_FOR_ALL", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		parent, err := actorSystem.Spawn(ctx, "test", NewMockSupervisor())
		require.NoError(t, err)
		require.NotNil(t, parent)

		// create the child actor
		restartStrategy := supervisor.NewSupervisor(
			supervisor.WithStrategy(supervisor.OneForAllStrategy),
			supervisor.WithDirective(&errors.PanicError{}, supervisor.RestartDirective))
		child, err := parent.SpawnChild(ctx, "SpawnChild", NewMockSupervised(), WithSupervisor(restartStrategy))
		require.NoError(t, err)
		require.NotNil(t, child)

		pause.For(time.Second)

		child2, err := parent.SpawnChild(ctx, "SpawnChild2", NewMockSupervised(), WithSupervisor(restartStrategy))
		require.NoError(t, err)
		require.NotNil(t, child2)
		require.Equal(t, parent.ID(), child2.Parent().ID())

		pause.For(500 * time.Millisecond)

		require.Len(t, parent.Children(), 2)
		// send a test panic message to the actor
		require.NoError(t, Tell(ctx, child, new(testpb.TestPanic)))

		// wait for the child to properly shutdown
		pause.For(time.Second)

		// assert the actor state
		require.Len(t, parent.Children(), 2)
		require.True(t, child.IsRunning())
		require.True(t, child2.IsRunning())

		// TODO: fix the child relationship supervisor mode
		// require.Len(t, parent.Children(), 1)

		//stop the actor
		err = parent.Shutdown(ctx)
		assert.NoError(t, err)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With no strategy set will default to a Shutdown", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		parent, err := actorSystem.Spawn(ctx, "test", NewMockSupervisor())

		require.NoError(t, err)
		assert.NotNil(t, parent)

		// create the child actor
		child, err := parent.SpawnChild(ctx, "SpawnChild", NewMockSupervised())
		assert.NoError(t, err)
		assert.NotNil(t, child)

		assert.Len(t, parent.Children(), 1)
		// send a test panic message to the actor
		assert.NoError(t, Tell(ctx, child, new(testpb.TestPanic)))

		// wait for the child to properly shutdown
		pause.For(time.Second)

		// assert the actor state
		assert.False(t, child.IsRunning())
		assert.Len(t, parent.Children(), 0)

		//stop the actor
		err = parent.Shutdown(ctx)
		assert.NoError(t, err)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With resume as supervisor strategy", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		parent, err := actorSystem.Spawn(ctx, "test", NewMockSupervisor())
		require.NoError(t, err)
		assert.NotNil(t, parent)

		// create the child actor
		resumeStrategy := supervisor.NewSupervisor(supervisor.WithDirective(&errors.PanicError{}, supervisor.ResumeDirective))
		child, err := parent.SpawnChild(ctx, "SpawnChild", NewMockSupervised(), WithSupervisor(resumeStrategy))
		assert.NoError(t, err)
		assert.NotNil(t, child)

		assert.Len(t, parent.Children(), 1)
		// send a test panic message to the actor
		assert.NoError(t, Tell(ctx, child, new(testpb.TestPanic)))

		// wait for the child to properly shutdown
		pause.For(time.Second)

		// assert the actor state
		assert.True(t, child.IsRunning())
		require.Len(t, parent.Children(), 1)

		reply, err := Ask(ctx, child, new(testpb.TestReply), time.Minute)
		require.NoError(t, err)
		require.NotNil(t, reply)
		expected := new(testpb.Reply)
		actual, ok := reply.(*testpb.Reply)
		require.True(t, ok)
		assert.True(t, proto.Equal(expected, actual))

		//stop the actor
		err = parent.Shutdown(ctx)
		assert.NoError(t, err)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With restart with limit as supervisor strategy", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		parent, err := actorSystem.Spawn(ctx, "test", NewMockSupervisor())
		require.NoError(t, err)
		require.NotNil(t, parent)

		restartStrategy := supervisor.NewSupervisor(
			supervisor.WithStrategy(supervisor.OneForOneStrategy),
			supervisor.WithDirective(&errors.PanicError{}, supervisor.RestartDirective),
			supervisor.WithRetry(2, time.Minute),
		)

		child, err := parent.SpawnChild(ctx, "SpawnChild", NewMockSupervised(), WithSupervisor(restartStrategy))
		require.NoError(t, err)
		require.NotNil(t, child)

		require.Len(t, parent.Children(), 1)
		// send a test panic message to the actor
		require.NoError(t, Tell(ctx, child, new(testpb.TestPanic)))

		// wait for the child to properly shutdown
		pause.For(time.Second)

		// assert the actor state
		require.True(t, child.IsRunning())

		require.Len(t, parent.Children(), 1)

		//stop the actor
		err = parent.Shutdown(ctx)
		assert.NoError(t, err)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With suspended actor restarted", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		subscriber, err := actorSystem.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, subscriber)

		parent, err := actorSystem.Spawn(ctx, "test", NewMockSupervisor())
		require.NoError(t, err)
		require.NotNil(t, parent)

		// create the child actor
		child, err := parent.SpawnChild(ctx, "SpawnChild", NewMockSupervised())
		require.NoError(t, err)
		require.NotNil(t, child)

		pause.For(time.Second)

		child.supervisor = newBareSupervisor(supervisor.OneForOneStrategy)

		require.Len(t, parent.Children(), 1)
		// send a message to the actor which result in panic
		require.NoError(t, Tell(ctx, child, new(testpb.TestPanic)))

		// wait for the child to properly shutdown
		pause.For(time.Second)

		// assert the actor state
		require.False(t, child.IsRunning())
		require.True(t, child.IsSuspended())
		require.Len(t, parent.Children(), 0)

		var suspendedEvent *ActorSuspended
		for message := range subscriber.Iterator() {
			payload := message.Payload()
			// only listening to suspended actors
			event, ok := payload.(*ActorSuspended)
			if ok {
				suspendedEvent = event
				break
			}
		}

		require.NotNil(t, suspendedEvent)
		require.Equal(t, child.Path().String(), suspendedEvent.ActorPath().String())

		// unsubscribe the consumer
		err = actorSystem.Unsubscribe(subscriber)
		require.NoError(t, err)

		// restart the actor
		require.NoError(t, child.Restart(ctx))
		// wait for  a while
		pause.For(time.Second)
		require.True(t, child.IsRunning())
		require.False(t, child.IsSuspended())
		require.Len(t, parent.Children(), 1)

		//stop the actor
		err = parent.Shutdown(ctx)
		assert.NoError(t, err)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With any error directive", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		parent, err := actorSystem.Spawn(ctx, "test", NewMockSupervisor())
		require.NoError(t, err)
		require.NotNil(t, parent)

		// create the child actor
		stopStrategy := supervisor.NewSupervisor(supervisor.WithAnyErrorDirective(supervisor.StopDirective))

		child, err := parent.SpawnChild(ctx, "SpawnChild", NewMockSupervised(), WithSupervisor(stopStrategy))
		require.NoError(t, err)
		require.NotNil(t, child)
		require.Equal(t, parent.ID(), child.Parent().ID())

		require.Len(t, parent.Children(), 1)
		require.NoError(t, Tell(ctx, child, new(testpb.TestPanic)))

		pause.For(time.Second)
		require.Zero(t, parent.ChildrenCount())

		//stop the actor
		err = parent.Shutdown(ctx)
		assert.NoError(t, err)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With escalation as supervisor strategy", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		parent, err := actorSystem.Spawn(ctx, "test", NewMockStopOnPanicSupervisor())
		require.NoError(t, err)
		require.NotNil(t, parent)

		// create the child actor
		escalationStrategy := supervisor.NewSupervisor(supervisor.WithDirective(&errors.PanicError{}, supervisor.EscalateDirective))
		child, err := parent.SpawnChild(ctx, "SpawnChild", NewMockSupervised(), WithSupervisor(escalationStrategy))
		require.NoError(t, err)
		require.NotNil(t, child)

		require.Len(t, parent.Children(), 1)
		// send a test panic message to the actor
		require.NoError(t, Tell(ctx, child, new(testpb.TestPanic)))

		// wait for the child to properly shutdown
		pause.For(time.Second)

		// assert the actor state
		require.False(t, child.IsRunning())
		require.Len(t, parent.Children(), 0)

		//stop the actor
		err = parent.Shutdown(ctx)
		require.NoError(t, err)
		require.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With reinstate", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		parent, err := actorSystem.Spawn(ctx, "supervisor", NewMockReinstatingSupervisor())
		require.NoError(t, err)
		require.NotNil(t, parent)

		// create the child actor
		escalationStrategy := supervisor.NewSupervisor(supervisor.WithDirective(&errors.PanicError{}, supervisor.EscalateDirective))
		child, err := parent.SpawnChild(ctx, "reinstate", NewMockSupervised(), WithSupervisor(escalationStrategy))
		require.NoError(t, err)
		require.NotNil(t, child)

		require.Len(t, parent.Children(), 1)
		// send a test panic message to the actor
		require.NoError(t, Tell(ctx, child, new(testpb.TestPanic)))

		// wait for the child to properly shutdown
		pause.For(time.Second)

		// assert the actor state
		require.True(t, child.IsRunning())
		require.Len(t, parent.Children(), 1)

		//stop the actor
		err = parent.Shutdown(ctx)
		require.NoError(t, err)
		require.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With restart as supervisor strategy and any error", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		parent, err := actorSystem.Spawn(ctx, "test", NewMockSupervisor())
		require.NoError(t, err)
		require.NotNil(t, parent)

		// create the child actor
		restartStrategy := supervisor.NewSupervisor(supervisor.WithAnyErrorDirective(supervisor.RestartDirective))
		child, err := parent.SpawnChild(ctx, "SpawnChild", NewMockSupervised(), WithSupervisor(restartStrategy))
		require.NoError(t, err)
		require.NotNil(t, child)

		pause.For(time.Second)

		require.Len(t, parent.Children(), 1)
		// send a test panic message to the actor
		require.NoError(t, Tell(ctx, child, new(testpb.TestPanic)))

		// wait for the child to properly shutdown
		pause.For(time.Second)

		// assert the actor state
		require.True(t, child.IsRunning())

		// TODO: fix the child relationship supervisor mode
		// require.Len(t, parent.Children(), 1)

		//stop the actor
		err = parent.Shutdown(ctx)
		assert.NoError(t, err)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With a supervisor strategy and any error without parent/child relationship", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the child actor
		restartStrategy := supervisor.NewSupervisor(supervisor.WithAnyErrorDirective(supervisor.RestartDirective))
		pid, err := actorSystem.Spawn(ctx, "SpawnChild", NewMockSupervised(), WithSupervisor(restartStrategy))
		require.NoError(t, err)
		require.NotNil(t, pid)

		pause.For(time.Second)

		// send a test panic message to the actor
		require.NoError(t, Tell(ctx, pid, new(testpb.TestPanic)))

		// wait for the child to properly shutdown
		pause.For(time.Second)

		// assert the actor state
		require.True(t, pid.IsRunning())

		// TODO: fix the child relationship supervisor mode
		// require.Len(t, parent.Children(), 1)

		//stop the actor
		err = pid.Shutdown(ctx)
		assert.NoError(t, err)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("When No Parent found actor is suspended", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		parent := actorSystem.NoSender()

		// create the child actor
		escalationStrategy := supervisor.NewSupervisor(supervisor.WithDirective(&errors.PanicError{}, supervisor.EscalateDirective))
		child, err := parent.SpawnChild(ctx, "noSenderChild", NewMockSupervised(), WithSupervisor(escalationStrategy))
		require.NoError(t, err)
		require.NotNil(t, child)

		// send a test panic message to the actor
		require.NoError(t, Tell(ctx, child, new(testpb.TestPanic)))

		// wait for the child to properly shutdown
		pause.For(time.Second)

		// assert the actor state
		require.False(t, child.IsRunning())
		require.True(t, child.IsSuspended())

		//stop the actor
		require.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("When Parent shuts down child supervision loop does not deadlock", func(t *testing.T) {
		ctx := context.Background()

		actorSystem, err := NewActorSystem("panic-deadlock", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))
		t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

		consumer, err := actorSystem.Subscribe()
		require.NoError(t, err)
		t.Cleanup(func() { _ = actorSystem.Unsubscribe(consumer) })

		parent, err := actorSystem.Spawn(ctx, "panic-parent", NewMockActor())
		require.NoError(t, err)
		require.NotNil(t, parent)

		// the default supervisor strategy is to stop the child on panic
		child, err := parent.SpawnChild(ctx, "panic-child", NewMockSupervised())
		require.NoError(t, err)
		require.NotNil(t, child)

		pause.For(200 * time.Millisecond)

		require.NoError(t, Tell(ctx, child, new(testpb.TestPanic)))

		require.Eventually(t, func() bool {
			for message := range consumer.Iterator() {
				if event, ok := message.Payload().(*ActorSuspended); ok {
					if event.ActorPath().Equals(child.Path()) {
						return true
					}
				}
			}
			return false
		}, 5*time.Second, 20*time.Millisecond, "timed out waiting for child suspension event")

		down := make(chan error, 1)
		go func() { down <- parent.Shutdown(ctx) }()

		select {
		case err := <-down:
			require.NoError(t, err)
		case <-time.After(2 * time.Second):
			t.Fatal("parent shutdown blocked after child panic")
		}
	})
}

func TestMessaging(t *testing.T) {
	t.Run("With happy", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		pid1, err := actorSystem.Spawn(ctx, "Exchange1", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid1)

		pid2, err := actorSystem.Spawn(ctx, "Exchange2", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid2)

		pause.For(time.Second)

		err = pid1.Tell(ctx, pid2, new(testpb.TestSend))
		require.NoError(t, err)

		// send an ask
		reply, err := pid1.Ask(ctx, pid2, new(testpb.TestReply), time.Second)
		require.NoError(t, err)
		require.NotNil(t, reply)
		expected := new(testpb.Reply)
		actual, ok := reply.(*testpb.Reply)
		require.True(t, ok)
		assert.True(t, proto.Equal(expected, actual))

		// wait a while because exchange is ongoing
		pause.For(time.Second)

		err = Tell(ctx, pid1, new(testpb.TestBye))
		require.NoError(t, err)

		pause.For(time.Second)

		assert.False(t, pid1.IsRunning())
		assert.True(t, pid2.IsRunning())

		err = Tell(ctx, pid2, new(testpb.TestBye))
		assert.NoError(t, err)
		pause.For(time.Second)
		assert.False(t, pid2.IsRunning())
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With Ask invalid timeout", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the actor path
		actor1 := &MockExchanger{}
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)

		require.NoError(t, err)
		require.NotNil(t, pid1)

		actor2 := &MockExchanger{}
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", actor2)
		require.NoError(t, err)
		require.NotNil(t, pid2)

		// send an ask
		_, err = pid1.Ask(ctx, pid2, new(testpb.TestReply), 0)
		require.Error(t, err)
		require.ErrorIs(t, err, errors.ErrInvalidTimeout)

		require.NoError(t, pid1.Shutdown(ctx))
		require.NoError(t, pid2.Shutdown(ctx))
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With Ask when not ready", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the actor path
		actor1 := &MockExchanger{}
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		actor2 := &MockExchanger{}
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", actor2)
		require.NoError(t, err)
		require.NotNil(t, pid2)

		pause.For(time.Second)

		assert.NoError(t, pid2.Shutdown(ctx))

		// send an ask
		reply, err := pid1.Ask(ctx, pid2, new(testpb.TestReply), 20*time.Second)
		require.Error(t, err)
		require.ErrorIs(t, err, errors.ErrDead)
		require.Nil(t, reply)

		// wait a while because exchange is ongoing
		pause.For(time.Second)

		err = Tell(ctx, pid1, new(testpb.TestBye))
		require.NoError(t, err)
		pause.For(time.Second)

		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With Tell when not ready", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the actor path
		actor1 := &MockExchanger{}
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		actor2 := &MockExchanger{}
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", actor2)
		require.NoError(t, err)
		require.NotNil(t, pid2)

		pause.For(time.Second)

		assert.NoError(t, pid2.Shutdown(ctx))

		// send an ask
		err = pid1.Tell(ctx, pid2, new(testpb.TestReply))
		require.Error(t, err)
		require.ErrorIs(t, err, errors.ErrDead)

		// wait a while because exchange is ongoing
		pause.For(time.Second)

		err = Tell(ctx, pid1, new(testpb.TestBye))
		require.NoError(t, err)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With Ask timeout", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the actor path
		actor1 := &MockExchanger{}
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)

		require.NoError(t, err)
		require.NotNil(t, pid1)

		actor2 := NewMockActor()
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", actor2)
		require.NoError(t, err)
		require.NotNil(t, pid2)

		err = pid1.Tell(ctx, pid2, new(testpb.TestSend))
		require.NoError(t, err)

		// send an ask
		reply, err := pid1.Ask(ctx, pid2, new(testpb.TestTimeout), replyTimeout)
		require.Error(t, err)
		require.ErrorIs(t, err, errors.ErrRequestTimeout)
		require.Nil(t, reply)

		// wait a while because exchange is ongoing
		pause.For(time.Second)

		err = Tell(ctx, pid1, new(testpb.TestBye))
		require.NoError(t, err)

		pause.For(time.Second)
		assert.False(t, pid1.IsRunning())
		assert.True(t, pid2.IsRunning())

		pause.For(time.Second)
		assert.NoError(t, pid2.Shutdown(ctx))
		assert.False(t, pid2.IsRunning())
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With Ask context timed out or canceled", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the actor path
		actor1 := &MockExchanger{}
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)

		require.NoError(t, err)
		require.NotNil(t, pid1)

		actor2 := NewMockActor()
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", actor2)
		require.NoError(t, err)
		require.NotNil(t, pid2)

		err = pid1.Tell(ctx, pid2, new(testpb.TestSend))
		require.NoError(t, err)

		// send an ask
		// create a context with timeout
		cancelCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancel()
		reply, err := pid1.Ask(cancelCtx, pid2, new(testpb.TestTimeout), replyTimeout)
		require.Error(t, err)
		require.ErrorIs(t, err, errors.ErrRequestTimeout)
		require.Nil(t, reply)

		// wait a while because exchange is ongoing
		pause.For(time.Second)

		err = Tell(ctx, pid1, new(testpb.TestBye))
		require.NoError(t, err)

		pause.For(time.Second)
		assert.False(t, pid1.IsRunning())
		assert.True(t, pid2.IsRunning())

		pause.For(time.Second)
		assert.NoError(t, pid2.Shutdown(ctx))
		assert.False(t, pid2.IsRunning())
		assert.NoError(t, actorSystem.Stop(ctx))
	})
}

func TestRemoting(t *testing.T) {
	t.Run("When remoting is enabled", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "127.0.0.1"

		// create the actor system
		sys, err := NewActorSystem("test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// create an exchanger one
		actorName1 := "Exchange1"
		actorRef1, err := sys.Spawn(ctx, actorName1, &MockExchanger{})
		require.NoError(t, err)
		assert.NotNil(t, actorRef1)

		// create an exchanger two
		actorName2 := "Exchange2"
		actorRef2, err := sys.Spawn(ctx, actorName2, &MockExchanger{})
		require.NoError(t, err)
		assert.NotNil(t, actorRef2)

		// get the address of the exchanger actor one
		remotePID1, err := actorRef2.RemoteLookup(ctx, host, remotingPort, actorName1)
		require.NoError(t, err)
		require.NotNil(t, remotePID1)

		// send the message to exchanger actor one using remote messaging
		reply, err := actorRef2.Ask(ctx, remotePID1, new(testpb.TestReply), replyTimeout)
		// perform some assertions
		require.NoError(t, err)
		require.NotNil(t, reply)

		actual, ok := reply.(*testpb.Reply)
		require.True(t, ok)
		expected := new(testpb.Reply)
		assert.True(t, proto.Equal(expected, actual))

		// send a message to stop the first exchange actor
		err = actorRef2.Tell(ctx, remotePID1, new(testpb.TestRemoteSend))
		require.NoError(t, err)

		// stop the actor after some time
		pause.For(time.Second)

		t.Cleanup(func() {
			err = sys.Stop(ctx)
			assert.NoError(t, err)
		})
	})
	t.Run("When remoting is disabled", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "127.0.0.1"

		// create the actor system
		sys, err := NewActorSystem("test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// create an exchanger one
		actorName1 := "Exchange1"
		actorRef1, err := sys.Spawn(ctx, actorName1, &MockExchanger{})
		require.NoError(t, err)
		assert.NotNil(t, actorRef1)

		// create an exchanger two
		actorName2 := "Exchange2"
		actorRef2, err := sys.Spawn(ctx, actorName2, &MockExchanger{})
		require.NoError(t, err)
		assert.NotNil(t, actorRef2)

		// get the address of the exchanger actor one
		remotePID1, err := actorRef2.RemoteLookup(ctx, host, remotingPort, actorName1)
		require.NoError(t, err)
		require.NotNil(t, remotePID1)

		actorRef2.remoting = nil
		// send the message to exchanger actor one using remote messaging
		reply, err := actorRef2.Ask(ctx, remotePID1, new(testpb.TestReply), replyTimeout)
		// perform some assertions
		require.Error(t, err)
		require.Nil(t, reply)
		assert.ErrorIs(t, err, errors.ErrRemotingDisabled)

		// send a message to stop the first exchange actor
		err = actorRef2.Tell(ctx, remotePID1, new(testpb.TestRemoteSend))
		require.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrRemotingDisabled)

		// stop the actor after some time
		pause.For(time.Second)

		t.Cleanup(func() {
			err = sys.Stop(ctx)
			assert.NoError(t, err)
		})
	})
}

func TestPIDRemotingEnabledGuard(t *testing.T) {
	type actorSystemWrapper struct {
		*actorSystem
	}

	t.Run("Actor system nil", func(t *testing.T) {
		remotingMock := mocksremote.NewClient(t)
		pid := &PID{
			remoting: remotingMock,
			address:  address.New("pid", "sys", "127.0.0.1", 9000),
		}

		err := pid.remoteTell(context.Background(), address.New("target", "sys", "127.0.0.1", 9001), new(testpb.TestSend))
		require.ErrorIs(t, err, errors.ErrRemotingDisabled)
		remotingMock.AssertNotCalled(t, "RemoteTell", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("Non actorSystem implementation", func(t *testing.T) {
		sys, err := NewActorSystem("wrapper-sys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)

		remotingMock := mocksremote.NewClient(t)
		remotingMock.EXPECT().RemoteTell(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()

		pid := &PID{
			actorSystem: &actorSystemWrapper{actorSystem: sys.(*actorSystem)},
			remoting:    remotingMock,
			address:     address.New("pid", "sys", "127.0.0.1", 9000),
		}

		err = pid.remoteTell(context.Background(), address.New("target", "sys", "127.0.0.1", 9001), new(testpb.TestSend))
		require.NoError(t, err)
	})
}

func TestActorHandle(t *testing.T) {
	ctx := context.TODO()
	host := "127.0.0.1"
	ports := dynaport.Get(1)

	actorSystem, err := NewActorSystem("testSys",
		WithRemote(remote.NewConfig(host, ports[0])),
		WithLogger(log.DiscardLogger))

	require.NoError(t, err)
	require.NotNil(t, actorSystem)

	require.NoError(t, actorSystem.Start(ctx))

	pause.For(time.Second)

	// create the actor ref
	pid, err := actorSystem.Spawn(ctx, "Exchanger", &MockExchanger{})

	require.NoError(t, err)
	assert.NotNil(t, pid)
	actorHandle := pid.Actor()
	assert.IsType(t, &MockExchanger{}, actorHandle)
	var p any = actorHandle
	_, ok := p.(Actor)
	assert.True(t, ok)
	// stop the actor
	err = pid.Shutdown(ctx)
	assert.NoError(t, err)
	pause.For(time.Second)
	assert.NoError(t, actorSystem.Stop(ctx))
}

func TestPIDActorSystem(t *testing.T) {
	ctx := context.TODO()
	host := "127.0.0.1"
	ports := dynaport.Get(1)

	actorSystem, err := NewActorSystem("testSys",
		WithRemote(remote.NewConfig(host, ports[0])),
		WithLogger(log.DiscardLogger))

	require.NoError(t, err)
	require.NotNil(t, actorSystem)

	require.NoError(t, actorSystem.Start(ctx))

	pause.For(time.Second)

	// create the actor ref
	pid, err := actorSystem.Spawn(ctx, "Exchanger", &MockExchanger{})

	require.NoError(t, err)
	assert.NotNil(t, pid)
	sys := pid.ActorSystem()
	require.NotNil(t, sys)
	// stop the actor
	err = pid.Shutdown(ctx)
	require.NoError(t, err)
	pause.For(time.Second)
	assert.NoError(t, actorSystem.Stop(ctx))
}

func TestSpawnChild(t *testing.T) {
	t.Run("With restarting child actor", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the parent actor
		parent, err := actorSystem.Spawn(ctx, "Parent", NewMockSupervisor())
		require.NoError(t, err)
		assert.NotNil(t, parent)

		pause.For(time.Second)

		// create the child actor
		child, err := parent.SpawnChild(ctx, "SpawnChild", NewMockSupervised())
		assert.NoError(t, err)
		assert.NotNil(t, child)

		pause.For(time.Second)

		require.Len(t, parent.Children(), 1)
		metric := parent.Metric(ctx)
		require.EqualValues(t, 1, metric.ChidrenCount())

		// stop the child actor
		require.NoError(t, child.Shutdown(ctx))

		pause.For(time.Second)
		require.False(t, child.IsRunning())
		require.Empty(t, parent.Children())

		// create the child actor
		child, err = parent.SpawnChild(ctx, "SpawnChild", NewMockSupervised())
		assert.NoError(t, err)
		assert.NotNil(t, child)

		pause.For(time.Second)

		assert.Len(t, parent.Children(), 1)
		//stop the actor
		err = parent.Shutdown(ctx)
		assert.NoError(t, err)
		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With empty children when actor is not running or does not exist", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the parent actor
		parent, err := actorSystem.Spawn(ctx, "Parent", NewMockSupervisor())
		require.NoError(t, err)
		assert.NotNil(t, parent)

		pause.For(time.Second)

		// create the child actor
		child, err := parent.SpawnChild(ctx, "SpawnChild", NewMockSupervised())
		assert.NoError(t, err)
		assert.NotNil(t, child)

		pause.For(time.Second)

		require.Len(t, parent.Children(), 1)

		// stop the child actor
		require.NoError(t, child.Shutdown(ctx))

		pause.For(time.Second)
		require.False(t, child.IsRunning())
		require.Empty(t, parent.Children())

		// stop the parent actor
		require.NoError(t, parent.Shutdown(ctx))
		pause.For(time.Second)

		require.Empty(t, parent.Children())
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With starting child actor with a different mailbox", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the parent actor
		parent, err := actorSystem.Spawn(ctx, "Parent", NewMockSupervisor())

		require.NoError(t, err)
		assert.NotNil(t, parent)

		// create the child actor
		child, err := parent.SpawnChild(ctx, "child", NewMockSupervised(), WithMailbox(NewBoundedMailbox(20)))
		assert.NoError(t, err)
		assert.NotNil(t, child)
		pause.For(time.Second)
		assert.Len(t, parent.Children(), 1)

		assert.NoError(t, Tell(ctx, child, new(testpb.TestSend)))

		//stop the actor
		err = parent.Shutdown(ctx)
		assert.NoError(t, err)
		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With recreating the same child actor will no-op", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the parent actor
		parent, err := actorSystem.Spawn(ctx, "Parent", NewMockSupervisor())

		require.NoError(t, err)
		assert.NotNil(t, parent)

		// create the child actor
		child, err := parent.SpawnChild(ctx, "SpawnChild", NewMockSupervised())
		assert.NoError(t, err)
		assert.NotNil(t, child)

		assert.Len(t, parent.Children(), 1)

		pause.For(100 * time.Millisecond)
		// create the child actor
		child, err = parent.SpawnChild(ctx, "SpawnChild", NewMockSupervised())
		assert.NoError(t, err)
		assert.NotNil(t, child)

		pause.For(time.Second)

		assert.Len(t, parent.Children(), 1)
		//stop the actor
		err = parent.Shutdown(ctx)
		assert.NoError(t, err)
		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With parent not ready", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the parent actor
		parent, err := actorSystem.Spawn(ctx, "Parent", NewMockSupervisor())
		require.NoError(t, err)
		assert.NotNil(t, parent)

		pause.For(100 * time.Millisecond)
		//stop the actor
		err = parent.Shutdown(ctx)
		assert.NoError(t, err)

		// create the child actor
		child, err := parent.SpawnChild(ctx, "SpawnChild", NewMockSupervised())
		assert.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrDead)
		assert.Nil(t, child)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With failed init", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the parent actor
		parent, err := actorSystem.Spawn(ctx, "Parent", NewMockSupervisor())

		require.NoError(t, err)
		assert.NotNil(t, parent)

		// create the child actor
		child, err := parent.SpawnChild(ctx, "SpawnChild", &MockPreStartFailingActor{})
		assert.Error(t, err)
		assert.Nil(t, child)

		assert.Len(t, parent.Children(), 0)
		//stop the actor
		err = parent.Shutdown(ctx)
		assert.NoError(t, err)
		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With child created event published", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// add a subscriber
		subsriber, err := actorSystem.Subscribe()
		require.NoError(t, err)

		// create the parent actor
		parent, err := actorSystem.Spawn(ctx, "Parent", NewMockSupervisor())

		require.NoError(t, err)
		assert.NotNil(t, parent)

		// create the child actor
		child, err := parent.SpawnChild(ctx, "SpawnChild", NewMockSupervised())
		assert.NoError(t, err)
		assert.NotNil(t, child)

		assert.Len(t, parent.Children(), 1)

		pause.For(time.Second)

		var events []*ActorChildCreated
		for message := range subsriber.Iterator() {
			// get the event payload
			payload := message.Payload()
			switch msg := payload.(type) {
			case *ActorChildCreated:
				events = append(events, msg)
			}
		}

		require.NotEmpty(t, events)
		require.Len(t, events, 1)

		event := events[0]
		assert.Equal(t, parent.ID(), event.Parent().String())

		//stop the actor
		err = parent.Shutdown(ctx)
		assert.NoError(t, err)
		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With starting child actor with a custom passivation setting", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the parent actor
		parent, err := actorSystem.Spawn(ctx, "Parent", NewMockSupervisor())

		require.NoError(t, err)
		assert.NotNil(t, parent)

		// create the child actor
		child, err := parent.SpawnChild(ctx, "child",
			NewMockSupervised(),
			WithMailbox(NewBoundedMailbox(20)),
			WithPassivationStrategy(passivation.NewTimeBasedStrategy(time.Second)))

		require.NoError(t, err)
		require.NotNil(t, child)

		require.Eventually(t, func() bool {
			return len(parent.Children()) == 1
		}, time.Second, 10*time.Millisecond)

		// wait until the child passivates after inactivity
		require.Eventually(t, func() bool {
			return !child.IsRunning()
		}, 3*time.Second, 20*time.Millisecond)

		err = Tell(ctx, child, new(testpb.TestSend))
		assert.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrDead)

		//stop the actor
		err = parent.Shutdown(ctx)
		assert.NoError(t, err)
		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With starting child actor with long lived", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the parent actor
		parent, err := actorSystem.Spawn(ctx, "Parent", NewMockSupervisor())

		require.NoError(t, err)
		assert.NotNil(t, parent)

		// create the child actor
		child, err := parent.SpawnChild(ctx, "child",
			NewMockSupervised(),
			WithMailbox(NewBoundedMailbox(20)))

		pause.For(time.Second)

		assert.NoError(t, err)
		assert.NotNil(t, child)
		pause.For(time.Second)
		assert.Len(t, parent.Children(), 1)

		// let us sleep for some time to make the actor idle
		wg := sync.WaitGroup{}
		wg.Go(func() {
			pause.For(time.Second)
		})
		// block until timer is up
		wg.Wait()

		err = Tell(ctx, child, new(testpb.TestSend))
		assert.NoError(t, err)
		assert.True(t, child.IsRunning())

		//stop the actor
		err = parent.Shutdown(ctx)
		assert.NoError(t, err)
		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With dependencies injected into the actor system", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		testSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, testSystem)

		require.NoError(t, testSystem.Start(ctx))

		pause.For(time.Second)

		// create the parent actor
		parent, err := testSystem.Spawn(ctx, "Parent", NewMockSupervisor())
		require.NoError(t, err)
		assert.NotNil(t, parent)

		// the dependency type is not known to the actor system yet
		dependency := NewMockDependency("child-dep", "user", "email")
		sys := testSystem.(*actorSystem)
		require.False(t, sys.registry.Exists(dependency))

		// create the child actor with a dependency
		child, err := parent.SpawnChild(ctx, "SpawnChild", NewMockSupervised(), WithDependencies(dependency))
		require.NoError(t, err)
		require.NotNil(t, child)

		pause.For(time.Second)

		// spawning the child injected the dependency type into the actor system registry
		require.True(t, sys.registry.Exists(dependency))

		// and the child carries the dependency
		deps := child.Dependencies()
		require.Len(t, deps, 1)
		require.Equal(t, dependency.ID(), deps[0].ID())

		//stop the actor
		require.NoError(t, parent.Shutdown(ctx))
		pause.For(time.Second)
		assert.NoError(t, testSystem.Stop(ctx))
	})
	t.Run("With existing running child found after waiting on an in-flight spawn", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		testSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, testSystem)

		require.NoError(t, testSystem.Start(ctx))

		pause.For(time.Second)

		// create the parent actor
		parent, err := testSystem.Spawn(ctx, "Parent", NewMockSupervisor())
		require.NoError(t, err)
		assert.NotNil(t, parent)

		sys := testSystem.(*actorSystem)
		childAddress := parent.childAddress("child")

		// hold the spawn activation for the child's identity with a flight that
		// only completes with the winner's context error
		winnerCtx, winnerCancel := context.WithCancel(context.Background())
		entered := make(chan struct{})
		winnerDone := make(chan struct{})
		go func() {
			defer close(winnerDone)
			_, _ = sys.runSpawnActivation(winnerCtx, childAddress.String(), func() (*PID, error) {
				close(entered)
				<-winnerCtx.Done()
				return nil, winnerCtx.Err()
			})
		}()
		<-entered

		// SpawnChild passes the pre-activation existence check (no child yet)
		// and coalesces onto the held activation as a waiter
		var child *PID
		var spawnErr error
		spawned := make(chan struct{})
		go func() {
			defer close(spawned)
			child, spawnErr = parent.SpawnChild(context.Background(), "child", NewMockSupervised())
		}()
		pause.For(500 * time.Millisecond) // let the waiter join the flight

		// materialize the child out-of-band while the activation is still held
		childSettings, childOptions, err := parent.buildChildSettings(newSpawnConfig())
		require.NoError(t, err)
		existing, err := newPID(ctx, childAddress, NewMockSupervised(), &childSettings, childOptions...)
		require.NoError(t, err)
		_, err = sys.completeSpawn(ctx, parent, existing)
		require.NoError(t, err)

		// abort the winner: the waiter inherits the shared cancellation, retries
		// once, and the retry finds the already-running child instead of
		// creating a duplicate
		winnerCancel()
		<-spawned
		<-winnerDone

		require.NoError(t, spawnErr)
		require.Same(t, existing, child)

		//stop the actor
		require.NoError(t, parent.Shutdown(ctx))
		pause.For(time.Second)
		assert.NoError(t, testSystem.Stop(ctx))
	})
	t.Run("With nested children under parents sharing a name", func(t *testing.T) {
		// two actors nested under same-named parents are distinct: the address
		// of each carries every ancestor, so the tree keeps both
		ctx := context.TODO()
		actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		first, err := actorSystem.Spawn(ctx, "first", NewMockSupervisor())
		require.NoError(t, err)
		second, err := actorSystem.Spawn(ctx, "second", NewMockSupervisor())
		require.NoError(t, err)

		firstMiddle, err := first.SpawnChild(ctx, "middle", NewMockSupervisor())
		require.NoError(t, err)
		secondMiddle, err := second.SpawnChild(ctx, "middle", NewMockSupervisor())
		require.NoError(t, err)

		firstLeaf, err := firstMiddle.SpawnChild(ctx, "leaf", NewMockSupervised())
		require.NoError(t, err)
		secondLeaf, err := secondMiddle.SpawnChild(ctx, "leaf", NewMockSupervised())
		require.NoError(t, err)

		require.NotSame(t, firstLeaf, secondLeaf)
		require.True(t, strings.HasSuffix(firstLeaf.ID(), "/first/middle/leaf"), firstLeaf.ID())
		require.True(t, strings.HasSuffix(secondLeaf.ID(), "/second/middle/leaf"), secondLeaf.ID())
		require.False(t, firstLeaf.Path().Equals(secondLeaf.Path()))
		require.Equal(t, "first", firstLeaf.Path().Parent().Parent().Name())
		require.Equal(t, "second", secondLeaf.Path().Parent().Parent().Name())
		require.True(t, firstLeaf.IsRunning())
		require.True(t, secondLeaf.IsRunning())
		require.Len(t, firstMiddle.Children(), 1)
		require.Len(t, secondMiddle.Children(), 1)

		require.NoError(t, actorSystem.Stop(ctx))
	})

	t.Run("With same-named children under different parents resolved by name", func(t *testing.T) {
		ctx := context.TODO()
		sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))

		pause.For(time.Second)

		p1, err := sys.Spawn(ctx, "p1", NewMockSupervisor())
		require.NoError(t, err)
		p2, err := sys.Spawn(ctx, "p2", NewMockSupervisor())
		require.NoError(t, err)

		firstKid, err := p1.SpawnChild(ctx, "kid", NewMockSupervised())
		require.NoError(t, err)
		secondKid, err := p2.SpawnChild(ctx, "kid", NewMockSupervised())
		require.NoError(t, err)

		// the qualified name resolves each child exactly
		actual, err := sys.ActorOf(ctx, "p1/kid")
		require.NoError(t, err)
		require.Same(t, firstKid, actual)

		actual, err = sys.ActorOf(ctx, "p2/kid")
		require.NoError(t, err)
		require.Same(t, secondKid, actual)

		// the bare name resolves the most recently spawned child
		actual, err = sys.ActorOf(ctx, "kid")
		require.NoError(t, err)
		require.Same(t, secondKid, actual)

		// an address on this node resolves to exactly the child it names
		system := sys.(*actorSystem)
		actual, err = system.pidOf(ctx, firstKid.getAddress())
		require.NoError(t, err)
		require.Same(t, firstKid, actual)

		require.NoError(t, secondKid.Shutdown(ctx))

		// the death watch removes the stopped child from the tree asynchronously
		pause.For(time.Second)

		// once the second child stops, the bare name resolves the first
		actual, err = sys.ActorOf(ctx, "kid")
		require.NoError(t, err)
		require.Same(t, firstKid, actual)

		exists, err := sys.ActorExists(ctx, "p1/kid")
		require.NoError(t, err)
		require.True(t, exists)

		exists, err = sys.ActorExists(ctx, "p2/kid")
		require.NoError(t, err)
		require.False(t, exists)

		require.NoError(t, sys.Stop(ctx))
	})
	t.Run("With Stop then SpawnChild returning a child the parent lists", func(t *testing.T) {
		singleProcessor(t)
		ctx := context.Background()
		system, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, system.Start(ctx))
		t.Cleanup(func() { require.NoError(t, system.Stop(ctx)) })

		parent, err := system.Spawn(ctx, "parent", NewMockActor())
		require.NoError(t, err)

		stopped, err := parent.SpawnChild(ctx, "child", NewMockActor())
		require.NoError(t, err)
		require.NoError(t, parent.Stop(ctx, stopped))

		child, err := parent.SpawnChild(ctx, "child", NewMockActor())
		require.NoError(t, err)
		require.NotSame(t, stopped, child)
		require.True(t, child.IsRunning())

		pause.For(100 * time.Millisecond)
		children := parent.Children()
		require.Len(t, children, 1)
		require.Same(t, child, children[0])
	})
	t.Run("With a child name held by a child that is not running", func(t *testing.T) {
		ctx := context.Background()
		system, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, system.Start(ctx))
		t.Cleanup(func() { require.NoError(t, system.Stop(ctx)) })

		parent, err := system.Spawn(ctx, "parent", NewMockActor())
		require.NoError(t, err)

		states := map[string]pidState{
			"suspended":   suspendedState,
			"stopping":    stoppingState,
			"passivating": passivatingState,
		}

		for label, state := range states {
			holder, err := parent.SpawnChild(ctx, label, NewMockActor())
			require.NoError(t, err)
			actors := system.NumActors()
			holder.setState(state, true)
			t.Cleanup(func() { holder.setState(state, false) })

			second := NewMockRestartFailingActor()
			cid, err := parent.SpawnChild(ctx, label, second)
			require.ErrorIs(t, err, errors.ErrActorAlreadyExists, label)
			require.Nil(t, cid, label)

			// no second child was started, and the holder is still the child
			require.Zero(t, second.starts.Load(), label)
			require.Equal(t, actors, system.NumActors(), label)
			node, ok := system.tree().node(holder.ID())
			require.True(t, ok, label)
			require.Same(t, holder, node.value(), label)

			// once the holder runs again, a spawn of the name returns it
			holder.setState(state, false)
			cid, err = parent.SpawnChild(ctx, label, second)
			require.NoError(t, err, label)
			require.Same(t, holder, cid, label)
		}
	})
}

func TestSpawnChildInitTimeout(t *testing.T) {
	ctx := context.TODO()
	sys, err := NewActorSystem("testSys",
		WithLogger(log.DiscardLogger),
		WithActorInitTimeout(time.Second))
	require.NoError(t, err)
	require.NoError(t, sys.Start(ctx))

	parent, err := sys.Spawn(ctx, "parent", NewMockActor(), WithInitTimeout(5*time.Second))
	require.NoError(t, err)

	t.Run("child honors its own override", func(t *testing.T) {
		child, err := parent.SpawnChild(ctx, "childOverride", NewMockActor(), WithInitTimeout(7*time.Second))
		require.NoError(t, err)
		require.NotNil(t, child.initTimeout.Load())
		require.Equal(t, 7*time.Second, child.effectiveInitTimeout())
	})

	t.Run("child falls back to the system default, not the parent override", func(t *testing.T) {
		child, err := parent.SpawnChild(ctx, "childDefault", NewMockActor())
		require.NoError(t, err)
		require.Nil(t, child.initTimeout.Load())
		require.Equal(t, time.Second, child.effectiveInitTimeout())
	})

	t.Cleanup(func() {
		require.NoError(t, sys.Stop(ctx))
	})
}

func TestRemoteSpawnChildInitTimeout(t *testing.T) {
	ctx := context.Background()
	ports := dynaport.Get(2)
	host := "127.0.0.1"
	sysName := "testSys"

	sys1, err := NewActorSystem(sysName,
		WithRemote(remote.NewConfig(host, ports[0])),
		WithLogger(log.DiscardLogger))
	require.NoError(t, err)

	sys2, err := NewActorSystem(sysName,
		WithRemote(remote.NewConfig(host, ports[1])),
		WithLogger(log.DiscardLogger),
		WithActorInitTimeout(2*time.Second))
	require.NoError(t, err)

	require.NoError(t, sys1.Start(ctx))
	require.NoError(t, sys2.Start(ctx))
	t.Cleanup(func() { _ = sys1.Stop(ctx) })
	t.Cleanup(func() { _ = sys2.Stop(ctx) })

	pause.For(300 * time.Millisecond)

	_, err = sys2.Spawn(ctx, "remoteParent", NewMockActor())
	require.NoError(t, err)
	remoteParent := newRemotePID(address.New("remoteParent", sysName, host, ports[1]), sys1.(*actorSystem).remoting)

	t.Run("override travels to the hosting node", func(t *testing.T) {
		remoteChild, err := remoteParent.SpawnChild(ctx, "childOverride", NewMockActor(), WithInitTimeout(6*time.Second))
		require.NoError(t, err)
		require.True(t, remoteChild.IsRemote())

		node, ok := sys2.(*actorSystem).actors.node(remoteChild.ID())
		require.True(t, ok)
		child := node.value()
		require.NotNil(t, child)
		require.NotNil(t, child.initTimeout.Load())
		require.Equal(t, 6*time.Second, child.effectiveInitTimeout())
	})

	t.Run("hosting node default is used when the request carries none", func(t *testing.T) {
		remoteChild, err := remoteParent.SpawnChild(ctx, "childDefault", NewMockActor())
		require.NoError(t, err)

		node, ok := sys2.(*actorSystem).actors.node(remoteChild.ID())
		require.True(t, ok)
		child := node.value()
		require.NotNil(t, child)
		require.Nil(t, child.initTimeout.Load())
		require.Equal(t, 2*time.Second, child.effectiveInitTimeout())
	})
}

func TestRestartPreservesInitTimeout(t *testing.T) {
	ctx := context.TODO()
	sys, err := NewActorSystem("testSys",
		WithLogger(log.DiscardLogger),
		WithActorInitTimeout(2*time.Second))
	require.NoError(t, err)
	require.NoError(t, sys.Start(ctx))

	t.Run("keeps an explicit override across restart", func(t *testing.T) {
		pid, err := sys.Spawn(ctx, "override", NewMockActor(), WithInitTimeout(5*time.Second))
		require.NoError(t, err)
		require.NotNil(t, pid.initTimeout.Load())
		require.Equal(t, 5*time.Second, pid.effectiveInitTimeout())

		require.NoError(t, pid.Restart(ctx))
		require.True(t, pid.IsRunning())
		require.NotNil(t, pid.initTimeout.Load())
		require.Equal(t, 5*time.Second, pid.effectiveInitTimeout())
	})

	t.Run("keeps the system default across restart", func(t *testing.T) {
		pid, err := sys.Spawn(ctx, "inherited", NewMockActor())
		require.NoError(t, err)
		require.Nil(t, pid.initTimeout.Load())
		require.Equal(t, 2*time.Second, pid.effectiveInitTimeout())

		require.NoError(t, pid.Restart(ctx))
		require.True(t, pid.IsRunning())
		require.Nil(t, pid.initTimeout.Load())
		require.Equal(t, 2*time.Second, pid.effectiveInitTimeout())
	})

	t.Cleanup(func() {
		require.NoError(t, sys.Stop(ctx))
	})
}

func TestPoisonPill(t *testing.T) {
	ctx := context.TODO()
	host := "127.0.0.1"
	ports := dynaport.Get(1)

	actorSystem, err := NewActorSystem("testSys",
		WithRemote(remote.NewConfig(host, ports[0])),
		WithLogger(log.DiscardLogger))

	require.NoError(t, err)
	require.NotNil(t, actorSystem)

	require.NoError(t, actorSystem.Start(ctx))

	pause.For(time.Second)

	// create the actor ref
	pid, err := actorSystem.Spawn(ctx, "PoisonPill", NewMockActor())

	require.NoError(t, err)
	assert.NotNil(t, pid)

	assert.True(t, pid.IsRunning())
	// send a poison pill to the actor
	err = Tell(ctx, pid, new(PoisonPill))
	assert.NoError(t, err)

	// wait for the graceful shutdown
	pause.For(time.Second)
	assert.False(t, pid.IsRunning())
	pause.For(time.Second)
	assert.NoError(t, actorSystem.Stop(ctx))
}

func TestRemoteLookup(t *testing.T) {
	t.Run("With actor address not found", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "127.0.0.1"

		// create the actor system
		sys, err := NewActorSystem("test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// create an exchanger 1
		actorName1 := "Exchange1"
		actorRef1, err := sys.Spawn(ctx, actorName1, &MockExchanger{})

		require.NoError(t, err)
		assert.NotNil(t, actorRef1)

		// let us lookup actor two — it does not exist, expect ErrActorNotFound
		actorName2 := "Exchange2"
		remotePID, err := actorRef1.RemoteLookup(ctx, host, remotingPort, actorName2)
		require.Error(t, err)
		require.Nil(t, remotePID)
		require.ErrorIs(t, err, errors.ErrActorNotFound)

		t.Cleanup(func() {
			assert.NoError(t, sys.Stop(ctx))
		})
	})
	t.Run("With remoting server is unreachable", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "127.0.0.1"

		// create the actor system
		sys, err := NewActorSystem("test",
			WithLogger(logger))
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// create an exchanger 1
		actorName1 := "Exchange1"
		actorRef1, err := sys.Spawn(ctx, actorName1, &MockExchanger{})

		require.NoError(t, err)
		assert.NotNil(t, actorRef1)

		// let us lookup actor two
		actorName2 := "Exchange2"
		addr, err := actorRef1.RemoteLookup(ctx, host, remotingPort, actorName2)
		require.Error(t, err)
		require.Nil(t, addr)

		t.Cleanup(func() {
			assert.NoError(t, sys.Stop(ctx))
		})
	})
	t.Run("With remoting is not enabled", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "127.0.0.1"

		// create the actor system
		sys, err := NewActorSystem("test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// create an exchanger 1
		actorName1 := "Exchange1"
		actorRef1, err := sys.Spawn(ctx, actorName1, &MockExchanger{})

		require.NoError(t, err)
		assert.NotNil(t, actorRef1)

		actorRef1.remoting = nil

		// let us lookup actor two
		actorName2 := "Exchange2"
		addr, err := actorRef1.RemoteLookup(ctx, host, remotingPort, actorName2)
		require.Error(t, err)
		require.Nil(t, addr)
		assert.ErrorIs(t, err, errors.ErrRemotingDisabled)

		t.Cleanup(func() {
			assert.NoError(t, sys.Stop(ctx))
		})
	})
}

func TestFailedPreStart(t *testing.T) {
	// create the context
	ctx := context.TODO()
	// define the logger to use
	logger := log.DiscardLogger

	// create the actor system
	sys, err := NewActorSystem("test",
		WithLogger(logger),
		WithActorInitMaxRetries(1))
	// assert there are no error
	require.NoError(t, err)

	// start the actor system
	err = sys.Start(ctx)
	assert.NoError(t, err)

	// create an exchanger 1
	actorName1 := "Exchange1"
	pid, err := sys.Spawn(ctx, actorName1, &MockPreStartFailingActor{})
	require.Error(t, err)
	require.ErrorIs(t, err, errors.ErrInitFailure)
	require.Nil(t, pid)

	t.Cleanup(func() {
		assert.NoError(t, sys.Stop(ctx))
	})
}

// TestPassivationSkipsBusyActor checks that passivation only stops an idle
// actor: while a message is in flight the attempt is refused, so PostStop
// never runs alongside Receive, and the actor is passivated once it is idle.
func TestPassivationSkipsBusyActor(t *testing.T) {
	t.Run("time-based passivation leaves a busy actor alone and retries", func(t *testing.T) {
		ctx := context.TODO()
		actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))
		t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

		actor := NewMockStopOverlapActor()
		pid, err := actorSystem.Spawn(ctx, "busy", actor, WithPassivationStrategy(passivation.NewTimeBasedStrategy(100*time.Millisecond)))
		require.NoError(t, err)

		require.NoError(t, Tell(ctx, pid, new(testpb.TestSend)))
		<-actor.entered

		// several deadlines pass while the handler is parked
		select {
		case <-actor.stopped:
			t.Fatal("PostStop ran while Receive was still running")
		case <-time.After(500 * time.Millisecond):
		}

		require.True(t, pid.IsRunning())
		close(actor.release)

		select {
		case <-actor.stopped:
		case <-time.After(5 * time.Second):
			t.Fatal("the actor was not passivated once idle")
		}

		require.False(t, actor.overlapped.Load())
		require.Eventually(t, func() bool { return !pid.IsRunning() }, 5*time.Second, 10*time.Millisecond)
	})

	t.Run("message-count passivation is refused while busy and retried when the turn ends", func(t *testing.T) {
		ctx := context.TODO()
		actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))
		t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

		actor := NewMockStopOverlapActor()
		pid, err := actorSystem.Spawn(ctx, "busy", actor, WithPassivationStrategy(passivation.NewMessageCountBasedStrategy(1)))
		require.NoError(t, err)

		// PostStart has been processed, so the threshold is already reached
		// when the handler parks
		require.NoError(t, Tell(ctx, pid, new(testpb.TestSend)))
		<-actor.entered

		require.False(t, pid.tryPassivation("test"))
		require.True(t, pid.IsRunning())
		require.True(t, actor.inReceive.Load())

		close(actor.release)

		select {
		case <-actor.stopped:
		case <-time.After(5 * time.Second):
			t.Fatal("the actor was not passivated once idle")
		}

		require.False(t, actor.overlapped.Load())
		require.Eventually(t, func() bool { return !pid.IsRunning() }, 5*time.Second, 10*time.Millisecond)
	})

	t.Run("a refused attempt never makes the busy actor refuse messages", func(t *testing.T) {
		const rounds = 2000

		ctx := context.TODO()
		actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))
		t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

		actor := NewMockStopOverlapActor()
		pid, err := actorSystem.Spawn(ctx, "busy", actor, WithPassivationStrategy(passivation.NewMessageCountBasedStrategy(1)))
		require.NoError(t, err)

		require.NoError(t, Tell(ctx, pid, new(testpb.TestSend)))
		<-actor.entered

		// every attempt is refused while the handler is parked, and a sender
		// running alongside them must find the actor alive each time
		attempts := make(chan struct{})
		go func() {
			defer close(attempts)
			for range rounds {
				pid.tryPassivation("test")
			}
		}()

		refused := 0
		for range rounds {
			if err := Tell(ctx, pid, new(testpb.TestSend)); err != nil {
				require.ErrorIs(t, err, errors.ErrDead)
				refused++
			}
		}

		<-attempts
		require.Zero(t, refused, "a live actor refused messages during refused passivation attempts")
		require.True(t, pid.IsRunning())

		close(actor.release)

		select {
		case <-actor.stopped:
		case <-time.After(5 * time.Second):
			t.Fatal("the actor was not passivated once idle")
		}

		require.False(t, actor.overlapped.Load())
	})
}

// TestRestartKeepsMailbox checks that a restart keeps the actor's mailbox: the
// message in flight finishes on the old incarnation, the messages queued
// behind it reach the new one, and a bounded mailbox still accepts messages
// afterwards.
func TestRestartKeepsMailbox(t *testing.T) {
	ctx := context.TODO()
	actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))
	t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

	t.Run("queued messages are handled by the new incarnation", func(t *testing.T) {
		worker := NewMockWithheldWorkActor(50 * time.Millisecond)
		pid, err := actorSystem.Spawn(ctx, "queued", worker)
		require.NoError(t, err)

		for range 10 {
			require.NoError(t, Tell(ctx, pid, new(testpb.TestSend)))
		}

		// one message in flight, the other nine queued behind it
		pause.For(75 * time.Millisecond)
		require.NoError(t, pid.Restart(ctx))

		require.Eventually(t, func() bool { return worker.handled.Load() == 10 }, 5*time.Second, 10*time.Millisecond)
	})

	t.Run("a bounded mailbox still accepts messages after a restart", func(t *testing.T) {
		pid, err := actorSystem.Spawn(ctx, "bounded", NewMockActor(), WithMailbox(NewBoundedMailbox(10)))
		require.NoError(t, err)

		_, err = Ask(ctx, pid, new(testpb.TestReply), time.Second)
		require.NoError(t, err)

		require.NoError(t, pid.Restart(ctx))

		_, err = Ask(ctx, pid, new(testpb.TestReply), time.Second)
		require.NoError(t, err)
	})
}

// TestRestartNeverRunsTwoTurns checks that a restart hands the actor to one
// worker at a time: a message that reaches the new incarnation as soon as it is
// running must not be handled alongside the PostStart turn, or any later one.
func TestRestartNeverRunsTwoTurns(t *testing.T) {
	const (
		restarts   = 20
		perRestart = 50
	)

	ctx := context.TODO()
	actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))
	t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

	worker := NewMockWithheldWorkActor(200 * time.Microsecond)
	pid, err := actorSystem.Spawn(ctx, "overlap", worker)
	require.NoError(t, err)

	var sent int64
	for range restarts {
		// send from the moment the new incarnation accepts messages: the sends
		// made while it is down fail with ErrDead and are retried
		done := make(chan struct{})
		go func() {
			defer close(done)
			for accepted := 0; accepted < perRestart; {
				if Tell(ctx, pid, new(testpb.TestSend)) == nil {
					accepted++
				}
			}
		}()

		require.NoError(t, pid.Restart(ctx))
		<-done
		sent += perRestart

		require.Eventually(t, func() bool { return worker.handled.Load() == sent }, 5*time.Second, time.Millisecond)
	}

	require.Zero(t, worker.overlaps.Load(), "two workers ran the actor at once")
}

// TestFailureWithholdsQueuedMessages checks that the messages queued behind a
// failure wait for the supervision decision: a suspended actor handles none of
// them until it is reinstated, and a resume directive lets them run.
func TestFailureWithholdsQueuedMessages(t *testing.T) {
	ctx := context.TODO()
	actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))
	t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

	// fail sends a slow message, the failing one and ten more, all queued
	// while the first is in flight
	fail := func(t *testing.T, pid *PID) {
		require.NoError(t, Tell(ctx, pid, new(testpb.TestSend)))
		require.NoError(t, Tell(ctx, pid, new(testpb.TestTimeout)))
		for range 10 {
			require.NoError(t, Tell(ctx, pid, new(testpb.TestSend)))
		}
	}

	t.Run("a suspended actor handles nothing queued until reinstated", func(t *testing.T) {
		worker := NewMockWithheldWorkActor(50 * time.Millisecond)
		pid, err := actorSystem.Spawn(ctx, "suspended", worker)
		require.NoError(t, err)
		helper, err := actorSystem.Spawn(ctx, "helper", NewMockActor())
		require.NoError(t, err)

		fail(t, pid)
		require.Eventually(t, pid.IsSuspended, 5*time.Second, 10*time.Millisecond)

		pause.For(300 * time.Millisecond)
		require.EqualValues(t, 1, worker.handled.Load(), "only the message before the failure")

		require.NoError(t, helper.Reinstate(pid))
		require.Eventually(t, func() bool { return worker.handled.Load() == 11 }, 5*time.Second, 10*time.Millisecond)
	})

	t.Run("a resume directive lets the queued messages run", func(t *testing.T) {
		worker := NewMockWithheldWorkActor(10 * time.Millisecond)
		resume := supervisor.NewSupervisor(supervisor.WithAnyErrorDirective(supervisor.ResumeDirective))
		pid, err := actorSystem.Spawn(ctx, "resumed", worker, WithSupervisor(resume))
		require.NoError(t, err)

		fail(t, pid)
		require.Eventually(t, func() bool { return worker.handled.Load() == 11 }, 5*time.Second, 10*time.Millisecond)
		require.False(t, pid.IsSuspended())
	})

	t.Run("a restart directive hands the queued messages to the new incarnation", func(t *testing.T) {
		parent, err := actorSystem.Spawn(ctx, "parent", NewMockSupervisor())
		require.NoError(t, err)

		worker := NewMockWithheldWorkActor(50 * time.Millisecond)
		restart := supervisor.NewSupervisor(supervisor.WithAnyErrorDirective(supervisor.RestartDirective))
		pid, err := parent.SpawnChild(ctx, "restarted", worker, WithSupervisor(restart))
		require.NoError(t, err)

		fail(t, pid)
		require.Eventually(t, func() bool { return worker.handled.Load() == 11 }, 5*time.Second, 10*time.Millisecond)
		require.EqualValues(t, 1, pid.RestartCount())
		require.False(t, pid.IsSuspended())
	})

	t.Run("ErrDead is not supervised and pauses nothing", func(t *testing.T) {
		pid, err := actorSystem.Spawn(ctx, "dead-errors", NewMockActor())
		require.NoError(t, err)

		pid.submitSupervision(newSupervisionSignal(errors.ErrDead, nil))
		require.False(t, pid.isStateSet(supervisionPendingState))

		_, err = Ask(ctx, pid, new(testpb.TestReply), time.Second)
		require.NoError(t, err)
	})
}

// TestBehaviorStackKeepsDefault checks that the default behavior is never lost:
// UnBecomeStacked with nothing stacked has no effect, and UnBecome clears the
// stacked behaviors instead of piling the default on top of them.
func TestBehaviorStackKeepsDefault(t *testing.T) {
	ctx := context.TODO()
	actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))
	t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

	behavior := func(t *testing.T, pid *PID) string {
		reply, err := Ask(ctx, pid, new(testpb.TestReadiness), time.Second)
		require.NoError(t, err)
		return reply.(*testpb.Reply).GetContent()
	}

	command := func(t *testing.T, pid *PID, message any) {
		_, err := Ask(ctx, pid, message, time.Second)
		require.NoError(t, err)
	}

	t.Run("UnBecomeStacked with nothing stacked keeps the default", func(t *testing.T) {
		pid, err := actorSystem.Spawn(ctx, "unstacked", new(MockBehaviorStackActor))
		require.NoError(t, err)

		command(t, pid, new(testpb.DebitAccount))
		require.Equal(t, "default", behavior(t, pid))
		require.EqualValues(t, 1, pid.behaviorStack.Len())
	})

	t.Run("UnBecome clears the stacked behaviors", func(t *testing.T) {
		pid, err := actorSystem.Spawn(ctx, "unbecome", new(MockBehaviorStackActor))
		require.NoError(t, err)

		command(t, pid, new(testpb.CreateAccount))
		require.Equal(t, "stacked", behavior(t, pid))

		command(t, pid, new(testpb.TestBye))
		require.Equal(t, "default", behavior(t, pid))

		// nothing is left to return to
		command(t, pid, new(testpb.DebitAccount))
		require.Equal(t, "default", behavior(t, pid))
		require.EqualValues(t, 1, pid.behaviorStack.Len())
	})
}

// TestPanicSupervisedByItsErrorType checks that a panic is supervised by the
// type of the error it carries, as a recorded error is: the default
// PanicNilError rule restarts an actor that panics with nil, a rule for a user
// error type applies when the actor panics with that error, and a panic with an
// error that matches no rule still falls under the PanicError rule.
func TestPanicSupervisedByItsErrorType(t *testing.T) {
	ctx := context.TODO()
	actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))
	t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

	parent, err := actorSystem.Spawn(ctx, "parent", NewMockSupervisor())
	require.NoError(t, err)

	t.Run("panic(nil) is restarted by the default supervisor", func(t *testing.T) {
		child := NewMockFailingLifecycleActor(nil)
		pid, err := parent.SpawnChild(ctx, "nil-panic", child)
		require.NoError(t, err)

		require.NoError(t, Tell(ctx, pid, new(testpb.TestPanic)))
		require.Eventually(t, func() bool { return child.starts.Load() == 2 && pid.IsRunning() }, 5*time.Second, 10*time.Millisecond)
	})

	t.Run("a rule for the panicked error's type applies", func(t *testing.T) {
		resume := supervisor.NewSupervisor(supervisor.WithDirective(new(MockDirectiveError), supervisor.ResumeDirective))
		child := NewMockFailingLifecycleActor(new(MockDirectiveError))
		pid, err := parent.SpawnChild(ctx, "typed-panic", child, WithSupervisor(resume))
		require.NoError(t, err)

		require.NoError(t, Tell(ctx, pid, new(testpb.TestPanic)))

		// resumed: the actor answers, was neither restarted nor stopped
		_, err = Ask(ctx, pid, new(testpb.TestReply), time.Second)
		require.NoError(t, err)
		require.EqualValues(t, 1, child.starts.Load())
		require.Zero(t, child.stops.Load())
	})

	t.Run("a panic with an unmatched error uses the PanicError rule", func(t *testing.T) {
		child := NewMockFailingLifecycleActor(fmt.Errorf("boom"))
		pid, err := parent.SpawnChild(ctx, "plain-panic", child)
		require.NoError(t, err)

		require.NoError(t, Tell(ctx, pid, new(testpb.TestPanic)))
		require.Eventually(t, func() bool { return child.stops.Load() == 1 && !pid.IsRunning() }, 5*time.Second, 10*time.Millisecond)
	})
}

// TestRestartKeepsWatches checks that a restart is not a death: the restarted
// actor's watchers are not told, keep watching it and learn of its real stop,
// and the restarted actor keeps watching what it watched.
func TestRestartKeepsWatches(t *testing.T) {
	ctx := context.TODO()
	actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))
	t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

	t.Run("the watchers of a restarted actor", func(t *testing.T) {
		watcher := NewMockTerminatedProbeActor()
		watcherPID, err := actorSystem.Spawn(ctx, "watcher", watcher)
		require.NoError(t, err)
		watched, err := actorSystem.Spawn(ctx, "watched", NewMockActor())
		require.NoError(t, err)
		watcherPID.Watch(watched)

		require.NoError(t, watched.Restart(ctx))

		select {
		case <-watcher.received:
			t.Fatal("the watcher was told that a restarting actor terminated")
		case <-time.After(300 * time.Millisecond):
		}

		require.NoError(t, watched.Shutdown(ctx))

		select {
		case terminated := <-watcher.received:
			require.Equal(t, watched.Name(), terminated.ActorPath().Name())
		case <-time.After(5 * time.Second):
			t.Fatal("the watcher was not told of the stop after the restart")
		}
	})

	t.Run("the watches of a restarted actor", func(t *testing.T) {
		watcher := NewMockTerminatedProbeActor()
		watcherPID, err := actorSystem.Spawn(ctx, "restarted-watcher", watcher)
		require.NoError(t, err)
		watched, err := actorSystem.Spawn(ctx, "other", NewMockActor())
		require.NoError(t, err)
		watcherPID.Watch(watched)

		require.NoError(t, watcherPID.Restart(ctx))
		require.NoError(t, watched.Shutdown(ctx))

		select {
		case <-watcher.received:
		case <-time.After(5 * time.Second):
			t.Fatal("the restarted watcher lost its watch")
		}
	})
}

// TestTerminatedArrivesAfterNameRelease checks that a watcher told of a death
// can spawn the dead actor's name again at once: the name is released before
// the watchers are told. Extra watchers lengthen the window in which the old
// code told the watchers before releasing the name.
func TestTerminatedArrivesAfterNameRelease(t *testing.T) {
	const (
		rounds        = 200
		extraWatchers = 16
	)

	ctx := context.TODO()
	actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))
	t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

	respawner := NewMockRespawnOnTerminatedActor()
	respawnerPID, err := actorSystem.Spawn(ctx, "respawner", respawner)
	require.NoError(t, err)

	// the extra watchers only need to be told; MockActor lets Terminated through
	// as unhandled and never blocks a worker
	extras := make([]*PID, extraWatchers)
	for i := range extras {
		extras[i], err = actorSystem.Spawn(ctx, fmt.Sprintf("extra-%d", i), NewMockActor())
		require.NoError(t, err)
	}

	for round := range rounds {
		worker, err := actorSystem.Spawn(ctx, fmt.Sprintf("worker-%d", round), NewMockActor())
		require.NoError(t, err)

		for _, extra := range extras {
			extra.Watch(worker)
		}

		respawnerPID.Watch(worker)
		require.NoError(t, worker.Shutdown(ctx))

		select {
		case err := <-respawner.results:
			require.NoError(t, err, "round %d: the name was not free when Terminated arrived", round)
		case <-time.After(5 * time.Second):
			t.Fatalf("round %d: the respawner was not told", round)
		}
	}
}

// TestSuspendedWatcherReceivesTerminated checks that a watcher suspended when
// the watched actor stops is still told: Terminated is a control message, and
// control messages are handled while an actor is suspended.
func TestSuspendedWatcherReceivesTerminated(t *testing.T) {
	ctx := context.TODO()
	actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))
	t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

	watcher := NewMockTerminatedProbeActor()
	watcherPID, err := actorSystem.Spawn(ctx, "watcher", watcher)
	require.NoError(t, err)
	watched, err := actorSystem.Spawn(ctx, "watched", NewMockActor())
	require.NoError(t, err)
	watcherPID.Watch(watched)

	watcherPID.suspend("test")
	require.True(t, watcherPID.IsSuspended())

	require.NoError(t, watched.Shutdown(ctx))

	select {
	case <-watcher.received:
	case <-time.After(5 * time.Second):
		t.Fatal("the suspended watcher was not told")
	}
}

// TestShutdownTellsRemoteWatchers checks that the remote watchers of a stopping
// actor are sent Terminated: the registry entries that name them are cleared
// only after they have been told.
func TestShutdownTellsRemoteWatchers(t *testing.T) {
	ctx := context.TODO()
	actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))
	t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

	pid, err := actorSystem.Spawn(ctx, "watchee", NewMockActor())
	require.NoError(t, err)

	remoteWatcherAddr := address.New("remoteWatcher", "remoteSys", "10.0.0.1", 9000)
	actorSystem.getRemoteWatchRegistry().addWatcher(pid.ID(), remoteWatcherAddr)

	remotingMock := mocksremote.NewClient(t)
	remotingMock.EXPECT().
		RemoteTell(mock.Anything, pid.getAddress(), remoteWatcherAddr, mock.AnythingOfType("*actor.Terminated")).
		Return(nil).Once()

	pid.fieldsLocker.Lock()
	pid.remoting = remotingMock
	pid.fieldsLocker.Unlock()

	require.NoError(t, pid.Shutdown(ctx))
	remotingMock.AssertExpectations(t)
	require.Empty(t, actorSystem.getRemoteWatchRegistry().watchersFor(pid.ID()))
}

// TestRestartOfStoppedActorRejoinsTree checks that an actor restarted after it
// stopped goes back into the tree, under its parent, counted once: a top-level
// actor, a child, and a child whose supervised restart succeeds on a retry after
// a failed attempt left it dead.
func TestRestartOfStoppedActorRejoinsTree(t *testing.T) {
	ctx := context.TODO()
	// PreStart is retried by default; one attempt makes a PreStart failure fail
	// the restart
	actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger), WithActorInitMaxRetries(1))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))
	t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

	t.Run("a top-level actor", func(t *testing.T) {
		pid, err := actorSystem.Spawn(ctx, "revived", NewMockActor())
		require.NoError(t, err)
		before := actorSystem.NumActors()

		require.NoError(t, pid.Shutdown(ctx))
		require.NoError(t, pid.Restart(ctx))

		found, err := actorSystem.ActorOf(ctx, "revived")
		require.NoError(t, err)
		require.True(t, found.Equals(pid))
		require.Equal(t, before, actorSystem.NumActors())

		require.NoError(t, pid.Shutdown(ctx))
		require.Equal(t, before-1, actorSystem.NumActors())
	})

	t.Run("a child", func(t *testing.T) {
		parent, err := actorSystem.Spawn(ctx, "parent", NewMockSupervisor())
		require.NoError(t, err)
		child, err := parent.SpawnChild(ctx, "child", NewMockActor())
		require.NoError(t, err)

		require.NoError(t, child.Shutdown(ctx))
		require.Empty(t, parent.Children())

		require.NoError(t, child.Restart(ctx))
		require.Len(t, parent.Children(), 1)
	})

	t.Run("a child whose parent left the tree", func(t *testing.T) {
		parent, err := actorSystem.Spawn(ctx, "leaving-parent", NewMockSupervisor())
		require.NoError(t, err)
		child, err := parent.SpawnChild(ctx, "orphan", NewMockActor())
		require.NoError(t, err)

		require.NoError(t, child.Shutdown(ctx))
		clearPIDSlot(t, actorSystem, parent)

		require.ErrorIs(t, child.Restart(ctx), errors.ErrDead)
		require.False(t, child.IsRunning())
	})

	t.Run("a retried supervised restart", func(t *testing.T) {
		parent, err := actorSystem.Spawn(ctx, "retrying-parent", NewMockSupervisor())
		require.NoError(t, err)

		child := NewMockFailingLifecycleActor(nil)
		restart := supervisor.NewSupervisor(supervisor.WithAnyErrorDirective(supervisor.RestartDirective), supervisor.WithRetry(3, 200*time.Millisecond))
		pid, err := parent.SpawnChild(ctx, "retried", child, WithSupervisor(restart))
		require.NoError(t, err)

		// the first restart attempt fails in PreStart, the second succeeds
		child.preStartFailures.Store(1)
		require.NoError(t, Tell(ctx, pid, new(testpb.TestTimeout)))

		require.Eventually(t, func() bool { return child.starts.Load() == 3 && pid.IsRunning() }, 10*time.Second, 10*time.Millisecond)
		require.Len(t, parent.Children(), 1)
		require.True(t, parent.Children()[0].Equals(pid))
	})
}

// TestFailedSupervisedRestartTellsParent checks that a parent whose child
// cannot be restarted learns that the child died.
func TestFailedSupervisedRestartTellsParent(t *testing.T) {
	ctx := context.TODO()
	// PreStart is retried by default; one attempt makes a PreStart failure fail
	// the restart
	actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger), WithActorInitMaxRetries(1))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))
	t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

	parent := NewMockTerminatedProbeActor()
	parentPID, err := actorSystem.Spawn(ctx, "parent", parent)
	require.NoError(t, err)

	child := NewMockFailingLifecycleActor(nil)
	restart := supervisor.NewSupervisor(supervisor.WithAnyErrorDirective(supervisor.RestartDirective))
	pid, err := parentPID.SpawnChild(ctx, "child", child, WithSupervisor(restart))
	require.NoError(t, err)

	child.preStartFailures.Store(1)
	require.NoError(t, Tell(ctx, pid, new(testpb.TestTimeout)))

	select {
	case terminated := <-parent.received:
		require.Equal(t, pid.Name(), terminated.ActorPath().Name())
	case <-time.After(5 * time.Second):
		t.Fatal("the parent was not told that its child died")
	}

	require.False(t, pid.IsRunning())
}

// TestSupervisedRestartRunsPostStop checks that a restart decided by the
// supervisor stops the failed incarnation, PostStop included, before PreStart
// runs again, as a restart of a running actor does.
func TestSupervisedRestartRunsPostStop(t *testing.T) {
	ctx := context.TODO()
	actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))
	t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

	parent, err := actorSystem.Spawn(ctx, "parent", NewMockSupervisor())
	require.NoError(t, err)

	child := NewMockFailingLifecycleActor(nil)
	restart := supervisor.NewSupervisor(supervisor.WithAnyErrorDirective(supervisor.RestartDirective))
	pid, err := parent.SpawnChild(ctx, "child", child, WithSupervisor(restart))
	require.NoError(t, err)

	require.NoError(t, Tell(ctx, pid, new(testpb.TestTimeout)))

	require.Eventually(t, func() bool { return child.starts.Load() == 2 && pid.IsRunning() }, 5*time.Second, 10*time.Millisecond)
	require.EqualValues(t, 1, child.stops.Load())
	require.Equal(t, 1, pid.RestartCount())
}

// TestRestartKeepsCountersAndDependencies checks what a restart of a running
// actor keeps: the restart count accumulates, the uptime starts again, and the
// dependencies are still there for the new incarnation's PreStart.
func TestRestartKeepsCountersAndDependencies(t *testing.T) {
	ctx := context.TODO()
	actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))
	t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

	actor := NewMockFailingLifecycleActor(nil)
	pid, err := actorSystem.Spawn(ctx, "counted", actor, WithDependencies(NewMockDependency("dep", "user", "mail")))
	require.NoError(t, err)
	require.EqualValues(t, 1, actor.dependencies.Load())

	require.NoError(t, pid.Restart(ctx))
	require.NoError(t, pid.Restart(ctx))

	require.Equal(t, 2, pid.RestartCount())
	require.Less(t, pid.Uptime(), int64(5))
	require.NotNil(t, pid.Dependency("dep"))
	require.EqualValues(t, 1, actor.dependencies.Load())
	require.EqualValues(t, 3, actor.starts.Load())
	require.EqualValues(t, 2, actor.stops.Load())
}

// TestMetricProcessedCountBeforePostStart checks that the snapshot of an actor
// that has not handled PostStart yet reports zero processed messages rather
// than an underflow.
func TestMetricProcessedCountBeforePostStart(t *testing.T) {
	ctx := context.TODO()
	actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))
	t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

	pid, err := actorSystem.Spawn(ctx, "fresh", NewMockActor())
	require.NoError(t, err)

	// the count an actor has between init and its first turn
	pid.processedCount.Store(0)

	metric := pid.Metric(ctx)
	require.NotNil(t, metric)
	require.Zero(t, metric.ProcessedCount())
}

// TestStashSizeDuringStashModeRequest checks that reading the stash size while
// a stash-mode request creates the stash buffer on the actor's turn is safe:
// the race detector reports nothing.
func TestStashSizeDuringStashModeRequest(t *testing.T) {
	sys, ctx := newReentrancySystem(t)
	target := spawnReentrancyActor(t, sys, ctx, "stash-size-target", responderWithDelay(10*time.Millisecond, nil))
	requester := spawnReentrancyActor(t, sys, ctx, "stash-size-requester", func(rctx *ReceiveContext) {
		if msg, ok := rctx.Message().(*testpb.TestWait); ok {
			rctx.Request(target, msg)
		}
	}, WithReentrancy(reentrancy.New(reentrancy.WithMode(reentrancy.StashNonReentrant))))

	done := make(chan struct{})
	reads := make(chan struct{})
	go func() {
		defer close(reads)
		for {
			select {
			case <-done:
				return
			default:
				_ = requester.StashSize()
			}
		}
	}()

	require.NoError(t, Tell(ctx, requester, testpb.TestWait_builder{Duration: 1}.Build()))
	require.Eventually(t, func() bool { return requester.stashState.Load() != nil }, 5*time.Second, time.Millisecond)

	close(done)
	<-reads
}

// TestPassivationRaces checks the two races between a passivation attempt and
// the rest of the actor: an attempt that runs after a Shutdown stops nothing a
// second time, and an attempt that takes the actor just after a message was
// accepted hands it back with that message scheduled.
func TestPassivationRaces(t *testing.T) {
	ctx := context.TODO()
	actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))
	t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

	t.Run("an attempt after a shutdown runs PostStop once", func(t *testing.T) {
		actor := NewMockFailingLifecycleActor(nil)
		pid, err := actorSystem.Spawn(ctx, "stopped", actor, WithPassivationStrategy(passivation.NewTimeBasedStrategy(time.Hour)))
		require.NoError(t, err)

		require.NoError(t, pid.Shutdown(ctx))
		require.False(t, pid.tryPassivation("test"))
		require.EqualValues(t, 1, actor.stops.Load())
	})

	t.Run("a message accepted just before the attempt is kept", func(t *testing.T) {
		worker := NewMockWithheldWorkActor(0)
		pid, err := actorSystem.Spawn(ctx, "busy", worker, WithPassivationStrategy(passivation.NewTimeBasedStrategy(time.Hour)))
		require.NoError(t, err)
		require.Eventually(t, func() bool { return pid.ProcessedCount() >= 1 }, time.Second, 10*time.Millisecond)

		// a sender that enqueued and lost the race to schedule the actor
		require.NoError(t, enqueueTell(pid.mailbox, ctx, actorSystem.NoSender(), new(testpb.TestSend)))

		require.False(t, pid.tryPassivation("test"))
		require.True(t, pid.IsRunning())
		require.Eventually(t, func() bool { return worker.handled.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
	})
}

func TestFailedPostStop(t *testing.T) {
	ctx := context.TODO()
	host := "127.0.0.1"
	ports := dynaport.Get(1)

	actorSystem, err := NewActorSystem("testSys",
		WithRemote(remote.NewConfig(host, ports[0])),
		WithLogger(log.DiscardLogger))

	require.NoError(t, err)
	require.NotNil(t, actorSystem)

	require.NoError(t, actorSystem.Start(ctx))

	pause.For(time.Second)
	pid, err := actorSystem.Spawn(ctx, "PostStop", &MockPostStopFailingActor{})

	require.NoError(t, err)
	assert.NotNil(t, pid)

	assert.Error(t, pid.Shutdown(ctx))
	pause.For(time.Second)
	assert.NoError(t, actorSystem.Stop(ctx))
}

func TestShutdown(t *testing.T) {
	t.Run("With Shutdown panic to child stop failure", func(t *testing.T) {
		// create a test context
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		parent, err := actorSystem.Spawn(ctx, "test", NewMockSupervisor())
		require.NoError(t, err)
		assert.NotNil(t, parent)

		// create the child actor
		child, err := parent.SpawnChild(ctx, "SpawnChild", &MockPostStopFailingActor{})
		assert.NoError(t, err)
		assert.NotNil(t, child)

		assert.Len(t, parent.Children(), 1)

		//stop the
		assert.Error(t, parent.Shutdown(ctx))
		pause.For(2 * time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With a failed PostStop still releasing the name and telling the watchers", func(t *testing.T) {
		singleProcessor(t)
		ctx := context.Background()
		system, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, system.Start(ctx))
		t.Cleanup(func() { require.NoError(t, system.Stop(ctx)) })

		watcher := NewMockLifecycleOrderActor()
		watcherPID, err := system.Spawn(ctx, "watcher", watcher)
		require.NoError(t, err)
		require.Equal(t, "PostStart", nextHandled(t, watcher))

		killed, err := system.Spawn(ctx, "worker", &MockPostStopFailingActor{})
		require.NoError(t, err)
		watcherPID.Watch(killed)
		actors := system.NumActors()

		require.Error(t, system.Kill(ctx, "worker"))
		require.False(t, killed.IsRunning())
		require.Equal(t, actors-1, system.NumActors())
		require.Equal(t, "Terminated", nextHandled(t, watcher))

		spawned, err := system.Spawn(ctx, "worker", NewMockActor())
		require.NoError(t, err)
		require.NotSame(t, killed, spawned)
		require.True(t, spawned.IsRunning())
	})
}

func TestBatchTell(t *testing.T) {
	t.Run("With happy path", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the actor path
		actor := NewMockActor()
		pid, err := actorSystem.Spawn(ctx, "test", actor)
		require.NoError(t, err)
		require.NotNil(t, pid)

		// batch tell
		require.NoError(t, pid.BatchTell(ctx, pid, new(testpb.TestSend), new(testpb.TestSend)))
		// wait for the asynchronous processing to complete
		pause.For(100 * time.Millisecond)
		assert.EqualValues(t, 2, pid.ProcessedCount()-1)
		// shutdown the actor when
		// wait a while because exchange is ongoing
		pause.For(time.Second)
		assert.NoError(t, pid.Shutdown(ctx))
		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With a Tell behavior", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the actor path
		actor := NewMockActor()
		pid, err := actorSystem.Spawn(ctx, "test", actor)
		require.NoError(t, err)
		require.NotNil(t, pid)

		// batch tell
		require.NoError(t, pid.BatchTell(ctx, pid, new(testpb.TestSend)))
		// wait for the asynchronous processing to complete
		pause.For(100 * time.Millisecond)
		assert.EqualValues(t, 1, pid.ProcessedCount()-1)
		// shutdown the actor when
		// wait a while because exchange is ongoing
		pause.For(time.Second)
		assert.NoError(t, pid.Shutdown(ctx))
		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With a dead actor", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)
		// create the actor path
		actor := NewMockActor()
		pid, err := actorSystem.Spawn(ctx, "test", actor)
		require.NoError(t, err)
		require.NotNil(t, pid)

		pause.For(time.Second)
		assert.NoError(t, pid.Shutdown(ctx))

		pause.For(time.Second)
		// batch tell
		require.Error(t, pid.BatchTell(ctx, pid, new(testpb.TestSend)))
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With no messages", func(t *testing.T) {
		d := newDispatcher(2, dispatcherThroughput)
		sender := newDispatchTestPID(d)
		receiver := newDispatchTestPID(d)

		require.NoError(t, sender.BatchTell(context.Background(), receiver))
		require.True(t, receiver.mailbox.IsEmpty())
		require.Equal(t, dispatchIdle, receiver.schedState.v.Load(), "an empty batch must not schedule the actor")
	})
}

func TestBatchAsk(t *testing.T) {
	t.Run("With happy path", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)
		// create the actor path
		actor := &MockExchanger{}

		pid, err := actorSystem.Spawn(ctx, "test", actor)
		require.NoError(t, err)
		require.NotNil(t, pid)

		// batch ask
		responses, err := pid.BatchAsk(ctx, pid, []any{new(testpb.TestReply), new(testpb.TestReply)}, replyTimeout)
		require.NoError(t, err)
		for reply := range responses {
			require.NoError(t, err)
			require.NotNil(t, reply)
			expected := new(testpb.Reply)
			actual, ok := reply.(*testpb.Reply)
			require.True(t, ok)
			assert.True(t, proto.Equal(expected, actual))
		}

		// wait a while because exchange is ongoing
		pause.For(time.Second)
		assert.NoError(t, pid.Shutdown(ctx))
		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With a dead actor", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)
		// create the actor path
		actor := &MockExchanger{}

		pid, err := actorSystem.Spawn(ctx, "test", actor)
		require.NoError(t, err)
		require.NotNil(t, pid)

		pause.For(time.Second)
		assert.NoError(t, pid.Shutdown(ctx))

		pause.For(time.Second)

		// batch ask
		responses, err := pid.BatchAsk(ctx, pid, []any{new(testpb.TestReply), new(testpb.TestReply)}, replyTimeout)
		require.Error(t, err)
		require.Nil(t, responses)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With a timeout", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the actor path
		actor := NewMockActor()

		pid, err := actorSystem.Spawn(ctx, "test", actor)
		require.NoError(t, err)
		require.NotNil(t, pid)

		// batch ask
		responses, err := pid.BatchAsk(ctx, pid, []any{new(testpb.TestTimeout), new(testpb.TestReply)}, replyTimeout)
		require.Error(t, err)
		require.Empty(t, responses)

		// wait a while because exchange is ongoing
		pause.For(time.Second)
		assert.NoError(t, pid.Shutdown(ctx))
		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
}

func TestRemoteReSpawn(t *testing.T) {
	t.Run("With actor not found returns ErrActorNotFound", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "127.0.0.1"

		sys, err := NewActorSystem("test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))

		actorRef, err := sys.Spawn(ctx, "Exchange1", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, actorRef)

		// RemoteReSpawn for non-existent actor: addr is nil, returns not found
		remotePID, err := actorRef.RemoteReSpawn(ctx, host, remotingPort, "nonexistent")
		require.Error(t, err)
		require.Nil(t, remotePID)
		assert.ErrorIs(t, err, errors.ErrActorNotFound)

		t.Cleanup(func() { assert.NoError(t, sys.Stop(ctx)) })
	})

	t.Run("With actor found returns remote PID", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "127.0.0.1"

		sys, err := NewActorSystem("test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))

		actorRef, err := sys.Spawn(ctx, "Exchange1", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, actorRef)

		remotePID, err := actorRef.RemoteReSpawn(ctx, host, remotingPort, "Exchange1")
		require.NoError(t, err)
		require.NotNil(t, remotePID)
		assert.True(t, remotePID.IsRemote())
		assert.Equal(t, "Exchange1", remotePID.Name())

		t.Cleanup(func() { assert.NoError(t, sys.Stop(ctx)) })
	})

	t.Run("With remoting not enabled returns ErrRemotingDisabled", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "127.0.0.1"

		sys, err := NewActorSystem("test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))

		actorRef, err := sys.Spawn(ctx, "Exchange1", &MockExchanger{})
		require.NoError(t, err)
		actorRef.remoting = nil

		remotePID, err := actorRef.RemoteReSpawn(ctx, host, remotingPort, "Exchange2")
		require.Error(t, err)
		require.Nil(t, remotePID)
		assert.ErrorIs(t, err, errors.ErrRemotingDisabled)

		t.Cleanup(func() { assert.NoError(t, sys.Stop(ctx)) })
	})

	t.Run("With remoting server unreachable returns error", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "127.0.0.1"

		sys, err := NewActorSystem("test", WithLogger(logger))
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))

		actorRef, err := sys.Spawn(ctx, "Exchange1", &MockExchanger{})
		require.NoError(t, err)

		remotePID, err := actorRef.RemoteReSpawn(ctx, host, remotingPort, "Exchange2")
		require.Error(t, err)
		require.Nil(t, remotePID)

		t.Cleanup(func() { assert.NoError(t, sys.Stop(ctx)) })
	})
}

func TestRemoteStop(t *testing.T) {
	t.Run("With actor address not found", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "127.0.0.1"

		// create the actor system
		sys, err := NewActorSystem("test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// create an exchanger 1
		actorName1 := "Exchange1"
		actorRef1, err := sys.Spawn(ctx, actorName1, &MockExchanger{})

		require.NoError(t, err)
		assert.NotNil(t, actorRef1)

		// let us lookup actor two
		actorName2 := "Exchange2"
		err = actorRef1.RemoteStop(ctx, host, remotingPort, actorName2)
		require.NoError(t, err)

		t.Cleanup(func() {
			assert.NoError(t, sys.Stop(ctx))
		})
	})
	t.Run("With remoting enabled and actor started", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "127.0.0.1"

		// create the actor system
		sys, err := NewActorSystem("test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// create an exchanger 1
		actorName1 := "Exchange1"
		actorRef1, err := sys.Spawn(ctx, actorName1, &MockExchanger{})
		require.NoError(t, err)
		assert.NotNil(t, actorRef1)

		// create an exchanger 1
		actorName2 := "Exchange2"
		actorRef2, err := sys.Spawn(ctx, actorName2, &MockExchanger{})
		require.NoError(t, err)
		assert.NotNil(t, actorRef2)

		err = actorRef1.RemoteStop(ctx, host, remotingPort, actorName2)
		require.NoError(t, err)

		t.Cleanup(func() {
			assert.NoError(t, sys.Stop(ctx))
		})
	})
	t.Run("With remoting enabled and actor not started", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "127.0.0.1"

		// create the actor system
		sys, err := NewActorSystem("test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// create an exchanger 1
		actorName1 := "Exchange1"
		actorRef1, err := sys.Spawn(ctx, actorName1, &MockExchanger{})
		require.NoError(t, err)
		assert.NotNil(t, actorRef1)

		actorName2 := "Exchange2"
		err = actorRef1.RemoteStop(ctx, host, remotingPort, actorName2)
		require.NoError(t, err)

		t.Cleanup(func() {
			assert.NoError(t, sys.Stop(ctx))
		})
	})
	t.Run("With remoting is not enabled", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "127.0.0.1"

		// create the actor system
		sys, err := NewActorSystem("test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// create an exchanger 1
		actorName1 := "Exchange1"
		actorRef1, err := sys.Spawn(ctx, actorName1, &MockExchanger{})
		require.NoError(t, err)
		assert.NotNil(t, actorRef1)

		actorRef1.remoting = nil

		actorName2 := "Exchange2"
		err = actorRef1.RemoteStop(ctx, host, remotingPort, actorName2)
		require.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrRemotingDisabled)

		t.Cleanup(func() {
			assert.NoError(t, sys.Stop(ctx))
		})
	})
}

func TestEquals(t *testing.T) {
	ctx := context.TODO()
	logger := log.DiscardLogger
	sys, err := NewActorSystem("test",
		WithLogger(logger))

	require.NoError(t, err)
	err = sys.Start(ctx)
	assert.NoError(t, err)

	pid1, err := sys.Spawn(ctx, "test", NewMockActor())
	require.NoError(t, err)
	assert.NotNil(t, pid1)

	pid2, err := sys.Spawn(ctx, "exchange", &MockExchanger{})
	require.NoError(t, err)
	assert.NotNil(t, pid2)

	noSender := sys.NoSender()
	assert.False(t, pid1.Equals(noSender))
	assert.False(t, pid2.Equals(noSender))
	assert.False(t, pid1.Equals(pid2))

	// names are case-sensitive, so two names that differ only by case are two
	// actors: neither equals the other, and each is the other's sibling
	upper, err := sys.Spawn(ctx, "Worker", NewMockActor())
	require.NoError(t, err)
	lower, err := sys.Spawn(ctx, "worker", NewMockActor())
	require.NoError(t, err)

	assert.True(t, upper.Equals(upper))
	assert.False(t, upper.Equals(lower))
	// PIDs are identities: compare pointers, not field by field, since the
	// workers write a live PID's scheduling state while the test reads it
	assert.True(t, slices.Contains(sys.tree().siblings(upper), lower), "lower must be a sibling of upper")

	err = sys.Stop(ctx)
	assert.NoError(t, err)
}

func TestName(t *testing.T) {
	ctx := context.TODO()
	host := "127.0.0.1"
	ports := dynaport.Get(1)

	actorSystem, err := NewActorSystem("testSys",
		WithRemote(remote.NewConfig(host, ports[0])),
		WithLogger(log.DiscardLogger))

	require.NoError(t, err)
	require.NotNil(t, actorSystem)

	require.NoError(t, actorSystem.Start(ctx))

	pause.For(time.Second)

	// create the actor ref
	pid, err := actorSystem.Spawn(ctx, "Exchange1", &MockExchanger{})
	require.NoError(t, err)
	assert.NotNil(t, pid)

	expected := "Exchange1"
	actual := pid.Name()
	require.Equal(t, expected, actual)

	// stop the actor
	err = pid.Shutdown(ctx)
	assert.NoError(t, err)
	pause.For(time.Second)
	assert.NoError(t, actorSystem.Stop(ctx))
}

func TestPipeTo(t *testing.T) {
	t.Run("With happy path", func(t *testing.T) {
		askTimeout := time.Minute
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create actor1
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create actor2
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid2)

		pause.For(500 * time.Millisecond)
		// zero message received by both actors
		require.Zero(t, pid1.ProcessedCount()-1)
		require.Zero(t, pid2.ProcessedCount()-1)

		task := func() (any, error) {
			// simulate a long-running task
			pause.For(time.Second)
			return new(testpb.TaskComplete), nil
		}

		err = pid1.PipeTo(ctx, pid2, task)
		require.NoError(t, err)

		var wg sync.WaitGroup
		wg.Go(func() {
			// Wait for some time and during that period send some messages to the actor
			// send three messages while waiting for the future to completed
			_, _ = Ask(ctx, pid1, new(testpb.TestReply), askTimeout)
			_, _ = Ask(ctx, pid1, new(testpb.TestReply), askTimeout)
			_, _ = Ask(ctx, pid1, new(testpb.TestReply), askTimeout)
			pause.For(time.Second)
		})
		wg.Wait()

		pause.For(time.Second)

		require.EqualValues(t, 3, pid1.ProcessedCount()-1)
		require.EqualValues(t, 1, pid2.ProcessedCount()-1)

		pause.For(time.Second)
		assert.NoError(t, pid1.Shutdown(ctx))
		assert.NoError(t, pid2.Shutdown(ctx))
		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With dead actor", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create actor1
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create actor2
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid2)

		// shutdown the actor after one second of liveness
		pause.For(time.Second)
		require.NoError(t, pid2.Shutdown(ctx))

		task := func() (any, error) {
			// simulate a long-running task
			pause.For(time.Second)
			return new(testpb.TaskComplete), nil
		}

		err = pid1.PipeTo(ctx, pid2, task)
		require.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrDead)

		pause.For(time.Second)
		assert.NoError(t, pid1.Shutdown(ctx))
		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With undefined task", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create actor1
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create actor2
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid2)

		pause.For(time.Second)

		// zero message received by both actors
		require.Zero(t, pid1.ProcessedCount()-1)
		require.Zero(t, pid2.ProcessedCount()-1)

		err = pid1.PipeTo(ctx, pid2, nil)
		require.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrUndefinedTask)

		pause.For(time.Second)
		assert.NoError(t, pid1.Shutdown(ctx))
		assert.NoError(t, pid2.Shutdown(ctx))
		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With failed task result in deadletter", func(t *testing.T) {
		askTimeout := time.Minute
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create a deadletter subscriber
		consumer, err := actorSystem.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, consumer)

		// create actor1
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create actor2
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid2)

		pause.For(time.Second)

		// zero message received by both actors
		require.Zero(t, pid1.ProcessedCount()-1)
		require.Zero(t, pid2.ProcessedCount()-1)

		task := func() (any, error) {
			// simulate a long-running task
			pause.For(time.Second)
			return nil, assert.AnError
		}

		cancelCtx, cancel := context.WithCancel(ctx)
		err = pid1.PipeTo(cancelCtx, pid2, task)
		require.NoError(t, err)

		var wg sync.WaitGroup
		wg.Go(func() {
			// Wait for some time and during that period send some messages to the actor
			// send three messages while waiting for the future to completed
			_, _ = Ask(ctx, pid1, new(testpb.TestReply), askTimeout)
			_, _ = Ask(ctx, pid1, new(testpb.TestReply), askTimeout)
			_, _ = Ask(ctx, pid1, new(testpb.TestReply), askTimeout)
			pause.For(time.Second)
		})

		cancel()
		wg.Wait()

		pause.For(time.Second)

		require.EqualValues(t, 3, pid1.ProcessedCount()-1)

		// no message piped to the actor
		require.Zero(t, pid2.ProcessedCount()-1)

		var items []*Deadletter
		for message := range consumer.Iterator() {
			payload := message.Payload()
			// only listening to deadletter
			deadletter, ok := payload.(*Deadletter)
			if ok {
				items = append(items, deadletter)
			}
		}

		require.Len(t, items, 1)

		pause.For(time.Second)
		assert.NoError(t, pid1.Shutdown(ctx))
		assert.NoError(t, pid2.Shutdown(ctx))
		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With explicit timeout", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))
		pause.For(time.Second)

		// create a deadletter subscriber
		consumer, err := actorSystem.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, consumer)

		// create actor1
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create actor2
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid2)

		pause.For(500 * time.Millisecond)
		// zero message received by both actors
		require.Zero(t, pid1.ProcessedCount()-1)
		require.Zero(t, pid2.ProcessedCount()-1)

		task := func() (any, error) {
			// simulate a long-running task
			pause.For(time.Second)
			return new(testpb.TaskComplete), nil
		}

		err = pid1.PipeTo(ctx, pid2, task, WithTimeout(500*time.Millisecond))
		require.NoError(t, err)
		pause.For(time.Second)

		// no message piped to the actor
		require.Zero(t, pid2.ProcessedCount()-1)

		var items []*Deadletter
		for message := range consumer.Iterator() {
			payload := message.Payload()
			// only listening to deadletter
			deadletter, ok := payload.(*Deadletter)
			if ok {
				items = append(items, deadletter)
			}
		}

		require.Len(t, items, 1)

		pause.For(time.Second)
		assert.NoError(t, pid1.Shutdown(ctx))
		assert.NoError(t, pid2.Shutdown(ctx))
		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With successful circuit breaker", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))
		pause.For(time.Second)

		// create a deadletter subscriber
		consumer, err := actorSystem.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, consumer)

		// create actor1
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create actor2
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid2)

		pause.For(500 * time.Millisecond)
		// zero message received by both actors
		require.Zero(t, pid1.ProcessedCount()-1)
		require.Zero(t, pid2.ProcessedCount()-1)

		task := func() (any, error) {
			// simulate a long-running task
			pause.For(time.Second)
			return new(testpb.TaskComplete), nil
		}

		cb := breaker.NewCircuitBreaker(
			breaker.WithFailureRate(0.5),
			breaker.WithMinRequests(2),
			breaker.WithOpenTimeout(50*time.Millisecond),
			breaker.WithWindow(100*time.Millisecond, 2),
			breaker.WithHalfOpenMaxCalls(1),
		)

		err = pid1.PipeTo(ctx, pid2, task, WithCircuitBreaker(cb))
		require.NoError(t, err)
		pause.For(time.Second)

		var wg sync.WaitGroup
		wg.Go(func() {
			// Wait for some time and during that period send some messages to the actor
			// send three messages while waiting for the future to completed
			_, _ = Ask(ctx, pid1, new(testpb.TestReply), time.Minute)
			_, _ = Ask(ctx, pid1, new(testpb.TestReply), time.Minute)
			_, _ = Ask(ctx, pid1, new(testpb.TestReply), time.Minute)
			pause.For(time.Second)
		})
		wg.Wait()

		pause.For(time.Second)

		require.EqualValues(t, 3, pid1.ProcessedCount()-1)
		require.EqualValues(t, 1, pid2.ProcessedCount()-1)

		pause.For(time.Second)
		assert.NoError(t, pid1.Shutdown(ctx))
		assert.NoError(t, pid2.Shutdown(ctx))
		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With circuit breaker on failed task", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))
		pause.For(time.Second)

		// create a deadletter subscriber
		consumer, err := actorSystem.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, consumer)

		// create actor1
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create actor2
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid2)

		pause.For(500 * time.Millisecond)
		// zero message received by both actors
		require.Zero(t, pid1.ProcessedCount()-1)
		require.Zero(t, pid2.ProcessedCount()-1)

		task := func() (any, error) {
			// simulate a long-running task
			pause.For(time.Second)
			return nil, assert.AnError
		}

		cb := breaker.NewCircuitBreaker(
			breaker.WithFailureRate(0.5),
			breaker.WithMinRequests(1),
		)

		err = pid1.PipeTo(ctx, pid2, task, WithCircuitBreaker(cb))
		require.NoError(t, err)
		pause.For(time.Second)

		// no message piped to the actor
		require.Zero(t, pid2.ProcessedCount()-1)

		pause.For(time.Second)

		var items []*Deadletter
		for message := range consumer.Iterator() {
			payload := message.Payload()
			// only listening to deadletter
			deadletter, ok := payload.(*Deadletter)
			if ok {
				items = append(items, deadletter)
			}
		}

		require.Len(t, items, 1)

		pause.For(time.Second)
		assert.NoError(t, pid1.Shutdown(ctx))
		assert.NoError(t, pid2.Shutdown(ctx))
		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With dead actor after task scheduled", func(t *testing.T) {
		askTimeout := time.Minute
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create a deadletter subscriber
		consumer, err := actorSystem.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, consumer)

		// create actor1
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create actor2
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid2)

		pause.For(500 * time.Millisecond)
		// zero message received by both actors
		require.Zero(t, pid1.ProcessedCount()-1)
		require.Zero(t, pid2.ProcessedCount()-1)

		task := func() (any, error) {
			// simulate a long-running task
			pause.For(time.Second)
			return new(testpb.TaskComplete), nil
		}

		err = pid1.PipeTo(ctx, pid2, task)
		require.NoError(t, err)

		require.NoError(t, pid2.Shutdown(ctx))

		var wg sync.WaitGroup
		wg.Go(func() {
			// Wait for some time and during that period send some messages to the actor
			// send three messages while waiting for the future to completed
			_, _ = Ask(ctx, pid1, new(testpb.TestReply), askTimeout)
			_, _ = Ask(ctx, pid1, new(testpb.TestReply), askTimeout)
			_, _ = Ask(ctx, pid1, new(testpb.TestReply), askTimeout)
			pause.For(time.Second)
		})
		wg.Wait()

		pause.For(time.Second)

		require.EqualValues(t, 3, pid1.ProcessedCount()-1)

		var items []*Deadletter
		for message := range consumer.Iterator() {
			payload := message.Payload()
			// only listening to deadletter
			deadletter, ok := payload.(*Deadletter)
			if ok {
				items = append(items, deadletter)
			}
		}

		require.Len(t, items, 1)
		msg := items[0].Message()
		require.NotNil(t, msg)
		actual, ok := msg.(*testpb.TaskComplete)
		require.True(t, ok)
		require.True(t, proto.Equal(new(testpb.TaskComplete), actual))

		pause.For(time.Second)
		require.NoError(t, pid1.Shutdown(ctx))
		pause.For(time.Second)
		require.NoError(t, actorSystem.Stop(ctx))
	})
}

func TestSendAsync(t *testing.T) {
	t.Run("With local actor", func(t *testing.T) {
		ctx := context.Background()
		actorSystem, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := actorSystem.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		receivingActor := NewMockActor()
		receiver, err := actorSystem.Spawn(ctx, "receiver", receivingActor)
		assert.NoError(t, err)
		assert.NotNil(t, receiver)

		pause.For(time.Second)

		sender, err := actorSystem.Spawn(ctx, "sender", NewMockActor())
		assert.NoError(t, err)
		assert.NotNil(t, sender)

		pause.For(time.Second)

		err = sender.SendAsync(ctx, receiver.Name(), new(testpb.TestSend))
		require.NoError(t, err)

		t.Cleanup(func() {
			assert.NoError(t, actorSystem.Stop(ctx))
		})
	})
	t.Run("With dead Sender", func(t *testing.T) {
		ctx := context.Background()
		actorSystem, _ := NewActorSystem("testSys",
			WithLogger(log.DiscardLogger))

		// start the actor system
		err := actorSystem.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		receivingActor := NewMockActor()
		receiver, err := actorSystem.Spawn(ctx, "receiver", receivingActor)
		assert.NoError(t, err)
		assert.NotNil(t, receiver)

		pause.For(time.Second)

		sender, err := actorSystem.Spawn(ctx, "sender", NewMockActor())
		assert.NoError(t, err)
		assert.NotNil(t, sender)

		pause.For(time.Second)

		require.NoError(t, actorSystem.Kill(ctx, sender.Name()))

		err = sender.SendAsync(ctx, receiver.Name(), new(testpb.TestSend))
		require.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrDead)

		t.Cleanup(func() {
			assert.NoError(t, actorSystem.Stop(ctx))
		})
	})
	t.Run("With cluster enabled", func(t *testing.T) {
		// create a context
		ctx := context.TODO()
		// start the NATS server
		srv := startNatsServer(t)

		// create and start system cluster
		node1, sd1 := startNATsSystem(t, srv.Addr().String())
		require.NotNil(t, node1)
		require.NotNil(t, sd1)

		// create and start system cluster
		node2, sd2 := startNATsSystem(t, srv.Addr().String())
		require.NotNil(t, node2)
		require.NotNil(t, sd2)

		// create an actor on node1
		receiver, err := node1.Spawn(ctx, "receiver", NewMockActor())
		assert.NoError(t, err)
		assert.NotNil(t, receiver)
		pause.For(time.Second)

		sender, err := node2.Spawn(ctx, "sender", NewMockActor())
		assert.NoError(t, err)
		assert.NotNil(t, sender)

		pause.For(time.Second)

		err = sender.SendAsync(ctx, receiver.Name(), new(testpb.TestSend))
		require.NoError(t, err)

		t.Cleanup(func() {
			assert.NoError(t, node1.Stop(ctx))
			assert.NoError(t, node2.Stop(ctx))
			assert.NoError(t, sd2.Close())
			assert.NoError(t, sd1.Close())
			srv.Shutdown()
		})
	})
	t.Run("With cluster enabled and Actor not found", func(t *testing.T) {
		// create a context
		ctx := context.TODO()
		// start the NATS server
		srv := startNatsServer(t)

		// create and start system cluster
		node1, sd1 := startNATsSystem(t, srv.Addr().String())
		require.NotNil(t, node1)
		require.NotNil(t, sd1)

		// create and start system cluster
		node2, sd2 := startNATsSystem(t, srv.Addr().String())
		require.NotNil(t, node2)
		require.NotNil(t, sd2)

		sender, err := node2.Spawn(ctx, "sender", NewMockActor())
		assert.NoError(t, err)
		assert.NotNil(t, sender)

		pause.For(time.Second)

		err = sender.SendAsync(ctx, "receiver", new(testpb.TestSend))
		require.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrActorNotFound)

		t.Cleanup(func() {
			assert.NoError(t, node1.Stop(ctx))
			assert.NoError(t, node2.Stop(ctx))
			assert.NoError(t, sd2.Close())
			assert.NoError(t, sd1.Close())
			srv.Shutdown()
		})
	})
}

func TestSendSync(t *testing.T) {
	t.Run("With local actor", func(t *testing.T) {
		ctx := context.Background()
		actorSystem, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := actorSystem.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		receiver, err := actorSystem.Spawn(ctx, "receiver", NewMockActor())
		assert.NoError(t, err)
		assert.NotNil(t, receiver)

		pause.For(time.Second)

		sender, err := actorSystem.Spawn(ctx, "sender", NewMockActor())
		assert.NoError(t, err)
		assert.NotNil(t, sender)

		pause.For(time.Second)

		response, err := sender.SendSync(ctx, receiver.Name(), new(testpb.TestReply), replyTimeout)
		require.NoError(t, err)
		require.NotNil(t, response)
		expected := testpb.Reply_builder{Content: "received message"}.Build()

		actual, ok := response.(*testpb.Reply)
		require.True(t, ok)
		assert.True(t, proto.Equal(expected, actual))

		t.Cleanup(func() {
			assert.NoError(t, actorSystem.Stop(ctx))
		})
	})
	t.Run("With dead Sender", func(t *testing.T) {
		ctx := context.Background()
		actorSystem, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := actorSystem.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		receiver, err := actorSystem.Spawn(ctx, "receiver", NewMockActor())
		assert.NoError(t, err)
		assert.NotNil(t, receiver)

		pause.For(time.Second)

		sender, err := actorSystem.Spawn(ctx, "sender", NewMockActor())
		assert.NoError(t, err)
		assert.NotNil(t, sender)

		pause.For(time.Second)
		err = actorSystem.Kill(ctx, sender.Name())
		require.NoError(t, err)

		response, err := sender.SendSync(ctx, receiver.Name(), new(testpb.TestReply), replyTimeout)
		require.Error(t, err)
		require.Nil(t, response)
		assert.ErrorIs(t, err, errors.ErrDead)

		t.Cleanup(func() {
			assert.NoError(t, actorSystem.Stop(ctx))
		})
	})
	t.Run("With cluster enabled", func(t *testing.T) {
		// create a context
		ctx := context.TODO()
		// start the NATS server
		srv := startNatsServer(t)

		// create and start system cluster
		node1, sd1 := startNATsSystem(t, srv.Addr().String())
		require.NotNil(t, node1)
		require.NotNil(t, sd1)

		// create and start system cluster
		node2, sd2 := startNATsSystem(t, srv.Addr().String())
		require.NotNil(t, node2)
		require.NotNil(t, sd2)

		// create an actor on node1
		receiver, err := node1.Spawn(ctx, "receiver", NewMockActor())
		assert.NoError(t, err)
		assert.NotNil(t, receiver)
		pause.For(time.Second)

		sender, err := node2.Spawn(ctx, "sender", NewMockActor())
		assert.NoError(t, err)
		assert.NotNil(t, sender)

		pause.For(time.Second)

		response, err := sender.SendSync(ctx, receiver.Name(), new(testpb.TestReply), replyTimeout)
		require.NoError(t, err)
		require.NotNil(t, response)
		expected := testpb.Reply_builder{Content: "received message"}.Build()
		actual, ok := response.(*testpb.Reply)
		require.True(t, ok)
		assert.True(t, proto.Equal(expected, actual))

		t.Cleanup(func() {
			assert.NoError(t, node1.Stop(ctx))
			assert.NoError(t, node2.Stop(ctx))
			assert.NoError(t, sd2.Close())
			assert.NoError(t, sd1.Close())
			srv.Shutdown()
		})
	})
	t.Run("With cluster enabled and Actor not found", func(t *testing.T) {
		// create a context
		ctx := context.TODO()
		// start the NATS server
		srv := startNatsServer(t)

		// create and start system cluster
		node1, sd1 := startNATsSystem(t, srv.Addr().String())
		require.NotNil(t, node1)
		require.NotNil(t, sd1)

		// create and start system cluster
		node2, sd2 := startNATsSystem(t, srv.Addr().String())
		require.NotNil(t, node2)
		require.NotNil(t, sd2)

		sender, err := node2.Spawn(ctx, "sender", NewMockActor())
		assert.NoError(t, err)
		assert.NotNil(t, sender)

		pause.For(time.Second)

		response, err := sender.SendSync(ctx, "receiver", new(testpb.TestReply), time.Minute)
		require.Nil(t, response)
		require.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrActorNotFound)

		t.Cleanup(func() {
			assert.NoError(t, node1.Stop(ctx))
			assert.NoError(t, node2.Stop(ctx))
			assert.NoError(t, sd2.Close())
			assert.NoError(t, sd1.Close())
			srv.Shutdown()
		})
	})
}

func TestStopChild(t *testing.T) {
	t.Run("With Stop failure", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		parent, err := actorSystem.Spawn(ctx, "parent", NewMockSupervisor())
		require.NoError(t, err)
		require.NotNil(t, parent)

		// create the child actor
		child, err := parent.SpawnChild(ctx, "SpawnChild", new(MockPostStopFailingActor))
		require.NoError(t, err)
		require.NotNil(t, child)
		require.Len(t, parent.Children(), 1)
		// stop the child actor
		require.Error(t, parent.Stop(ctx, child))

		//stop the actor
		err = parent.Shutdown(ctx)
		assert.NoError(t, err)
		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
}

func TestNewPID(t *testing.T) {
	t.Run("With actor path not defined", func(t *testing.T) {
		ctx := context.Background()
		pid, err := newPID(ctx, nil, NewMockActor(), &pidSettings{initMaxRetries: 1})

		require.Error(t, err)
		assert.Nil(t, pid)
	})
	t.Run("With metrics registration error", func(t *testing.T) {
		ctx := context.Background()

		t.Cleanup(func() { otel.SetMeterProvider(noopmetric.NewMeterProvider()) })

		errRegister := assert.AnError
		baseProvider := noopmetric.NewMeterProvider()
		otel.SetMeterProvider(&MockMeterProvider{
			MeterProvider: baseProvider,
			meter: &MockNthCallbackFailingMeter{
				Meter:  baseProvider.Meter("test"),
				failOn: 2,
				err:    errRegister,
			},
		})

		sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger), WithMetrics())
		require.NoError(t, err)

		// the aggregated per-actor callback is the second registration made at
		// system start; its failure surfaces there, not from newPID.
		err = sys.Start(ctx)
		require.Error(t, err)
		require.ErrorIs(t, err, errRegister)
	})
	t.Run("With metric instrument creation error", func(t *testing.T) {
		ctx := context.Background()

		t.Cleanup(func() { otel.SetMeterProvider(noopmetric.NewMeterProvider()) })

		errInstrument := assert.AnError
		baseProvider := noopmetric.NewMeterProvider()
		otel.SetMeterProvider(&MockMeterProvider{
			MeterProvider: baseProvider,
			meter: MockInstrumentFailingMeter{
				Meter: baseProvider.Meter("test"),
				failures: map[string]error{
					"actor.children.count": errInstrument,
				},
			},
		})

		// actor instruments are created once at system start; the failure
		// surfaces there.
		sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger), WithMetrics())
		require.NoError(t, err)

		err = sys.Start(ctx)
		require.Error(t, err)
		require.ErrorContains(t, err, fmt.Sprintf("failed to create childrenCount instrument, %v", errInstrument))

		// newPID no longer creates instruments, so construction succeeds under
		// the same failing meter and only caches the attribute set.
		actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)

		addr := address.New("actor", actorSystem.Name(), "127.0.0.1", 0)
		settings := &pidSettings{actorSystem: actorSystem, metricProvider: metric.NewProvider(), initMaxRetries: 1}
		pid, err := newPID(ctx, addr, NewMockActor(), settings, asSystemActor())

		require.NoError(t, err)
		require.NotNil(t, pid)
		require.Len(t, pid.observeOptions(), 4)
	})
	t.Run("With RegisterMetrics callback", func(t *testing.T) {
		ctx := context.Background()

		prevProvider := otel.GetMeterProvider()
		meterProvider := NewMockManualMeterProvider()
		otel.SetMeterProvider(meterProvider)
		t.Cleanup(func() { otel.SetMeterProvider(prevProvider) })

		sys, err := NewActorSystem("testSys",
			WithLogger(log.DiscardLogger),
			WithMetrics())
		require.NoError(t, err)
		require.NotNil(t, sys)

		require.NoError(t, sys.Start(ctx))
		t.Cleanup(func() { require.NoError(t, sys.Stop(ctx)) })

		pid, err := sys.Spawn(ctx, "metrics-actor", NewMockActor())
		require.NoError(t, err)
		require.NotNil(t, pid)

		manual, ok := meterProvider.meter.(*MockManualMeter)
		require.True(t, ok)
		require.NotEmpty(t, manual.callbacks)

		observer := &MockManualObserver{}
		for _, cb := range manual.callbacks {
			require.NoError(t, cb(ctx, observer))
		}
		require.NotEmpty(t, observer.records)
	})
	t.Run("With the callbacks unregistered on Stop", func(t *testing.T) {
		ctx := context.Background()

		prevProvider := otel.GetMeterProvider()
		meterProvider := NewMockManualMeterProvider()
		otel.SetMeterProvider(meterProvider)
		t.Cleanup(func() { otel.SetMeterProvider(prevProvider) })

		sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger), WithMetrics())
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))

		manual, ok := meterProvider.meter.(*MockManualMeter)
		require.True(t, ok)
		registered := len(manual.callbacks)
		require.NotZero(t, registered)

		// a stopped system is observed no more, and a system started again
		// registers its callbacks once
		require.NoError(t, sys.Stop(ctx))
		require.Equal(t, registered, manual.unregistered)

		require.NoError(t, sys.Start(ctx))
		require.Equal(t, registered, len(manual.callbacks)-manual.unregistered)
		require.NoError(t, sys.Stop(ctx))
	})

	t.Run("With stopped actor removed from metrics scrapes", func(t *testing.T) {
		ctx := context.Background()

		prevProvider := otel.GetMeterProvider()
		meterProvider := NewMockRecordingMeterProvider()
		otel.SetMeterProvider(meterProvider)
		t.Cleanup(func() { otel.SetMeterProvider(prevProvider) })

		sys, err := NewActorSystem("testSys",
			WithLogger(log.DiscardLogger),
			WithMetrics())
		require.NoError(t, err)
		require.NotNil(t, sys)

		require.NoError(t, sys.Start(ctx))
		t.Cleanup(func() { require.NoError(t, sys.Stop(ctx)) })

		pid, err := sys.Spawn(ctx, "metrics-actor", NewMockActor())
		require.NoError(t, err)
		require.NotNil(t, pid)

		// a metrics-enabled non-cluster system registers the system-level, the
		// per-actor and the scheduler callbacks
		recording := meterProvider.meter
		require.Len(t, recording.callbacks, 3)

		observer := &MockAttrObserver{}
		for _, cb := range recording.callbacks {
			require.NoError(t, cb(ctx, observer))
		}
		require.Contains(t, actorNamesFromRecords(observer.records), "metrics-actor")

		require.NoError(t, pid.Shutdown(ctx))
		pause.For(time.Second)

		// the aggregated callback stops observing the actor once the death
		// watch removes it from the tree; no per-actor registration exists, so
		// nothing needs unregistering on shutdown.
		observer = &MockAttrObserver{}
		for _, cb := range recording.callbacks {
			require.NoError(t, cb(ctx, observer))
		}
		require.NotContains(t, actorNamesFromRecords(observer.records), "metrics-actor")
	})
}

func TestLogger(t *testing.T) {
	buffer := new(bytes.Buffer)

	pid := &PID{actorSystem: &actorSystem{logger: log.NewZap(log.InfoLevel, buffer)}}

	pid.getLogger().Info("test debug")
	actual, err := extractMessage(buffer.Bytes())
	require.NoError(t, err)

	expected := "test debug"
	require.Equal(t, expected, actual)

	t.Cleanup(func() {
		// reset the buffer
		buffer.Reset()
	})
}

func TestDeadletterCountMetric(t *testing.T) {
	ctx := context.TODO()
	sys, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

	// start the actor system
	err := sys.Start(ctx)
	assert.NoError(t, err)

	// wait for complete start
	pause.For(time.Second)

	// create the black hole actor
	actor := &MockUnhandledActor{}
	actorName := "actorName"
	actorRef, err := sys.Spawn(ctx, actorName, actor)
	assert.NoError(t, err)
	assert.NotNil(t, actorRef)

	// wait a while
	pause.For(time.Second)

	// every message sent to the actor will result in deadletter
	for range 5 {
		require.NoError(t, Tell(ctx, actorRef, new(testpb.TestSend)))
	}

	pause.For(time.Second)

	metric := actorRef.Metric(ctx)
	require.NotNil(t, metric)

	require.EqualValues(t, 5, metric.DeadlettersCount())

	err = sys.Stop(ctx)
	assert.NoError(t, err)
}

func TestDeadletterCountNoPanicWhenAskFails(t *testing.T) {
	ctx := context.TODO()
	sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)

	require.NoError(t, sys.Start(ctx))

	pause.For(time.Second)

	actorRef, err := sys.Spawn(ctx, "actorName", NewMockActor())
	require.NoError(t, err)
	require.NotNil(t, actorRef)

	// the deadletter actor is still running, but a cancelled context makes the
	// internal Ask return (nil, err). The count must be reported as 0 instead
	// of panicking on a type assertion against a nil reply (see issue #1189).
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	require.NotPanics(t, func() {
		require.EqualValues(t, 0, actorRef.getDeadlettersCount(cancelledCtx))
	})

	// an unexpected reply type from the deadletter actor must also report 0
	// rather than panicking on the type assertion.
	wrongResponder, err := sys.Spawn(ctx, "wrongResponder", &MockMismatchedReplyActor{})
	require.NoError(t, err)

	system, ok := sys.(*actorSystem)
	require.True(t, ok)
	system.locker.Lock()
	system.deadletter = wrongResponder
	system.locker.Unlock()

	require.NotPanics(t, func() {
		require.EqualValues(t, 0, actorRef.getDeadlettersCount(ctx))
	})

	// once the deadletter actor is no longer running the count is reported as 0.
	require.NoError(t, wrongResponder.Shutdown(ctx))
	require.EqualValues(t, 0, actorRef.getDeadlettersCount(ctx))

	require.NoError(t, sys.Stop(ctx))
}

func TestWatch(t *testing.T) {
	ctx := context.TODO()
	host := "127.0.0.1"
	ports := dynaport.Get(1)

	actorSystem, err := NewActorSystem("testSys",
		WithRemote(remote.NewConfig(host, ports[0])),
		WithLogger(log.DiscardLogger))

	require.NoError(t, err)
	require.NotNil(t, actorSystem)

	require.NoError(t, actorSystem.Start(ctx))

	pause.For(time.Second)

	// create the actor ref
	pid, err := actorSystem.Spawn(ctx, "actor", NewMockActor())
	require.NoError(t, err)
	require.NotNil(t, pid)
	require.True(t, pid.IsRunning())

	// create another actor ref
	pid2, err := actorSystem.Spawn(ctx, "actor2", NewMockActor())
	require.NoError(t, err)
	require.NotNil(t, pid2)
	require.True(t, pid2.IsRunning())

	// let pid watch pid2
	pid.Watch(pid2)
	pnode, ok := pid2.ActorSystem().tree().node(pid2.ID())
	require.True(t, ok)

	found := false
	for _, watcher := range pnode.watchers {
		if watcher.Equals(pid) {
			found = true
			break
		}
	}

	require.True(t, found)
	pause.For(time.Second)
	assert.NoError(t, actorSystem.Stop(ctx))
}

func TestWatchUnWatchRemote(t *testing.T) {
	ctx := context.TODO()
	host := "127.0.0.1"
	ports := dynaport.Get(1)

	actorSystem, err := NewActorSystem("testSys",
		WithRemote(remote.NewConfig(host, ports[0])),
		WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))
	t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

	pause.For(time.Second)

	pid, err := actorSystem.Spawn(ctx, "watcher", NewMockActor())
	require.NoError(t, err)

	remoteCidAddr := address.New("remoteCid", "remoteSys", "10.0.0.1", 9000)

	t.Run("nil cid is a no-op", func(t *testing.T) {
		require.NotPanics(t, func() { pid.Watch(nil) })
		require.NotPanics(t, func() { pid.UnWatch(nil) })
	})

	t.Run("remote watcher self is a no-op", func(t *testing.T) {
		remotingMock := mocksremote.NewClient(t)
		remoteSelf := newRemotePID(address.New("self", "remoteSys", "10.0.0.2", 9000), remotingMock)
		// No EXPECT — any RPC would fail mock expectations.
		remoteSelf.Watch(pid)
		remoteSelf.UnWatch(pid)
	})

	t.Run("remote cid with nil remoting skips registration", func(t *testing.T) {
		cid := newRemotePID(remoteCidAddr, nil)
		pid.Watch(cid)
		require.Empty(t, actorSystem.getRemoteWatchRegistry().watcheesFor(pid.ID()))
	})

	t.Run("RemoteWatch failure does not record locally", func(t *testing.T) {
		remotingMock := mocksremote.NewClient(t)
		remotingMock.EXPECT().
			RemoteWatch(mock.Anything, remoteCidAddr.Host(), remoteCidAddr.Port(), remoteCidAddr.Name(), mock.Anything).
			Return(assert.AnError).Once()

		cid := newRemotePID(remoteCidAddr, remotingMock)
		pid.Watch(cid)

		require.Empty(t, actorSystem.getRemoteWatchRegistry().watcheesFor(pid.ID()))
		remotingMock.AssertExpectations(t)
	})

	t.Run("RemoteWatch success records the watchee then UnWatch clears it", func(t *testing.T) {
		remotingMock := mocksremote.NewClient(t)
		remotingMock.EXPECT().
			RemoteWatch(mock.Anything, remoteCidAddr.Host(), remoteCidAddr.Port(), remoteCidAddr.Name(), mock.Anything).
			Return(nil).Once()
		remotingMock.EXPECT().
			RemoteUnWatch(mock.Anything, remoteCidAddr.Host(), remoteCidAddr.Port(), remoteCidAddr.Name(), mock.Anything).
			Return(nil).Once()

		cid := newRemotePID(remoteCidAddr, remotingMock)

		pid.Watch(cid)
		watchees := actorSystem.getRemoteWatchRegistry().watcheesFor(pid.ID())
		require.Len(t, watchees, 1)
		require.Equal(t, remoteCidAddr.String(), watchees[0].String())

		pid.UnWatch(cid)
		require.Empty(t, actorSystem.getRemoteWatchRegistry().watcheesFor(pid.ID()))
		remotingMock.AssertExpectations(t)
	})

	t.Run("UnWatch tolerates RemoteUnWatch failure and still clears local state", func(t *testing.T) {
		remotingMock := mocksremote.NewClient(t)
		remotingMock.EXPECT().
			RemoteWatch(mock.Anything, remoteCidAddr.Host(), remoteCidAddr.Port(), remoteCidAddr.Name(), mock.Anything).
			Return(nil).Once()
		remotingMock.EXPECT().
			RemoteUnWatch(mock.Anything, remoteCidAddr.Host(), remoteCidAddr.Port(), remoteCidAddr.Name(), mock.Anything).
			Return(assert.AnError).Once()

		cid := newRemotePID(remoteCidAddr, remotingMock)

		pid.Watch(cid)
		require.Len(t, actorSystem.getRemoteWatchRegistry().watcheesFor(pid.ID()), 1)

		pid.UnWatch(cid)
		require.Empty(t, actorSystem.getRemoteWatchRegistry().watcheesFor(pid.ID()))
		remotingMock.AssertExpectations(t)
	})
}

func TestFreeWatchersRemotePass(t *testing.T) {
	ctx := context.TODO()
	host := "127.0.0.1"
	ports := dynaport.Get(1)

	actorSystem, err := NewActorSystem("testSys",
		WithRemote(remote.NewConfig(host, ports[0])),
		WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))
	t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

	pause.For(time.Second)

	pid, err := actorSystem.Spawn(ctx, "watchee", NewMockActor())
	require.NoError(t, err)

	remoteWatcherAddr := address.New("remoteWatcher", "remoteSys", "10.0.0.1", 9000)
	actorSystem.getRemoteWatchRegistry().addWatcher(pid.ID(), remoteWatcherAddr)

	remotingMock := mocksremote.NewClient(t)
	remotingMock.EXPECT().
		RemoteTell(mock.Anything, pid.getAddress(), remoteWatcherAddr, mock.AnythingOfType("*actor.Terminated")).
		Return(nil).Once()

	pid.fieldsLocker.Lock()
	pid.remoting = remotingMock
	pid.fieldsLocker.Unlock()

	pid.freeWatchers(ctx, actorSystem.tree().watchers(pid))

	remotingMock.AssertExpectations(t)
}

func TestFreeWatchersRemoteTellFailureIsLogged(t *testing.T) {
	ctx := context.TODO()
	host := "127.0.0.1"
	ports := dynaport.Get(1)

	actorSystem, err := NewActorSystem("testSys",
		WithRemote(remote.NewConfig(host, ports[0])),
		WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))
	t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

	pause.For(time.Second)

	pid, err := actorSystem.Spawn(ctx, "watchee", NewMockActor())
	require.NoError(t, err)

	remoteWatcherAddr := address.New("remoteWatcher", "remoteSys", "10.0.0.1", 9000)
	actorSystem.getRemoteWatchRegistry().addWatcher(pid.ID(), remoteWatcherAddr)

	remotingMock := mocksremote.NewClient(t)
	remotingMock.EXPECT().
		RemoteTell(mock.Anything, pid.getAddress(), remoteWatcherAddr, mock.AnythingOfType("*actor.Terminated")).
		Return(assert.AnError).Once()

	pid.fieldsLocker.Lock()
	pid.remoting = remotingMock
	pid.fieldsLocker.Unlock()

	require.NotPanics(t, func() { pid.freeWatchers(ctx, actorSystem.tree().watchers(pid)) })
	remotingMock.AssertExpectations(t)
}

func TestFreeWatcheesRemotePass(t *testing.T) {
	ctx := context.TODO()
	host := "127.0.0.1"
	ports := dynaport.Get(1)

	actorSystem, err := NewActorSystem("testSys",
		WithRemote(remote.NewConfig(host, ports[0])),
		WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))
	t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

	pause.For(time.Second)

	pid, err := actorSystem.Spawn(ctx, "watcher", NewMockActor())
	require.NoError(t, err)

	remoteWatcheeAddr := address.New("remoteWatchee", "remoteSys", "10.0.0.1", 9000)
	actorSystem.getRemoteWatchRegistry().addWatchee(pid.ID(), remoteWatcheeAddr)

	// Pre-populate a remote watcher entry too so dropPID has work to do on both
	// sides; we verify it is cleared.
	remoteWatcherAddr := address.New("remoteWatcher", "remoteSys", "10.0.0.2", 9000)
	actorSystem.getRemoteWatchRegistry().addWatcher(pid.ID(), remoteWatcherAddr)

	remotingMock := mocksremote.NewClient(t)
	remotingMock.EXPECT().
		RemoteUnWatch(mock.Anything, remoteWatcheeAddr.Host(), remoteWatcheeAddr.Port(), remoteWatcheeAddr.Name(), pid.getAddress()).
		Return(nil).Once()

	pid.fieldsLocker.Lock()
	pid.remoting = remotingMock
	pid.fieldsLocker.Unlock()

	require.NoError(t, pid.freeWatchees(ctx))

	// the remote watchers are kept until freeWatchers has told them; the
	// registry is cleared once it has
	require.Empty(t, actorSystem.getRemoteWatchRegistry().watcheesFor(pid.ID()))
	require.Len(t, actorSystem.getRemoteWatchRegistry().watchersFor(pid.ID()), 1)
	remotingMock.AssertExpectations(t)

	remotingMock.EXPECT().
		RemoteTell(mock.Anything, pid.getAddress(), remoteWatcherAddr, mock.AnythingOfType("*actor.Terminated")).
		Return(nil).Once()
	pid.freeWatchers(ctx, nil)
	require.Empty(t, actorSystem.getRemoteWatchRegistry().watchersFor(pid.ID()))
	remotingMock.AssertExpectations(t)
}

func TestFreeWatcheesRemoteUnWatchFailureIsLogged(t *testing.T) {
	ctx := context.TODO()
	host := "127.0.0.1"
	ports := dynaport.Get(1)

	actorSystem, err := NewActorSystem("testSys",
		WithRemote(remote.NewConfig(host, ports[0])),
		WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))
	t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

	pause.For(time.Second)

	pid, err := actorSystem.Spawn(ctx, "watcher", NewMockActor())
	require.NoError(t, err)

	remoteWatcheeAddr := address.New("remoteWatchee", "remoteSys", "10.0.0.1", 9000)
	actorSystem.getRemoteWatchRegistry().addWatchee(pid.ID(), remoteWatcheeAddr)

	remotingMock := mocksremote.NewClient(t)
	remotingMock.EXPECT().
		RemoteUnWatch(mock.Anything, remoteWatcheeAddr.Host(), remoteWatcheeAddr.Port(), remoteWatcheeAddr.Name(), pid.getAddress()).
		Return(assert.AnError).Once()

	pid.fieldsLocker.Lock()
	pid.remoting = remotingMock
	pid.fieldsLocker.Unlock()

	require.NoError(t, pid.freeWatchees(ctx))
	require.Empty(t, actorSystem.getRemoteWatchRegistry().watcheesFor(pid.ID()))
	remotingMock.AssertExpectations(t)
}

func TestUnWatchWithInexistentNode(t *testing.T) {
	ctx := context.TODO()
	host := "127.0.0.1"
	ports := dynaport.Get(1)

	actorSystem, err := NewActorSystem("testSys",
		WithRemote(remote.NewConfig(host, ports[0])),
		WithLogger(log.DiscardLogger))

	require.NoError(t, err)
	require.NotNil(t, actorSystem)

	require.NoError(t, actorSystem.Start(ctx))

	pause.For(time.Second)

	// create the actor ref
	pid, err := actorSystem.Spawn(ctx, "actor", NewMockActor())
	require.NoError(t, err)
	require.NotNil(t, pid)
	require.True(t, pid.IsRunning())

	childPath := address.New("child", "sys", "127.0.0.1", ports[0])
	cid, err := newPID(ctx, childPath, NewMockSupervisor(), &pidSettings{actorSystem: actorSystem, initMaxRetries: 1})
	require.NoError(t, err)
	require.NotNil(t, cid)
	// this node does not exist in the actors tree
	pnode, ok := pid.ActorSystem().tree().node(cid.ID())
	require.False(t, ok)
	require.Nil(t, pnode)

	// this call will result in no-op
	cid.UnWatch(pid)

	pause.For(time.Second)
	require.NoError(t, cid.Shutdown(ctx))
	require.NoError(t, actorSystem.Stop(ctx))
}

func TestParentWithInexistenceNodeReturnsNil(t *testing.T) {
	ctx := context.TODO()
	host := "127.0.0.1"
	ports := dynaport.Get(1)

	actorSystem, err := NewActorSystem("testSys",
		WithRemote(remote.NewConfig(host, ports[0])),
		WithLogger(log.DiscardLogger))

	require.NoError(t, err)
	require.NotNil(t, actorSystem)

	require.NoError(t, actorSystem.Start(ctx))

	pause.For(time.Second)

	childPath := address.New("child", "sys", "127.0.0.1", ports[0])
	cid, err := newPID(ctx, childPath, NewMockSupervisor(), &pidSettings{actorSystem: actorSystem, initMaxRetries: 1})
	require.NoError(t, err)
	require.NotNil(t, cid)
	parent := cid.Parent()
	require.Nil(t, parent)
	require.NoError(t, cid.Shutdown(ctx))
	require.NoError(t, actorSystem.Stop(ctx))
}

func TestReinstate(t *testing.T) {
	t.Run("When PID is not started", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the actor ref
		pid, err := actorSystem.Spawn(ctx, "actor", NewMockActor())
		require.NoError(t, err)
		require.NotNil(t, pid)
		require.True(t, pid.IsRunning())

		// create another actor ref
		pid2, err := actorSystem.Spawn(ctx, "actor2", NewMockActor())
		require.NoError(t, err)
		require.NotNil(t, pid2)
		require.True(t, pid2.IsRunning())

		// let us stop both actors
		require.NoError(t, pid.Shutdown(ctx))
		require.NoError(t, pid2.Shutdown(ctx))

		pause.For(time.Second)

		// let us reinstate the actor pid2
		err = pid.Reinstate(pid2)
		require.Error(t, err)
		require.ErrorIs(t, err, errors.ErrDead)

		pause.For(time.Second)
		require.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("When actor is not defined", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the actor ref
		pid, err := actorSystem.Spawn(ctx, "actor", NewMockActor())
		require.NoError(t, err)
		require.NotNil(t, pid)
		require.True(t, pid.IsRunning())

		pause.For(time.Second)
		noSender := actorSystem.NoSender()
		err = pid.Reinstate(noSender)
		require.Error(t, err)
		require.ErrorIs(t, err, errors.ErrUndefinedActor)

		pause.For(time.Second)
		require.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("When actor not found", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the actor ref
		pid, err := actorSystem.Spawn(ctx, "actor", NewMockActor())
		require.NoError(t, err)
		require.NotNil(t, pid)
		require.True(t, pid.IsRunning())

		// create another actor ref
		pid2, err := actorSystem.Spawn(ctx, "actor2", NewMockActor())
		require.NoError(t, err)
		require.NotNil(t, pid2)
		require.True(t, pid2.IsRunning())

		require.NoError(t, pid2.Shutdown(ctx))

		pause.For(time.Second)

		// let us reinstate the actor pid2
		err = pid.Reinstate(pid2)
		require.Error(t, err)

		pause.For(time.Second)
		require.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("When PID is already running", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the actor ref
		pid, err := actorSystem.Spawn(ctx, "actor", NewMockActor())
		require.NoError(t, err)
		require.NotNil(t, pid)
		require.True(t, pid.IsRunning())

		// create another actor ref
		pid2, err := actorSystem.Spawn(ctx, "actor2", NewMockActor())
		require.NoError(t, err)
		require.NotNil(t, pid2)
		require.True(t, pid2.IsRunning())

		// let us reinstate the actor pid2
		err = pid.Reinstate(pid2)
		require.NoError(t, err)

		pause.For(time.Second)
		require.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("When remote caller without remoting returns ErrRemotingDisabled", func(t *testing.T) {
		host, port, name := "10.0.0.1", 8080, "remote-actor"
		addr := address.New(name, "remoteSystem", host, port)
		remotingMock := mocksremote.NewClient(t)
		remotingMock.EXPECT().RemoteReinstate(mock.Anything, host, port, name).Return(errors.ErrRemotingDisabled).Maybe()
		remotePID := newRemotePID(addr, remotingMock)
		other := newRemotePID(addr, remotingMock)
		err := remotePID.Reinstate(other)
		require.ErrorIs(t, err, errors.ErrRemotingDisabled)
	})
	t.Run("When remote caller with remoting delegates to RemoteReinstate", func(t *testing.T) {
		host, port, name := "10.0.0.1", 8080, "remote-actor"
		addr := address.New(name, "remoteSystem", host, port)
		remotingMock := mocksremote.NewClient(t)
		remotingMock.EXPECT().RemoteReinstate(mock.Anything, host, port, name).Return(nil).Once()

		remoteCaller := newRemotePID(addr, remotingMock)
		remoteTarget := newRemotePID(addr, remotingMock)
		err := remoteCaller.Reinstate(remoteTarget)
		require.NoError(t, err)
		remotingMock.AssertExpectations(t)
	})
	t.Run("When remote caller with nil cid returns ErrUndefinedActor", func(t *testing.T) {
		host, port, name := "10.0.0.1", 8080, "remote-actor"
		addr := address.New(name, "remoteSystem", host, port)
		remotingMock := mocksremote.NewClient(t)
		remoteCaller := newRemotePID(addr, remotingMock)
		err := remoteCaller.Reinstate(nil)
		require.Error(t, err)
		require.ErrorIs(t, err, errors.ErrUndefinedActor)
	})
	t.Run("When a child shares its name with a child of another parent", func(t *testing.T) {
		ctx := context.TODO()
		actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		p1, err := actorSystem.Spawn(ctx, "p1", NewMockSupervisor())
		require.NoError(t, err)
		p2, err := actorSystem.Spawn(ctx, "p2", NewMockSupervisor())
		require.NoError(t, err)

		firstKid, err := p1.SpawnChild(ctx, "kid", NewMockSupervised())
		require.NoError(t, err)
		// spawned last, so the bare name kid resolves to it and not to firstKid
		_, err = p2.SpawnChild(ctx, "kid", NewMockSupervised())
		require.NoError(t, err)

		// the reinstated child is resolved by its qualified name, p1/kid
		require.NoError(t, p1.Reinstate(firstKid))

		require.NoError(t, actorSystem.Stop(ctx))
	})
}

func TestReinstateAvoidsPassivationRace(t *testing.T) {
	ctx := context.Background()

	// tryPassivation logs this line just before it waits for the stop lock
	logger := NewMockSignalLogger("passivation mode triggered")
	actorSystem, err := NewActorSystem("reinstate-passivation-race", WithLogger(logger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))
	t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

	postStopCounter := atomic.Int32{}
	passiveAfter := 20 * time.Millisecond

	pid, err := actorSystem.Spawn(
		ctx,
		"reinstate-passivation-race-actor",
		&MockReinstateRaceActor{postStopCount: &postStopCounter},
		WithPassivationStrategy(passivation.NewLongLivedStrategy()),
	)
	require.NoError(t, err)
	require.NotNil(t, pid)
	t.Cleanup(func() { _ = pid.Shutdown(ctx) })
	require.Equal(t, int32(0), postStopCounter.Load(), "actor should not have stopped before test begins")

	// Swap to a short time-based strategy under lock so only the manual passivation
	// loop we trigger below uses it.
	pid.fieldsLocker.Lock()
	pid.passivationStrategy = passivation.NewTimeBasedStrategy(passiveAfter)
	pid.msgCountPassivation.Store(false)
	pid.fieldsLocker.Unlock()

	pid.latestReceiveTimeNano.Store(time.Now().Add(-time.Minute).UnixNano())
	pid.setState(passivationSkipNextState, false)
	pid.setState(passivatingState, false)
	pid.setState(suspendedState, false)
	pid.setState(runningState, true)

	pid.stopLocker.Lock()
	locked := true
	defer func() {
		if locked {
			pid.stopLocker.Unlock()
		}
	}()

	done := make(chan struct{})
	var passivated atomic.Bool
	go func() {
		defer close(done)
		passivated.Store(pid.tryPassivation("test-passivation"))
	}()

	select {
	case <-logger.hit:
	case <-time.After(time.Second):
		t.Fatal("passivation attempt never reached the stop lock")
	}

	// Simulate a reinstate arriving after the initial skip check but before doStop executes.
	pid.setState(suspendedState, true)
	pid.doReinstate()
	require.True(t, pid.isStateSet(passivationSkipNextState), "reinstate should set skip flag")

	pid.stopLocker.Unlock()
	locked = false

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("passivation attempt did not exit")
	}

	require.Equal(t, int32(0), postStopCounter.Load())
	require.False(t, passivated.Load(), "passivation should be skipped due to reinstate")
	require.True(t, pid.IsRunning())
}

func TestPIDTryPassivationSkipsWhenSystemStopping(t *testing.T) {
	pid := newPassivationPID(t, "system-stopping", passivation.NewTimeBasedStrategy(time.Second))

	sys := &actorSystem{}
	sys.shuttingDown.Store(true)

	pid.fieldsLocker.Lock()
	pid.actorSystem = sys
	pid.fieldsLocker.Unlock()

	require.False(t, pid.tryPassivation("system stopping"))
}

func TestPIDTryPassivationSkipsWhenSkipFlagSet(t *testing.T) {
	pid := newPassivationPID(t, "skip-flag", passivation.NewTimeBasedStrategy(time.Second))
	pid.setState(passivationSkipNextState, true)

	require.True(t, pid.isStateSet(passivationSkipNextState))
	require.False(t, pid.tryPassivation("skip"))
	require.False(t, pid.isStateSet(passivationSkipNextState))
}

func TestPIDTryPassivationSkipsWhenStoppingFlagRaised(t *testing.T) {
	pid := newPassivationPID(t, "stopping-flag", passivation.NewTimeBasedStrategy(time.Second))
	pid.setState(stoppingState, true)

	require.False(t, pid.tryPassivation("already stopping"))
}

func TestPIDDoReceiveDuringShutdown(t *testing.T) {
	t.Run("With user message rejected during shutdown", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		sys, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NotNil(t, sys)

		require.NoError(t, sys.Start(ctx))
		defer func() { _ = sys.Stop(ctx) }()

		pause.For(time.Second)

		// Create an actor
		pid, err := sys.Spawn(ctx, "test-actor", NewMockActor())
		require.NoError(t, err)
		require.NotNil(t, pid)

		pause.For(time.Second)

		// Subscribe to deadletter events
		consumer, err := sys.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, consumer)
		defer func() { _ = sys.Unsubscribe(consumer) }()

		// Create a mock actorSystem with shuttingDown set to true
		// Copy all necessary fields from the real system to avoid nil pointer issues
		mockSys := &actorSystem{}
		mockSys.shuttingDown.Store(true)
		mockSys.logger = log.DiscardLogger
		if actualSys, ok := sys.(interface{ getDeadletter() *PID }); ok {
			mockSys.deadletter = actualSys.getDeadletter()
		}
		if actualSys, ok := sys.(interface{ tree() *tree }); ok {
			mockSys.actors = actualSys.tree()
		}
		if actualSys, ok := sys.(interface{ NoSender() *PID }); ok {
			mockSys.noSender.Store(actualSys.NoSender())
		}
		// the PID publishes deadletters through its system's event stream
		mockSys.eventsStream = sys.getEventsStream()
		// Set the mock system on the PID
		pid.fieldsLocker.Lock()
		originalSys := pid.actorSystem
		pid.actorSystem = mockSys
		pid.fieldsLocker.Unlock()

		// Create a user message (non-system message)
		userMessage := new(testpb.TestSend)
		envelope := newTellEnvelope(ctx, sys.NoSender(), userMessage)

		// Attempt to receive user message during shutdown
		pid.doReceive(envelope)

		// Restore original system immediately to avoid issues
		pid.fieldsLocker.Lock()
		pid.actorSystem = originalSys
		pid.fieldsLocker.Unlock()

		// Wait for deadletter to be sent
		pause.For(500 * time.Millisecond)

		// Verify message was sent to deadletter
		var deadletterItems []*Deadletter
		for message := range consumer.Iterator() {
			payload := message.Payload()
			if deadletter, ok := payload.(*Deadletter); ok {
				deadletterItems = append(deadletterItems, deadletter)
				// Check that the deadletter contains our user message
				actual, ok := deadletter.Message().(*testpb.TestSend)
				require.True(t, ok)
				if ok {
					require.NotNil(t, actual)
					require.Equal(t, errors.ErrSystemShuttingDown.Error(), deadletter.Reason())
					break
				}
			}
		}

		require.NotEmpty(t, deadletterItems, "Expected deadletter to receive rejected message")
	})

	t.Run("With system message allowed during shutdown", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		sys, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NotNil(t, sys)

		require.NoError(t, sys.Start(ctx))

		pause.For(time.Second)

		// Create an actor
		pid, err := sys.Spawn(ctx, "test-actor", NewMockActor())
		require.NoError(t, err)
		require.NotNil(t, pid)

		pause.For(time.Second)

		// Simulate system shutdown by marking the real actor system as shutting down.
		// Using the real system avoids data races: shuttingDown is an atomic.Bool,
		// and all system internals (tree, mailbox, etc.) remain fully valid for
		// background goroutines that process the enqueued messages.
		realSys := sys.(*actorSystem)
		realSys.shuttingDown.Store(true)
		defer func() {
			realSys.shuttingDown.Store(false)
			_ = sys.Stop(ctx)
		}()

		// Test various system messages that should be allowed through during shutdown.
		// PoisonPill is excluded because it triggers actor shutdown as a side effect,
		// which would affect subsequent iterations of this loop.
		systemMessages := []any{
			new(commands.Panicking),
			new(PausePassivation),
			new(ResumePassivation),
			new(PostStart),
			new(Terminated),
			new(PanicSignal),
		}

		for _, sysMsg := range systemMessages {
			envelope := newTellEnvelope(ctx, sys.NoSender(), sysMsg)

			// System messages should be allowed through (no panic, no error)
			require.NotPanics(t, func() {
				pid.doReceive(envelope)
			}, "System message %T should be allowed during shutdown", sysMsg)
		}
	})

	t.Run("With no shutdown check when system not shutting down", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		sys, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NotNil(t, sys)

		require.NoError(t, sys.Start(ctx))
		defer func() { _ = sys.Stop(ctx) }()

		pause.For(time.Second)

		// Create an actor
		pid, err := sys.Spawn(ctx, "test-actor", NewMockActor())
		require.NoError(t, err)
		require.NotNil(t, pid)

		pause.For(time.Second)

		// Create a user message
		userMessage := new(testpb.TestSend)
		envelope := newTellEnvelope(ctx, sys.NoSender(), userMessage)

		// User message should be accepted normally
		initialCount := pid.ProcessedCount()
		pid.doReceive(envelope)

		// Wait for message to be processed
		pause.For(500 * time.Millisecond)

		// Verify message was processed (count increased)
		require.Greater(t, pid.ProcessedCount(), initialCount, "User message should be processed when system is not shutting down")
	})
}

func TestReinstateNamed(t *testing.T) {
	t.Run("When PID is not started", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the actor ref
		pid, err := actorSystem.Spawn(ctx, "actor", NewMockActor())
		require.NoError(t, err)
		require.NotNil(t, pid)
		require.True(t, pid.IsRunning())

		// create another actor ref
		pid2, err := actorSystem.Spawn(ctx, "actor2", NewMockActor())
		require.NoError(t, err)
		require.NotNil(t, pid2)
		require.True(t, pid2.IsRunning())

		// let us stop both actors
		require.NoError(t, pid.Shutdown(ctx))
		require.NoError(t, pid2.Shutdown(ctx))

		pause.For(time.Second)

		// let us reinstate the actor pid2
		err = pid.ReinstateNamed(ctx, pid2.Name())
		require.Error(t, err)
		require.ErrorIs(t, err, errors.ErrDead)

		pause.For(time.Second)
		require.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("When actor not found", func(t *testing.T) {
		ctx := context.TODO()
		nodePorts := dynaport.Get(3)
		gossipPort := nodePorts[0]
		clusterPort := nodePorts[1]
		remotingPort := nodePorts[2]

		logger := log.DiscardLogger
		host := "127.0.0.1"

		// define discovered addresses
		addrs := []string{
			net.JoinHostPort(host, strconv.Itoa(gossipPort)),
		}

		// mock the discovery provider
		provider := new(testkit.Provider)
		newActorSystem, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
			WithCluster(
				NewClusterConfig().
					WithKinds(new(MockActor)).
					WithPartitionCount(9).
					WithReplicaCount(1).
					WithPeersPort(clusterPort).
					WithMinimumPeersQuorum(1).
					WithDiscoveryPort(gossipPort).
					WithDiscovery(provider)),
		)
		require.NoError(t, err)

		provider.EXPECT().ID().Return("testDisco")
		provider.EXPECT().Initialize().Return(nil)
		provider.EXPECT().Register().Return(nil)
		provider.EXPECT().Deregister().Return(nil)
		provider.EXPECT().DiscoverPeers().Return(addrs, nil)
		provider.EXPECT().Close().Return(nil)

		// start the actor system
		err = newActorSystem.Start(ctx)
		require.NoError(t, err)

		// wait for the cluster to start
		pause.For(time.Second)

		// create an actor
		ref, err := newActorSystem.Spawn(ctx, "ref0", NewMockActor())
		assert.NoError(t, err)
		assert.NotNil(t, ref)

		pause.For(time.Second)

		ref1, err := newActorSystem.Spawn(ctx, "ref1", NewMockActor(),
			WithPassivationStrategy(passivation.NewTimeBasedStrategy(passivateAfter)))
		assert.NoError(t, err)
		assert.NotNil(t, ref1)

		pause.For(time.Second)

		err = ref.ReinstateNamed(ctx, "ref1")
		require.Error(t, err)
		require.ErrorIs(t, err, errors.ErrActorNotFound)

		// stop the actor after some time
		pause.For(time.Second)
		err = newActorSystem.Stop(ctx)
		assert.NoError(t, err)
		provider.AssertExpectations(t)
	})
	t.Run("When happy path", func(t *testing.T) {
		ctx := context.TODO()
		nodePorts := dynaport.Get(3)
		gossipPort := nodePorts[0]
		clusterPort := nodePorts[1]
		remotingPort := nodePorts[2]

		logger := log.DiscardLogger
		host := "127.0.0.1"

		// define discovered addresses
		addrs := []string{
			net.JoinHostPort(host, strconv.Itoa(gossipPort)),
		}

		// mock the discovery provider
		provider := new(testkit.Provider)
		newActorSystem, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
			WithCluster(
				NewClusterConfig().
					WithKinds(new(MockActor)).
					WithPartitionCount(9).
					WithReplicaCount(1).
					WithPeersPort(clusterPort).
					WithMinimumPeersQuorum(1).
					WithDiscoveryPort(gossipPort).
					WithDiscovery(provider)),
		)
		require.NoError(t, err)

		provider.EXPECT().ID().Return("testDisco")
		provider.EXPECT().Initialize().Return(nil)
		provider.EXPECT().Register().Return(nil)
		provider.EXPECT().Deregister().Return(nil)
		provider.EXPECT().DiscoverPeers().Return(addrs, nil)
		provider.EXPECT().Close().Return(nil)

		// start the actor system
		err = newActorSystem.Start(ctx)
		require.NoError(t, err)

		// wait for the cluster to start
		pause.For(time.Second)

		// create an actor
		ref, err := newActorSystem.Spawn(ctx, "ref0", NewMockActor())
		assert.NoError(t, err)
		assert.NotNil(t, ref)

		pause.For(time.Second)

		ref1, err := newActorSystem.Spawn(ctx, "ref1", NewMockActor())
		assert.NoError(t, err)
		assert.NotNil(t, ref1)

		pause.For(time.Second)

		ref1.suspend("test")
		pause.For(time.Second)

		err = ref.ReinstateNamed(ctx, "ref1")
		require.NoError(t, err)

		pause.For(time.Second)
		// check if the actor is running
		require.True(t, ref1.IsRunning())

		// stop the actor after some time
		pause.For(time.Second)
		err = newActorSystem.Stop(ctx)
		assert.NoError(t, err)
		provider.AssertExpectations(t)
	})
	t.Run("When actor is already running", func(t *testing.T) {
		ctx := context.TODO()
		nodePorts := dynaport.Get(3)
		gossipPort := nodePorts[0]
		clusterPort := nodePorts[1]
		remotingPort := nodePorts[2]

		logger := log.DiscardLogger
		host := "127.0.0.1"

		// define discovered addresses
		addrs := []string{
			net.JoinHostPort(host, strconv.Itoa(gossipPort)),
		}

		// mock the discovery provider
		provider := new(testkit.Provider)
		newActorSystem, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
			WithCluster(
				NewClusterConfig().
					WithKinds(new(MockActor)).
					WithPartitionCount(9).
					WithReplicaCount(1).
					WithPeersPort(clusterPort).
					WithMinimumPeersQuorum(1).
					WithDiscoveryPort(gossipPort).
					WithDiscovery(provider)),
		)
		require.NoError(t, err)

		provider.EXPECT().ID().Return("test")
		provider.EXPECT().Initialize().Return(nil)
		provider.EXPECT().Register().Return(nil)
		provider.EXPECT().Deregister().Return(nil)
		provider.EXPECT().DiscoverPeers().Return(addrs, nil)
		provider.EXPECT().Close().Return(nil)

		// start the actor system
		err = newActorSystem.Start(ctx)
		require.NoError(t, err)

		// wait for the cluster to start
		pause.For(time.Second)

		// create an actor
		ref, err := newActorSystem.Spawn(ctx, "ref0", NewMockActor())
		assert.NoError(t, err)
		assert.NotNil(t, ref)

		pause.For(time.Second)

		ref1, err := newActorSystem.Spawn(ctx, "ref1", NewMockActor())
		assert.NoError(t, err)
		assert.NotNil(t, ref1)

		pause.For(time.Second)

		err = ref.ReinstateNamed(ctx, "ref1")
		require.NoError(t, err)

		pause.For(time.Second)
		// check if the actor is running
		require.True(t, ref1.IsRunning())

		// stop the actor after some time
		pause.For(time.Second)
		err = newActorSystem.Stop(ctx)
		assert.NoError(t, err)
		provider.AssertExpectations(t)
	})
}

func TestPipeToName(t *testing.T) {
	t.Run("With happy path", func(t *testing.T) {
		askTimeout := time.Minute
		// create a context
		ctx := context.TODO()
		// start the NATS server
		srv := startNatsServer(t)

		// create and start a system cluster
		node1, sd1 := startNATsSystem(t, srv.Addr().String())
		require.NotNil(t, node1)
		require.NotNil(t, sd1)

		// create and start a system cluster
		node2, sd2 := startNATsSystem(t, srv.Addr().String())
		require.NotNil(t, node2)
		require.NotNil(t, sd2)

		// create and start a system cluster
		node3, sd3 := startNATsSystem(t, srv.Addr().String())
		require.NotNil(t, node3)
		require.NotNil(t, sd3)

		// create actor1
		pid1, err := node1.Spawn(ctx, "Exchange1", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create actor2
		pid2, err := node3.Spawn(ctx, "Exchange2", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid2)

		pause.For(500 * time.Millisecond)
		// zero message received by both actors
		require.Zero(t, pid1.ProcessedCount()-1)
		require.Zero(t, pid2.ProcessedCount()-1)

		task := func() (any, error) {
			// simulate a long-running task
			pause.For(time.Second)
			return new(testpb.TaskComplete), nil
		}

		err = pid1.PipeToName(ctx, "Exchange2", task)
		require.NoError(t, err)

		var wg sync.WaitGroup
		wg.Go(func() {
			// Wait for some time and during that period send some messages to the actor
			// send three messages while waiting for the future to completed
			_, _ = Ask(ctx, pid1, new(testpb.TestReply), askTimeout)
			_, _ = Ask(ctx, pid1, new(testpb.TestReply), askTimeout)
			_, _ = Ask(ctx, pid1, new(testpb.TestReply), askTimeout)
			pause.For(time.Second)
		})
		wg.Wait()

		pause.For(time.Second)

		require.EqualValues(t, 3, pid1.ProcessedCount()-1)
		require.EqualValues(t, 1, pid2.ProcessedCount()-1)

		pause.For(time.Second)

		require.NoError(t, node1.Stop(ctx))
		require.NoError(t, node3.Stop(ctx))
		require.NoError(t, sd1.Close())
		require.NoError(t, sd3.Close())
		srv.Shutdown()
	})
	t.Run("When actor not found", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create actor1
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create actor2
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid2)

		// shutdown the actor after one second of liveness
		pause.For(time.Second)
		assert.NoError(t, pid2.Shutdown(ctx))

		// wait for the actor to be completely stopped
		pause.For(time.Second)

		task := func() (any, error) {
			// simulate a long-running task
			pause.For(time.Second)
			return new(testpb.TaskComplete), nil
		}

		err = pid1.PipeToName(ctx, "Exchange2", task)
		require.Error(t, err)
		require.ErrorIs(t, err, errors.ErrActorNotFound)

		pause.For(time.Second)
		require.NoError(t, pid1.Shutdown(ctx))
		pause.For(time.Second)
		require.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With undefined task", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create actor1
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create actor2
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid2)

		pause.For(time.Second)

		// zero message received by both actors
		require.Zero(t, pid1.ProcessedCount()-1)
		require.Zero(t, pid2.ProcessedCount()-1)

		err = pid1.PipeToName(ctx, "Exchange2", nil)
		require.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrUndefinedTask)

		pause.For(time.Second)
		assert.NoError(t, pid1.Shutdown(ctx))
		assert.NoError(t, pid2.Shutdown(ctx))
		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With failed task result in deadletter", func(t *testing.T) {
		askTimeout := time.Minute
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create a deadletter subscriber
		consumer, err := actorSystem.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, consumer)

		// create actor1
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create actor2
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid2)

		pause.For(time.Second)

		// zero message received by both actors
		require.Zero(t, pid1.ProcessedCount()-1)
		require.Zero(t, pid2.ProcessedCount()-1)

		task := func() (any, error) {
			// simulate a long-running task
			pause.For(time.Second)
			return nil, assert.AnError
		}

		cancelCtx, cancel := context.WithCancel(ctx)
		err = pid1.PipeToName(cancelCtx, "Exchange2", task)
		require.NoError(t, err)

		var wg sync.WaitGroup
		wg.Go(func() {
			// Wait for some time and during that period send some messages to the actor
			// send three messages while waiting for the future to completed
			_, _ = Ask(ctx, pid1, new(testpb.TestReply), askTimeout)
			_, _ = Ask(ctx, pid1, new(testpb.TestReply), askTimeout)
			_, _ = Ask(ctx, pid1, new(testpb.TestReply), askTimeout)
			pause.For(time.Second)
		})

		cancel()
		wg.Wait()

		pause.For(time.Second)

		require.EqualValues(t, 3, pid1.ProcessedCount()-1)

		// no message piped to the actor
		require.Zero(t, pid2.ProcessedCount()-1)

		var items []*Deadletter
		for message := range consumer.Iterator() {
			payload := message.Payload()
			// only listening to deadletter
			deadletter, ok := payload.(*Deadletter)
			if ok {
				items = append(items, deadletter)
			}
		}

		require.Len(t, items, 1)

		pause.For(time.Second)
		assert.NoError(t, pid1.Shutdown(ctx))
		assert.NoError(t, pid2.Shutdown(ctx))
		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With explicit timeout", func(t *testing.T) {
		// create a context
		ctx := context.TODO()
		// start the NATS server
		srv := startNatsServer(t)

		// create and start a system cluster
		node1, sd1 := startNATsSystem(t, srv.Addr().String())
		require.NotNil(t, node1)
		require.NotNil(t, sd1)

		// create and start a system cluster
		node2, sd2 := startNATsSystem(t, srv.Addr().String())
		require.NotNil(t, node2)
		require.NotNil(t, sd2)

		// create and start a system cluster
		node3, sd3 := startNATsSystem(t, srv.Addr().String())
		require.NotNil(t, node3)
		require.NotNil(t, sd3)

		// create a deadletter subscriber
		consumer, err := node1.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, consumer)

		// create actor1
		pid1, err := node1.Spawn(ctx, "Exchange1", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create actor2
		pid2, err := node2.Spawn(ctx, "Exchange2", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid2)

		pause.For(500 * time.Millisecond)
		// zero message received by both actors
		require.Zero(t, pid1.ProcessedCount()-1)
		require.Zero(t, pid2.ProcessedCount()-1)

		task := func() (any, error) {
			// simulate a long-running task
			pause.For(time.Second)
			return new(testpb.TaskComplete), nil
		}

		err = pid1.PipeToName(ctx, "Exchange2", task, WithTimeout(500*time.Millisecond))
		require.NoError(t, err)
		pause.For(time.Second)

		// no message piped to the actor
		require.Zero(t, pid2.ProcessedCount()-1)

		var items []*Deadletter
		for message := range consumer.Iterator() {
			payload := message.Payload()
			// only listening to deadletter
			deadletter, ok := payload.(*Deadletter)
			if ok {
				items = append(items, deadletter)
			}
		}

		require.Len(t, items, 1)

		pause.For(time.Second)
		require.NoError(t, node1.Stop(ctx))
		require.NoError(t, node3.Stop(ctx))
		require.NoError(t, sd1.Close())
		require.NoError(t, sd3.Close())
		srv.Shutdown()
	})
	t.Run("With successful circuit breaker", func(t *testing.T) {
		// create a context
		ctx := context.TODO()
		// start the NATS server
		srv := startNatsServer(t)

		// create and start a system cluster
		node1, sd1 := startNATsSystem(t, srv.Addr().String())
		require.NotNil(t, node1)
		require.NotNil(t, sd1)

		// create and start a system cluster
		node2, sd2 := startNATsSystem(t, srv.Addr().String())
		require.NotNil(t, node2)
		require.NotNil(t, sd2)

		// create and start a system cluster
		node3, sd3 := startNATsSystem(t, srv.Addr().String())
		require.NotNil(t, node3)
		require.NotNil(t, sd3)

		// create a deadletter subscriber
		consumer, err := node1.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, consumer)

		// create actor1
		pid1, err := node1.Spawn(ctx, "Exchange1", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create actor2
		pid2, err := node2.Spawn(ctx, "Exchange2", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid2)

		pause.For(500 * time.Millisecond)
		// zero message received by both actors
		require.Zero(t, pid1.ProcessedCount()-1)
		require.Zero(t, pid2.ProcessedCount()-1)

		task := func() (any, error) {
			// simulate a long-running task
			pause.For(time.Second)
			return new(testpb.TaskComplete), nil
		}

		cb := breaker.NewCircuitBreaker(
			breaker.WithFailureRate(0.5),
			breaker.WithMinRequests(2),
			breaker.WithOpenTimeout(50*time.Millisecond),
			breaker.WithWindow(100*time.Millisecond, 2),
			breaker.WithHalfOpenMaxCalls(1),
		)

		err = pid1.PipeToName(ctx, "Exchange2", task, WithCircuitBreaker(cb))
		require.NoError(t, err)
		pause.For(time.Second)

		var wg sync.WaitGroup
		wg.Go(func() {
			// Wait for some time and during that period send some messages to the actor
			// send three messages while waiting for the future to completed
			_, _ = Ask(ctx, pid1, new(testpb.TestReply), time.Minute)
			_, _ = Ask(ctx, pid1, new(testpb.TestReply), time.Minute)
			_, _ = Ask(ctx, pid1, new(testpb.TestReply), time.Minute)
			pause.For(time.Second)
		})
		wg.Wait()

		pause.For(time.Second)

		require.EqualValues(t, 3, pid1.ProcessedCount()-1)
		require.EqualValues(t, 1, pid2.ProcessedCount()-1)

		pause.For(time.Second)
		require.NoError(t, node1.Stop(ctx))
		require.NoError(t, node3.Stop(ctx))
		require.NoError(t, sd1.Close())
		require.NoError(t, sd3.Close())
		srv.Shutdown()
	})
	t.Run("With circuit breaker on failed task", func(t *testing.T) {
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))
		pause.For(time.Second)

		// create a deadletter subscriber
		consumer, err := actorSystem.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, consumer)

		// create actor1
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create actor2
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid2)

		pause.For(500 * time.Millisecond)
		// zero message received by both actors
		require.Zero(t, pid1.ProcessedCount()-1)
		require.Zero(t, pid2.ProcessedCount()-1)

		task := func() (any, error) {
			// simulate a long-running task
			pause.For(time.Second)
			return nil, assert.AnError
		}

		cb := breaker.NewCircuitBreaker(
			breaker.WithFailureRate(0.5),
			breaker.WithMinRequests(1),
		)

		err = pid1.PipeToName(ctx, "Exchange2", task, WithCircuitBreaker(cb))
		require.NoError(t, err)
		pause.For(time.Second)

		// no message piped to the actor
		require.Zero(t, pid2.ProcessedCount()-1)

		pause.For(time.Second)

		var items []*Deadletter
		for message := range consumer.Iterator() {
			payload := message.Payload()
			// only listening to deadletter
			deadletter, ok := payload.(*Deadletter)
			if ok {
				items = append(items, deadletter)
			}
		}

		require.Len(t, items, 1)

		pause.For(time.Second)
		assert.NoError(t, pid1.Shutdown(ctx))
		assert.NoError(t, pid2.Shutdown(ctx))
		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With SendAsync returning error", func(t *testing.T) {
		askTimeout := time.Minute
		ctx := context.TODO()
		host := "127.0.0.1"
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create a deadletter subscriber
		consumer, err := actorSystem.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, consumer)

		// create actor1
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create actor2
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid2)

		pause.For(500 * time.Millisecond)
		// zero message received by both actors
		require.Zero(t, pid1.ProcessedCount()-1)
		require.Zero(t, pid2.ProcessedCount()-1)

		task := func() (any, error) {
			// simulate a long-running task
			pause.For(time.Second)
			return new(testpb.TaskComplete), nil
		}

		err = pid1.PipeToName(ctx, "Exchange2", task)
		require.NoError(t, err)

		require.NoError(t, pid2.Shutdown(ctx))

		var wg sync.WaitGroup
		wg.Go(func() {
			// Wait for some time and during that period send some messages to the actor
			// send three messages while waiting for the future to completed
			_, _ = Ask(ctx, pid1, new(testpb.TestReply), askTimeout)
			_, _ = Ask(ctx, pid1, new(testpb.TestReply), askTimeout)
			_, _ = Ask(ctx, pid1, new(testpb.TestReply), askTimeout)
			pause.For(time.Second)
		})
		wg.Wait()

		pause.For(time.Second)

		require.EqualValues(t, 3, pid1.ProcessedCount()-1)

		var items []*Deadletter
		for message := range consumer.Iterator() {
			payload := message.Payload()
			// only listening to deadletter
			deadletter, ok := payload.(*Deadletter)
			if ok {
				items = append(items, deadletter)
			}
		}

		require.Len(t, items, 1)
		msg := items[0].Message()
		require.NotNil(t, msg)

		actual, ok := msg.(*testpb.TaskComplete)
		require.True(t, ok)
		require.True(t, proto.Equal(new(testpb.TaskComplete), actual))

		pause.For(time.Second)
		require.NoError(t, pid1.Shutdown(ctx))
		pause.For(time.Second)
		require.NoError(t, actorSystem.Stop(ctx))
	})
}

func TestToWireActorDependencyError(t *testing.T) {
	pid := &PID{
		actor:        NewMockActor(),
		address:      address.New("actor-to-wire", "testSys", "127.0.0.1", 0),
		fieldsLocker: sync.RWMutex{},
		dependencies: xsync.NewMap[string, extension.Dependency](),
	}

	expectedErr := assert.AnError
	pid.dependencies.Set("failing", &MockFailingDependency{err: expectedErr})

	wire, err := pid.toSerialize()
	require.ErrorIs(t, err, expectedErr)
	require.Nil(t, wire)
}

func TestToWireActorSupervisorSpec(t *testing.T) {
	noSupervisorPID := &PID{
		actor:        NewMockActor(),
		address:      address.New("actor-to-wire-nosupervisor", "testSys", "127.0.0.1", 0),
		fieldsLocker: sync.RWMutex{},
	}

	wire, err := noSupervisorPID.toSerialize()
	require.NoError(t, err)
	require.Nil(t, wire.GetSupervisor())

	withSupervisorPID := &PID{
		actor:        NewMockActor(),
		address:      address.New("actor-to-wire-supervisor", "testSys", "127.0.0.1", 0),
		fieldsLocker: sync.RWMutex{},
		supervisor:   supervisor.NewSupervisor(supervisor.WithStrategy(supervisor.OneForAllStrategy)),
	}

	wire, err = withSupervisorPID.toSerialize()
	require.NoError(t, err)
	require.NotNil(t, wire.GetSupervisor())
	require.Equal(t, internalpb.SupervisorStrategy_SUPERVISOR_STRATEGY_ONE_FOR_ALL, wire.GetSupervisor().GetStrategy())
}

func TestToWireActorIncludesSingletonSpecWhenSingleton(t *testing.T) {
	spec := &singletonSpec{
		SpawnTimeout: time.Second,
		WaitInterval: 500 * time.Millisecond,
		MaxRetries:   3,
	}

	pid := &PID{
		actor:   NewMockActor(),
		address: address.New("singleton", "test-system", "127.0.0.1", 0),
	}
	pid.setState(singletonState, true)
	pid.attachCompanion().singletonSpec = spec

	wire, err := pid.toSerialize()
	require.NoError(t, err)

	require.NotNil(t, wire.GetSingleton())
	assert.Equal(t, spec.MaxRetries, wire.GetSingleton().GetMaxRetries())
	assert.Equal(t, spec.SpawnTimeout, wire.GetSingleton().GetSpawnTimeout().AsDuration())
	assert.Equal(t, spec.WaitInterval, wire.GetSingleton().GetWaitInterval().AsDuration())
}

func TestToWireActorDispatcher(t *testing.T) {
	t.Run("carries the name of a declared dispatcher", func(t *testing.T) {
		pid := &PID{
			actor:        NewMockActor(),
			address:      address.New("actor-dispatcher", "testSys", "127.0.0.1", 0),
			fieldsLocker: sync.RWMutex{},
			dispatcher:   &dispatcher{name: "db"},
		}

		wire, err := pid.toSerialize()
		require.NoError(t, err)
		require.True(t, wire.HasDispatcher())
		require.Equal(t, "db", wire.GetDispatcher())
	})

	t.Run("omits the name on the default dispatcher", func(t *testing.T) {
		pid := &PID{
			actor:        NewMockActor(),
			address:      address.New("actor-default-dispatcher", "testSys", "127.0.0.1", 0),
			fieldsLocker: sync.RWMutex{},
			dispatcher:   &dispatcher{},
		}

		wire, err := pid.toSerialize()
		require.NoError(t, err)
		require.False(t, wire.HasDispatcher())
	})
}

// TestSpawnChildRemoteCarriesDispatcher verifies that a child spawned through
// a remote parent asks the hosting node for the dispatcher the config names.
func TestSpawnChildRemoteCarriesDispatcher(t *testing.T) {
	ctx := context.Background()
	addr := address.New("remote-parent", "remoteSystem", "10.0.0.1", 8080)
	remotingMock := mocksremote.NewClient(t)
	remotingMock.EXPECT().
		RemoteSpawnChild(mock.Anything, "10.0.0.1", 8080, mock.MatchedBy(func(req *remote.SpawnChildRequest) bool {
			return req.Parent == "remote-parent" && req.Dispatcher == "db" && !req.Relocatable
		})).
		Return(address.New("child", "remoteSystem", "10.0.0.1", 8080), nil).
		Once()
	parent := newRemotePID(addr, remotingMock)

	child, err := parent.spawnChildRemote(ctx, "child", NewMockActor(), newSpawnConfig(WithDispatcher("db")))
	require.NoError(t, err)
	require.True(t, child.IsRemote())
}

func TestToWireActorInitTimeout(t *testing.T) {
	t.Run("carries the timeout when overridden", func(t *testing.T) {
		pid := &PID{
			actor:        NewMockActor(),
			address:      address.New("actor-init-timeout", "testSys", "127.0.0.1", 0),
			fieldsLocker: sync.RWMutex{},
		}
		override := 3 * time.Second
		pid.initTimeout.Store(&override)

		wire, err := pid.toSerialize()
		require.NoError(t, err)
		require.NotNil(t, wire.GetInitTimeout())
		require.Equal(t, 3*time.Second, wire.GetInitTimeout().AsDuration())
	})

	t.Run("omits the timeout when inherited", func(t *testing.T) {
		pid := &PID{
			actor:        NewMockActor(),
			address:      address.New("actor-init-timeout-default", "testSys", "127.0.0.1", 0),
			fieldsLocker: sync.RWMutex{},
		}

		wire, err := pid.toSerialize()
		require.NoError(t, err)
		require.Nil(t, wire.GetInitTimeout())
	})
}

// TestAssertLocal verifies that every public method guarded by assertLocal
// returns errors.ErrNotLocal when invoked on a remote PID.
func TestAssertLocal(t *testing.T) {
	ctx := context.Background()
	addr := address.New("remote-actor", "remoteSystem", "10.0.0.1", 8080)
	// Use a mock remoting that returns ErrNotLocal for Child/SpawnChild remote operations.
	remotingMock := mocksremote.NewClient(t)
	remotingMock.EXPECT().RemoteChildren(mock.Anything, "10.0.0.1", 8080, "remote-actor").Return(nil, errors.ErrNotLocal).Maybe()
	remotingMock.EXPECT().RemoteSpawnChild(mock.Anything, "10.0.0.1", 8080, mock.Anything).Return(nil, errors.ErrNotLocal).Maybe()
	remotePID := newRemotePID(addr, remotingMock)
	require.True(t, remotePID.IsRemote(), "sanity: newRemotePID with remoting must be remote")

	t.Run("Child", func(t *testing.T) {
		_, err := remotePID.Child("child")
		require.ErrorIs(t, err, errors.ErrNotLocal)
	})

	t.Run("SpawnChild", func(t *testing.T) {
		_, err := remotePID.SpawnChild(ctx, "child", NewMockActor())
		require.ErrorIs(t, err, errors.ErrNotLocal)
	})

	t.Run("ReinstateNamed", func(t *testing.T) {
		err := remotePID.ReinstateNamed(ctx, "some-actor")
		require.ErrorIs(t, err, errors.ErrNotLocal)
	})

	t.Run("PipeTo", func(t *testing.T) {
		other := newRemotePID(addr, remotingMock)
		err := remotePID.PipeTo(ctx, other, func() (any, error) { return nil, nil })
		require.ErrorIs(t, err, errors.ErrNotLocal)
	})

	t.Run("PipeToName", func(t *testing.T) {
		err := remotePID.PipeToName(ctx, "some-actor", func() (any, error) { return nil, nil })
		require.ErrorIs(t, err, errors.ErrNotLocal)
	})

	t.Run("SendAsync", func(t *testing.T) {
		err := remotePID.SendAsync(ctx, "some-actor", new(testpb.TestSend))
		require.ErrorIs(t, err, errors.ErrNotLocal)
	})

	t.Run("SendSync", func(t *testing.T) {
		_, err := remotePID.SendSync(ctx, "some-actor", new(testpb.TestReply), time.Second)
		require.ErrorIs(t, err, errors.ErrNotLocal)
	})

	t.Run("DiscoverActor", func(t *testing.T) {
		_, err := remotePID.DiscoverActor(ctx, "some-actor", time.Second)
		require.ErrorIs(t, err, errors.ErrNotLocal)
	})
}

// TestRemoteStopRestartShutdownWithoutRemoting verifies that Stop, Restart, and Shutdown
// return ErrRemotingDisabled when the remoting layer returns that error (e.g. remoting not configured).
func TestRemoteStopRestartShutdownWithoutRemoting(t *testing.T) {
	ctx := context.Background()
	host, port, name := "10.0.0.1", 8080, "remote-actor"
	addr := address.New(name, "remoteSystem", host, port)
	// Use a mock remoting that returns ErrRemotingDisabled to simulate remoting not configured.
	remotingMock := mocksremote.NewClient(t)
	remotingMock.EXPECT().RemoteStop(ctx, host, port, name).Return(errors.ErrRemotingDisabled).Maybe()
	remotingMock.EXPECT().RemoteReSpawn(ctx, host, port, name).Return(nil, errors.ErrRemotingDisabled).Maybe()
	remotePID := newRemotePID(addr, remotingMock)
	require.True(t, remotePID.IsRemote(), "sanity: newRemotePID with remoting must be remote")

	t.Run("Stop remote child without remoting", func(t *testing.T) {
		other := newRemotePID(addr, remotingMock)
		err := remotePID.Stop(ctx, other)
		require.ErrorIs(t, err, errors.ErrRemotingDisabled)
	})

	t.Run("Restart remote PID without remoting", func(t *testing.T) {
		err := remotePID.Restart(ctx)
		require.ErrorIs(t, err, errors.ErrRemotingDisabled)
	})

	t.Run("Shutdown remote PID without remoting", func(t *testing.T) {
		err := remotePID.Shutdown(ctx)
		require.ErrorIs(t, err, errors.ErrRemotingDisabled)
	})
}

// TestRemoteStopRestartShutdownWithRemoting verifies that Stop, Restart, and Shutdown
// delegate to the remoting layer when invoked on or targeting remote PIDs with remoting configured.
func TestRemoteStopRestartShutdownWithRemoting(t *testing.T) {
	ctx := context.Background()
	host, port, name := "10.0.0.1", 8080, "remote-actor"
	addr := address.New(name, "remoteSystem", host, port)

	t.Run("Stop remote child with remoting", func(t *testing.T) {
		remotingMock := mocksremote.NewClient(t)
		remotingMock.EXPECT().RemoteStop(ctx, host, port, name).Return(nil).Once()

		remoteChild := newRemotePID(addr, remotingMock)
		localParent := &PID{
			remoting: remotingMock,
			address:  address.New("parent", "sys", "127.0.0.1", 9000),
		}
		localParent.setState(runningState, true)

		err := localParent.Stop(ctx, remoteChild)
		require.NoError(t, err)
		remotingMock.AssertExpectations(t)
	})

	t.Run("Restart remote PID with remoting", func(t *testing.T) {
		remotingMock := mocksremote.NewClient(t)
		respAddr := addr.String()
		remotingMock.EXPECT().RemoteReSpawn(ctx, host, port, name).Return(&respAddr, nil).Once()

		remotePID := newRemotePID(addr, remotingMock)
		err := remotePID.Restart(ctx)
		require.NoError(t, err)
		remotingMock.AssertExpectations(t)
	})

	t.Run("Shutdown remote PID with remoting", func(t *testing.T) {
		remotingMock := mocksremote.NewClient(t)
		remotingMock.EXPECT().RemoteStop(ctx, host, port, name).Return(nil).Once()

		remotePID := newRemotePID(addr, remotingMock)
		err := remotePID.Shutdown(ctx)
		require.NoError(t, err)
		remotingMock.AssertExpectations(t)
	})
}

// TestBatchTellBatchAskRemote verifies that BatchTell and BatchAsk use RemoteBatchTell
// and RemoteBatchAsk when the target is remote, for efficiency.
func TestBatchTellBatchAskRemote(t *testing.T) {
	ctx := context.Background()
	host, port, name := "10.0.0.1", 8080, "remote-actor"
	addr := address.New(name, "remoteSystem", host, port)

	type actorSystemWrapper struct {
		*actorSystem
	}

	t.Run("BatchTell remote uses RemoteBatchTell", func(t *testing.T) {
		sys, err := NewActorSystem("batch-sys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)

		remotingMock := mocksremote.NewClient(t)
		messages := []any{new(testpb.TestSend), new(testpb.TestSend)}
		remotingMock.EXPECT().RemoteBatchTell(mock.Anything, mock.Anything, mock.Anything, messages).Return(nil).Once()

		sender := &PID{
			actorSystem: &actorSystemWrapper{actorSystem: sys.(*actorSystem)},
			remoting:    remotingMock,
			address:     address.New("sender", "sys", "127.0.0.1", 9000),
		}
		sender.setState(runningState, true)
		remoteTarget := newRemotePID(addr, remotingMock)

		err = sender.BatchTell(ctx, remoteTarget, messages...)
		require.NoError(t, err)
		remotingMock.AssertExpectations(t)
	})

	t.Run("BatchTell returns ErrDead when caller is not running", func(t *testing.T) {
		sys, err := NewActorSystem("batch-sys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))

		caller, err := sys.Spawn(ctx, "caller", NewMockActor())
		require.NoError(t, err)
		target, err := sys.Spawn(ctx, "target", NewMockActor())
		require.NoError(t, err)

		require.NoError(t, caller.Shutdown(ctx))
		pause.For(time.Second)

		err = caller.BatchTell(ctx, target, new(testpb.TestSend))
		require.Error(t, err)
		require.ErrorIs(t, err, errors.ErrDead)

		require.NoError(t, target.Shutdown(ctx))
		require.NoError(t, sys.Stop(ctx))
	})

	t.Run("BatchAsk returns ErrDead when caller is not running", func(t *testing.T) {
		sys, err := NewActorSystem("batch-sys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))

		caller, err := sys.Spawn(ctx, "caller", NewMockActor())
		require.NoError(t, err)
		target, err := sys.Spawn(ctx, "target", NewMockActor())
		require.NoError(t, err)

		require.NoError(t, caller.Shutdown(ctx))
		pause.For(time.Second)

		ch, errAsk := caller.BatchAsk(ctx, target, []any{new(testpb.TestReply)}, time.Second)
		require.Error(t, errAsk)
		require.ErrorIs(t, errAsk, errors.ErrDead)
		require.Nil(t, ch)

		require.NoError(t, target.Shutdown(ctx))
		require.NoError(t, sys.Stop(ctx))
	})

	t.Run("BatchAsk remote uses RemoteBatchAsk", func(t *testing.T) {
		sys, err := NewActorSystem("batch-sys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)

		remotingMock := mocksremote.NewClient(t)
		messages := []any{new(testpb.TestReply), new(testpb.TestReply)}
		responses := []any{new(testpb.TestReply), new(testpb.TestReply)}
		remotingMock.EXPECT().RemoteBatchAsk(mock.Anything, mock.Anything, mock.Anything, messages, time.Minute).
			Return(responses, nil).Once()

		sender := &PID{
			actorSystem: &actorSystemWrapper{actorSystem: sys.(*actorSystem)},
			remoting:    remotingMock,
			address:     address.New("sender", "sys", "127.0.0.1", 9000),
		}
		sender.setState(runningState, true)
		remoteTarget := newRemotePID(addr, remotingMock)

		ch, errAsk := sender.BatchAsk(ctx, remoteTarget, messages, time.Minute)
		require.NoError(t, errAsk)
		require.NotNil(t, ch)
		var count int
		for range ch {
			count++
		}
		require.Equal(t, 2, count)
		remotingMock.AssertExpectations(t)
	})
}

// TestIsSystemMessage verifies that isSystemMessage correctly classifies each
// known system-message type as true and non-system messages as false.
func TestIsSystemMessage(t *testing.T) {
	systemMessages := []struct {
		name string
		msg  any
	}{
		{"AsyncResponse", new(commands.AsyncResponse)},
		{"AsyncRequest", new(commands.AsyncRequest)},
		{"PoisonPill", new(PoisonPill)},
		{"Panicking", new(commands.Panicking)},
		{"SendDeadletter", new(commands.SendDeadletter)},
		{"PausePassivation", new(PausePassivation)},
		{"ResumePassivation", new(ResumePassivation)},
		{"PostStart", new(PostStart)},
		{"Terminated", new(Terminated)},
		{"PanicSignal", new(PanicSignal)},
	}
	for _, tc := range systemMessages {
		t.Run(tc.name+" is a system message", func(t *testing.T) {
			assert.True(t, isSystemMessage(tc.msg))
		})
	}
	t.Run("user message is not a system message", func(t *testing.T) {
		assert.False(t, isSystemMessage(new(testpb.TestSend)))
	})
	t.Run("nil is not a system message", func(t *testing.T) {
		assert.False(t, isSystemMessage(nil))
	})
}

// TestPIDMethodsWithTwoActorSystems runs unit tests for PID methods using two actor
// systems with the same name on different remoting ports, mimicking production.
func TestPIDMethodsWithTwoActorSystems(t *testing.T) {
	ctx := context.Background()
	ports := dynaport.Get(2)
	port1, port2 := ports[0], ports[1]
	host := "127.0.0.1"
	sysName := "testSys"

	sys1, err := NewActorSystem(sysName,
		WithRemote(remote.NewConfig(host, port1)),
		WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	sys2, err := NewActorSystem(sysName,
		WithRemote(remote.NewConfig(host, port2)),
		WithLogger(log.DiscardLogger))
	require.NoError(t, err)

	impl1 := sys1.(*actorSystem)

	require.NoError(t, sys1.Start(ctx))
	require.NoError(t, sys2.Start(ctx))
	t.Cleanup(func() { _ = sys1.Stop(ctx) })
	t.Cleanup(func() { _ = sys2.Stop(ctx) })

	pause.For(300 * time.Millisecond)

	t.Run("Kind", func(t *testing.T) {
		localPID, err := sys1.Spawn(ctx, "kindLocal", NewMockActor())
		require.NoError(t, err)
		_, err = sys2.Spawn(ctx, "kindRemote", NewMockActor())
		require.NoError(t, err)

		kind := localPID.Kind()
		assert.NotEmpty(t, kind)
		assert.True(t, strings.Contains(strings.ToLower(kind), "mockactor"))

		remoteAddr := address.New("kindRemote", sysName, host, port2)
		remotePID := newRemotePID(remoteAddr, impl1.remoting)
		remoteKind := remotePID.Kind()
		assert.True(t, strings.Contains(strings.ToLower(remoteKind), "mockactor"))
	})

	t.Run("Child", func(t *testing.T) {
		parent, err := sys1.Spawn(ctx, "childParent", NewMockActor())
		require.NoError(t, err)
		_, err = parent.SpawnChild(ctx, "childA", NewMockActor())
		require.NoError(t, err)

		child, err := parent.Child("childA")
		require.NoError(t, err)
		require.NotNil(t, child)
		assert.True(t, strings.Contains(child.Name(), "childA"))

		remoteParentLocal, err := sys2.Spawn(ctx, "remoteChildParent", NewMockActor())
		require.NoError(t, err)
		_, err = remoteParentLocal.SpawnChild(ctx, "remoteChildA", NewMockActor())
		require.NoError(t, err)
		remoteParentAddr := address.New("remoteChildParent", sysName, host, port2)
		remoteParentPID := newRemotePID(remoteParentAddr, impl1.remoting)
		remoteChild, err := remoteParentPID.Child("remoteChildA")
		require.NoError(t, err)
		require.NotNil(t, remoteChild)
		assert.True(t, strings.Contains(remoteChild.Name(), "remoteChildA"))
	})

	t.Run("Child that left the tree after its node was found", func(t *testing.T) {
		parent, err := sys1.Spawn(ctx, "leavingParent", NewMockActor())
		require.NoError(t, err)
		child, err := parent.SpawnChild(ctx, "leavingChild", NewMockActor())
		require.NoError(t, err)

		clearPIDSlot(t, impl1, child)

		found, err := parent.Child("leavingChild")
		require.ErrorIs(t, err, errors.ErrActorNotFound)
		require.Nil(t, found)
	})

	t.Run("Parent", func(t *testing.T) {
		parent, err := sys1.Spawn(ctx, "parentParent", NewMockActor())
		require.NoError(t, err)
		child, err := parent.SpawnChild(ctx, "parentChild", NewMockActor())
		require.NoError(t, err)

		p := child.Parent()
		require.NotNil(t, p)
		assert.True(t, strings.Contains(p.Name(), "parentParent"))

		remoteParent, err := sys2.Spawn(ctx, "remoteParentParent", NewMockActor())
		require.NoError(t, err)
		_, err = remoteParent.SpawnChild(ctx, "remoteParentChild", NewMockActor())
		require.NoError(t, err)
		remoteChildAddr := address.New("remoteParentParent/remoteParentChild", sysName, host, port2)
		remoteChild := newRemotePID(remoteChildAddr, impl1.remoting)
		remoteParentPID := remoteChild.Parent()
		require.NotNil(t, remoteParentPID)
		assert.True(t, strings.Contains(remoteParentPID.Name(), "remoteParentParent"))
	})

	t.Run("Children", func(t *testing.T) {
		parent, err := sys1.Spawn(ctx, "childrenParent", NewMockActor())
		require.NoError(t, err)
		_, err = parent.SpawnChild(ctx, "childrenA", NewMockActor())
		require.NoError(t, err)
		_, err = parent.SpawnChild(ctx, "childrenB", NewMockActor())
		require.NoError(t, err)

		children := parent.Children()
		require.Len(t, children, 2)

		remoteParent, err := sys2.Spawn(ctx, "remoteChildrenParent", NewMockActor())
		require.NoError(t, err)
		_, err = remoteParent.SpawnChild(ctx, "remoteChildrenA", NewMockActor())
		require.NoError(t, err)
		_, err = remoteParent.SpawnChild(ctx, "remoteChildrenB", NewMockActor())
		require.NoError(t, err)

		remoteParentAddr := address.New("remoteChildrenParent", sysName, host, port2)
		remoteParentPID := newRemotePID(remoteParentAddr, impl1.remoting)
		remoteChildren := remoteParentPID.Children()
		require.Len(t, remoteChildren, 2)
	})

	t.Run("IsRunning", func(t *testing.T) {
		localPID, err := sys1.Spawn(ctx, "runningLocal", NewMockActor())
		require.NoError(t, err)
		assert.True(t, localPID.IsRunning())

		_, err = sys2.Spawn(ctx, "runningRemote", NewMockActor())
		require.NoError(t, err)
		remoteAddr := address.New("runningRemote", sysName, host, port2)
		remotePID := newRemotePID(remoteAddr, impl1.remoting)
		assert.True(t, remotePID.IsRunning())
	})

	t.Run("IsSuspended", func(t *testing.T) {
		localPID, err := sys1.Spawn(ctx, "suspendedLocal", NewMockActor())
		require.NoError(t, err)
		assert.False(t, localPID.IsSuspended())

		_, err = sys2.Spawn(ctx, "suspendedRemote", NewMockActor())
		require.NoError(t, err)
		remoteAddr := address.New("suspendedRemote", sysName, host, port2)
		remotePID := newRemotePID(remoteAddr, impl1.remoting)
		assert.False(t, remotePID.IsSuspended())
	})

	t.Run("IsSingleton", func(t *testing.T) {
		localPID, err := sys1.Spawn(ctx, "singletonLocal", NewMockActor())
		require.NoError(t, err)
		assert.False(t, localPID.IsSingleton())

		_, err = sys2.Spawn(ctx, "singletonRemote", NewMockActor())
		require.NoError(t, err)
		remoteAddr := address.New("singletonRemote", sysName, host, port2)
		remotePID := newRemotePID(remoteAddr, impl1.remoting)
		assert.False(t, remotePID.IsSingleton())
	})

	t.Run("IsRelocatable", func(t *testing.T) {
		localPID, err := sys1.Spawn(ctx, "relocatableLocal", NewMockActor())
		require.NoError(t, err)
		assert.True(t, localPID.IsRelocatable())

		localPIDDisabled, err := sys1.Spawn(ctx, "relocatableDisabled", NewMockActor(), WithRelocationDisabled())
		require.NoError(t, err)
		assert.False(t, localPIDDisabled.IsRelocatable())

		_, err = sys2.Spawn(ctx, "relocatableRemote", NewMockActor())
		require.NoError(t, err)
		remoteAddr := address.New("relocatableRemote", sysName, host, port2)
		remotePID := newRemotePID(remoteAddr, impl1.remoting)
		assert.True(t, remotePID.IsRelocatable())
	})

	t.Run("IsStopping", func(t *testing.T) {
		localPID, err := sys1.Spawn(ctx, "stoppingLocal", NewMockActor())
		require.NoError(t, err)
		assert.False(t, localPID.IsStopping())

		_, err = sys2.Spawn(ctx, "stoppingRemote", NewMockActor())
		require.NoError(t, err)
		remoteAddr := address.New("stoppingRemote", sysName, host, port2)
		remotePID := newRemotePID(remoteAddr, impl1.remoting)
		assert.False(t, remotePID.IsStopping())
	})

	t.Run("PassivationStrategy", func(t *testing.T) {
		strategy := passivation.NewTimeBasedStrategy(30 * time.Second)
		localPID, err := sys1.Spawn(ctx, "passivationLocal", NewMockActor(), WithPassivationStrategy(strategy))
		require.NoError(t, err)
		got := localPID.PassivationStrategy()
		require.NotNil(t, got)
		assert.Equal(t, 30*time.Second, got.(*passivation.TimeBasedStrategy).Timeout())

		_, err = sys2.Spawn(ctx, "passivationRemote", NewMockActor(), WithPassivationStrategy(strategy))
		require.NoError(t, err)
		remoteAddr := address.New("passivationRemote", sysName, host, port2)
		remotePID := newRemotePID(remoteAddr, impl1.remoting)
		remoteStrategy := remotePID.PassivationStrategy()
		require.NotNil(t, remoteStrategy)
		assert.Equal(t, 30*time.Second, remoteStrategy.(*passivation.TimeBasedStrategy).Timeout())
	})

	t.Run("Actor", func(t *testing.T) {
		localPID, err := sys1.Spawn(ctx, "actorLocal", NewMockActor())
		require.NoError(t, err)
		actor := localPID.Actor()
		require.NotNil(t, actor)
		assert.IsType(t, (*MockActor)(nil), actor)

		_, err = sys2.Spawn(ctx, "actorRemote", NewMockActor())
		require.NoError(t, err)
		remoteAddr := address.New("actorRemote", sysName, host, port2)
		remotePID := newRemotePID(remoteAddr, impl1.remoting)
		assert.Nil(t, remotePID.Actor(), "remote PID must return nil for Actor()")
	})

	t.Run("ActorSystem", func(t *testing.T) {
		localPID, err := sys1.Spawn(ctx, "actorSysLocal", NewMockActor())
		require.NoError(t, err)
		sys := localPID.ActorSystem()
		require.NotNil(t, sys)
		assert.Equal(t, sysName, sys.Name())

		_, err = sys2.Spawn(ctx, "actorSysRemote", NewMockActor())
		require.NoError(t, err)
		remoteAddr := address.New("actorSysRemote", sysName, host, port2)
		remotePID := newRemotePID(remoteAddr, impl1.remoting)
		assert.Nil(t, remotePID.ActorSystem())
	})

	t.Run("RestartCount", func(t *testing.T) {
		localPID, err := sys1.Spawn(ctx, "restartLocal", NewMockActor())
		require.NoError(t, err)
		assert.GreaterOrEqual(t, localPID.RestartCount(), 0)

		_, err = sys2.Spawn(ctx, "restartRemote", NewMockActor())
		require.NoError(t, err)
		remoteAddr := address.New("restartRemote", sysName, host, port2)
		remotePID := newRemotePID(remoteAddr, impl1.remoting)
		assert.GreaterOrEqual(t, remotePID.RestartCount(), 0)
	})

	t.Run("Uptime", func(t *testing.T) {
		localPID, err := sys1.Spawn(ctx, "uptimeLocal", NewMockActor())
		require.NoError(t, err)
		pause.For(100 * time.Millisecond)
		assert.GreaterOrEqual(t, localPID.Uptime(), int64(0))

		r1, err := sys2.Spawn(ctx, "uptimeRemote", NewMockActor())
		require.NoError(t, err)
		require.NotNil(t, r1)
		remoteAddr := address.New(r1.Name(), r1.ActorSystem().Name(), r1.Path().Host(), int(r1.Path().Port()))
		remotePID := newRemotePID(remoteAddr, impl1.remoting)
		remoteUptime := remotePID.Uptime()
		assert.GreaterOrEqual(t, remoteUptime, int64(0), "remote PID uptime should be non-negative")
	})

	t.Run("ProcessedCount", func(t *testing.T) {
		localPID, err := sys1.Spawn(ctx, "processedLocal", NewMockActor())
		require.NoError(t, err)
		pause.For(100 * time.Millisecond)
		assert.GreaterOrEqual(t, localPID.ProcessedCount(), 0)

		_, err = sys2.Spawn(ctx, "processedRemote", NewMockActor())
		require.NoError(t, err)
		remoteAddr := address.New("processedRemote", sysName, host, port2)
		remotePID := newRemotePID(remoteAddr, impl1.remoting)
		assert.GreaterOrEqual(t, remotePID.ProcessedCount(), 0)
	})

	t.Run("LatestProcessedDuration", func(t *testing.T) {
		localPID, err := sys1.Spawn(ctx, "durationLocal", NewMockActor())
		require.NoError(t, err)
		pause.For(100 * time.Millisecond)
		d := localPID.LatestProcessedDuration()
		assert.GreaterOrEqual(t, d, time.Duration(0))

		_, err = sys2.Spawn(ctx, "durationRemote", NewMockActor())
		require.NoError(t, err)
		remoteAddr := address.New("durationRemote", sysName, host, port2)
		remotePID := newRemotePID(remoteAddr, impl1.remoting)
		rd := remotePID.LatestProcessedDuration()
		assert.GreaterOrEqual(t, rd, time.Duration(0))
	})

	t.Run("SpawnChild", func(t *testing.T) {
		parent, err := sys1.Spawn(ctx, "spawnParent", NewMockActor())
		require.NoError(t, err)

		child, err := parent.SpawnChild(ctx, "spawnChild", NewMockActor())
		require.NoError(t, err)
		require.NotNil(t, child)
		assert.True(t, strings.Contains(child.Name(), "spawnChild"))

		children := parent.Children()
		require.Len(t, children, 1)
		assert.True(t, strings.Contains(children[0].Name(), "spawnChild"))

		_, err = sys2.Spawn(ctx, "remoteSpawnParent", NewMockActor())
		require.NoError(t, err)
		remoteParentAddr := address.New("remoteSpawnParent", sysName, host, port2)
		remoteParentPID := newRemotePID(remoteParentAddr, impl1.remoting)
		remoteChild, err := remoteParentPID.SpawnChild(ctx, "remoteSpawnChild", NewMockActor())
		require.NoError(t, err)
		require.NotNil(t, remoteChild)
		assert.True(t, remoteChild.IsRemote())
		assert.True(t, strings.Contains(remoteChild.Name(), "remoteSpawnChild"))
	})
}

func TestSpawnChildPublishFailure(t *testing.T) {
	// a child spawn whose cluster publication fails must return the error,
	// leave no child behind and publish no ActorChildCreated event
	ctx := context.Background()
	sys, err := NewActorSystem("spawnchild-publish-failure", WithLogger(log.DiscardLogger))
	require.NoError(t, err)

	actorSystem := sys.(*actorSystem)
	require.NoError(t, actorSystem.Start(ctx))

	pause.For(time.Second)

	clusterMock := mockscluster.NewCluster(t)

	actorSystem.locker.Lock()
	actorSystem.cluster = clusterMock
	actorSystem.locker.Unlock()
	actorSystem.clusterEnabled.Store(true)

	t.Cleanup(func() {
		// the death watch may still be handling the dead actor, and InCluster
		// reads the cluster field without the lock: only the flag is cleared,
		// the mock stays attached
		actorSystem.clusterEnabled.Store(false)
		assert.NoError(t, actorSystem.Stop(ctx))
	})

	// subscribe before spawning so the assertion window covers the child spawn
	consumer, err := actorSystem.Subscribe()
	require.NoError(t, err)

	parentName := "parent"
	childName := "child"
	clusterMock.EXPECT().ActorExists(mock.Anything, parentName).Return(false, nil).Once()
	// the parent publication succeeds, the child publication fails
	clusterMock.EXPECT().PutActor(mock.Anything, mock.Anything).Return(nil).Once()
	clusterMock.EXPECT().PutActor(mock.Anything, mock.Anything).Return(assert.AnError).Once()
	// the rollback stops the child, whose death watch removes its registry
	// record, keyed by the child's qualified name, asynchronously
	clusterMock.EXPECT().RemoveActor(mock.Anything, parentName+"/"+childName, mock.Anything).Return(nil, nil).Maybe()

	parent, err := actorSystem.Spawn(ctx, parentName, NewMockSupervisor())
	require.NoError(t, err)
	require.NotNil(t, parent)

	pause.For(500 * time.Millisecond)

	child, err := parent.SpawnChild(ctx, childName, NewMockSupervised())
	require.Error(t, err)
	assert.ErrorIs(t, err, assert.AnError)
	assert.Nil(t, child)

	// the death watch removes the failed child asynchronously
	childAddress := parent.childAddress(childName)
	require.Eventually(t, func() bool {
		_, ok := actorSystem.actors.node(childAddress.String())
		return !ok
	}, time.Second, 10*time.Millisecond, "failed child spawn must leave no actor behind")

	// no ActorChildCreated event must have been published for the failed child
	for message := range consumer.Iterator() {
		if _, ok := message.Payload().(*ActorChildCreated); ok {
			t.Fatal("no ActorChildCreated event must be published when the child publication fails")
		}
	}
}

func TestRestartPublishFailureFailsRestart(t *testing.T) {
	// a restart whose synchronous cluster publication fails must fail the
	// restart and leave the actor non-running
	ctx := context.Background()
	sys, err := NewActorSystem("restart-publish-failure", WithLogger(log.DiscardLogger))
	require.NoError(t, err)

	actorSystem := sys.(*actorSystem)
	require.NoError(t, actorSystem.Start(ctx))

	pause.For(time.Second)

	clusterMock := mockscluster.NewCluster(t)

	actorSystem.locker.Lock()
	actorSystem.cluster = clusterMock
	actorSystem.locker.Unlock()
	actorSystem.clusterEnabled.Store(true)

	t.Cleanup(func() {
		// the death watch may still be handling the dead actor, and InCluster
		// reads the cluster field without the lock: only the flag is cleared,
		// the mock stays attached
		actorSystem.clusterEnabled.Store(false)
		assert.NoError(t, actorSystem.Stop(ctx))
	})

	actorName := "restart-publish-failure"
	clusterMock.EXPECT().ActorExists(mock.Anything, actorName).Return(false, nil).Once()
	// the spawn publication succeeds, the restart publication fails
	clusterMock.EXPECT().PutActor(mock.Anything, mock.Anything).Return(nil).Once()
	clusterMock.EXPECT().PutActor(mock.Anything, mock.Anything).Return(assert.AnError).Once()
	// the restart first shuts the actor down, whose death watch removes it
	// from the cluster asynchronously
	clusterMock.EXPECT().RemoveActor(mock.Anything, actorName, mock.Anything).Return(nil, nil).Maybe()

	pid, err := actorSystem.Spawn(ctx, actorName, NewMockActor())
	require.NoError(t, err)
	require.NotNil(t, pid)

	pause.For(500 * time.Millisecond)

	err = pid.Restart(ctx)
	require.Error(t, err)
	assert.ErrorIs(t, err, assert.AnError)
	assert.False(t, pid.IsRunning(), "a failed restart must leave the actor non-running")
}

func TestBackoffDelay(t *testing.T) {
	initial := 100 * time.Millisecond
	maximum := time.Second

	assert.Zero(t, backoffDelay(1, 0, maximum))
	assert.Zero(t, backoffDelay(0, initial, maximum))
	assert.Equal(t, initial, backoffDelay(1, initial, maximum))
	assert.Equal(t, 200*time.Millisecond, backoffDelay(2, initial, maximum))
	assert.Equal(t, 400*time.Millisecond, backoffDelay(3, initial, maximum))
	assert.Equal(t, maximum, backoffDelay(5, initial, maximum))
	assert.Equal(t, maximum, backoffDelay(80, initial, maximum))
}

func TestRecordFault(t *testing.T) {
	pid := new(PID)

	// a non-positive window never resets the counter, no matter how old the
	// previous fault is
	require.EqualValues(t, 1, pid.recordFault(0))
	pid.lastFaultAtNano.Store(time.Now().Add(-time.Hour).UnixNano())
	require.EqualValues(t, 2, pid.recordFault(0))

	// a fault older than the window resets the counter
	pid.lastFaultAtNano.Store(time.Now().Add(-time.Second).UnixNano())
	require.EqualValues(t, 1, pid.recordFault(500*time.Millisecond))

	// within the window the counter keeps incrementing
	require.EqualValues(t, 2, pid.recordFault(time.Minute))
}

func TestSuspendedWithoutDirectiveIsLogged(t *testing.T) {
	const warning = "actor=spawner suspended: no supervisor directive found for error=errors.errorString: must contain only word characters"

	start := func(t *testing.T, opts ...SpawnOption) (ActorSystem, *PID, *bytes.Buffer) {
		t.Helper()

		buffer := new(bytes.Buffer)
		system, err := NewActorSystem("test", WithLogger(log.NewZap(log.WarningLevel, buffer)))
		require.NoError(t, err)
		require.NoError(t, system.Start(t.Context()))

		pid, err := system.Spawn(t.Context(), "spawner", new(MockInvalidNameSpawner), opts...)
		require.NoError(t, err)
		return system, pid, buffer
	}

	t.Run("With no rule for the error", func(t *testing.T) {
		system, pid, buffer := start(t)
		require.Eventually(t, pid.IsSuspended, 3*time.Second, 10*time.Millisecond)
		require.NoError(t, system.Stop(context.Background()))
		assert.Contains(t, buffer.String(), warning)
	})

	t.Run("With a rule for any error", func(t *testing.T) {
		system, pid, buffer := start(t, WithSupervisor(supervisor.NewSupervisor(supervisor.WithAnyErrorDirective(supervisor.ResumeDirective))))
		require.Eventually(t, func() bool { return pid.failureCount.Load() == 1 }, 3*time.Second, 10*time.Millisecond)
		assert.False(t, pid.IsSuspended())
		require.NoError(t, system.Stop(context.Background()))
		assert.NotContains(t, buffer.String(), "no supervisor directive found")
	})
}

func TestSupervisorRestartBudget(t *testing.T) {
	ctx := context.TODO()
	host := "127.0.0.1"
	ports := dynaport.Get(1)

	actorSystem, err := NewActorSystem("testSys",
		WithRemote(remote.NewConfig(host, ports[0])),
		WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))

	pause.For(time.Second)

	parent, err := actorSystem.Spawn(ctx, "parent", NewMockSupervisor())
	require.NoError(t, err)

	restartStrategy := supervisor.NewSupervisor(
		supervisor.WithDirective(&errors.PanicError{}, supervisor.RestartDirective),
		supervisor.WithRetry(2, time.Minute))

	child, err := parent.SpawnChild(ctx, "child", NewMockSupervised(), WithSupervisor(restartStrategy))
	require.NoError(t, err)

	pause.For(500 * time.Millisecond)

	// the first two faults stay within the budget: the child is restarted
	for range 2 {
		require.NoError(t, Tell(ctx, child, new(testpb.TestPanic)))
		pause.For(time.Second)
		require.True(t, child.IsRunning())
	}

	// the third fault exhausts the budget: the child stays suspended
	require.NoError(t, Tell(ctx, child, new(testpb.TestPanic)))
	pause.For(time.Second)
	require.False(t, child.IsRunning())
	require.True(t, child.IsSuspended())
	require.EqualValues(t, 3, child.consecutiveFaults.Load())

	require.NoError(t, parent.Shutdown(ctx))
	require.NoError(t, actorSystem.Stop(ctx))
}

func TestSupervisorRestartBudgetOneForAll(t *testing.T) {
	ctx := context.TODO()
	host := "127.0.0.1"
	ports := dynaport.Get(1)

	actorSystem, err := NewActorSystem("testSys",
		WithRemote(remote.NewConfig(host, ports[0])),
		WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))

	pause.For(time.Second)

	parent, err := actorSystem.Spawn(ctx, "parent", NewMockSupervisor())
	require.NoError(t, err)

	// both children share one supervisor instance on purpose: this doubles as
	// the regression test for #1269, where the restart of a running sibling
	// wiped the shared supervisor's directive rules and the second fault was
	// silently swallowed instead of exhausting the budget.
	restartStrategy := supervisor.NewSupervisor(
		supervisor.WithStrategy(supervisor.OneForAllStrategy),
		supervisor.WithDirective(&errors.PanicError{}, supervisor.RestartDirective),
		supervisor.WithRetry(1, time.Minute))

	child, err := parent.SpawnChild(ctx, "child", NewMockSupervised(), WithSupervisor(restartStrategy))
	require.NoError(t, err)

	sibling, err := parent.SpawnChild(ctx, "sibling", NewMockSupervised(), WithSupervisor(restartStrategy))
	require.NoError(t, err)

	pause.For(500 * time.Millisecond)

	// the first fault stays within the budget: the whole group is restarted
	require.NoError(t, Tell(ctx, child, new(testpb.TestPanic)))
	pause.For(time.Second)
	require.True(t, child.IsRunning())
	require.True(t, sibling.IsRunning())

	// the second fault exhausts the budget: the faulty child stays suspended
	// and its sibling is suspended as well
	require.NoError(t, Tell(ctx, child, new(testpb.TestPanic)))
	pause.For(time.Second)
	require.True(t, child.IsSuspended())
	require.True(t, sibling.IsSuspended())

	require.NoError(t, parent.Shutdown(ctx))
	require.NoError(t, actorSystem.Stop(ctx))
}

func TestSupervisorExponentialBackoffDelaysRestart(t *testing.T) {
	ctx := context.TODO()
	host := "127.0.0.1"
	ports := dynaport.Get(1)

	actorSystem, err := NewActorSystem("testSys",
		WithRemote(remote.NewConfig(host, ports[0])),
		WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))

	pause.For(time.Second)

	parent, err := actorSystem.Spawn(ctx, "parent", NewMockSupervisor())
	require.NoError(t, err)

	restartStrategy := supervisor.NewSupervisor(
		supervisor.WithDirective(&errors.PanicError{}, supervisor.RestartDirective),
		supervisor.WithExponentialBackoff(time.Second, 4*time.Second, 0))

	child, err := parent.SpawnChild(ctx, "child", NewMockSupervised(), WithSupervisor(restartStrategy))
	require.NoError(t, err)

	pause.For(500 * time.Millisecond)

	// the first fault delays the restart by one second: half a second in,
	// the child is still down
	require.NoError(t, Tell(ctx, child, new(testpb.TestPanic)))
	pause.For(500 * time.Millisecond)
	require.False(t, child.IsRunning())

	pause.For(1500 * time.Millisecond)
	require.True(t, child.IsRunning())

	// the second fault doubles the delay: the child is still down after
	// one and a half seconds
	require.NoError(t, Tell(ctx, child, new(testpb.TestPanic)))
	pause.For(1500 * time.Millisecond)
	require.False(t, child.IsRunning())

	pause.For(2 * time.Second)
	require.True(t, child.IsRunning())
	require.EqualValues(t, 2, child.consecutiveFaults.Load())

	require.NoError(t, parent.Shutdown(ctx))
	require.NoError(t, actorSystem.Stop(ctx))
}

// TestNewPIDDefaultLogger verifies that a PID reports through its actor
// system's logger, that PIDs of one system share it, and that a PID without a
// system falls back to the package default.
func TestNewPIDDefaultLogger(t *testing.T) {
	ctx := context.TODO()

	sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)

	system := sys.(*actorSystem)
	system.noSender.Store(&PID{actorSystem: system})
	system.noSender.Load().setState(runningState, true)
	system.dispatcher.start()
	t.Cleanup(func() { system.dispatcher.signalStop() })

	first, err := newPID(ctx, system.actorAddress("first"), NewMockActor(), &pidSettings{actorSystem: system})
	require.NoError(t, err)
	require.Equal(t, log.DiscardLogger, first.getLogger())

	second, err := newPID(ctx, system.actorAddress("second"), NewMockActor(), &pidSettings{actorSystem: system})
	require.NoError(t, err)
	require.Equal(t, first.getLogger(), second.getLogger())

	require.Same(t, defaultLogger, (&PID{}).getLogger())
}

// TestNewPIDDefaultSupervisorAndStrategy verifies that PIDs constructed
// without a supervisor or passivation strategy option share the package-level
// defaults and that explicit options still take precedence.
func TestNewPIDDefaultSupervisorAndStrategy(t *testing.T) {
	ctx := context.TODO()

	sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)

	system := sys.(*actorSystem)
	system.noSender.Store(&PID{actorSystem: system})
	system.noSender.Load().setState(runningState, true)
	system.dispatcher.start()
	t.Cleanup(func() { system.dispatcher.signalStop() })

	first, err := newPID(ctx, system.actorAddress("first"), NewMockActor(), &pidSettings{actorSystem: system})
	require.NoError(t, err)
	require.Same(t, defaultSupervisor, first.supervisor)
	require.Same(t, defaultPassivationStrategy, first.passivationStrategy)

	second, err := newPID(ctx, system.actorAddress("second"), NewMockActor(), &pidSettings{actorSystem: system})
	require.NoError(t, err)
	require.Same(t, first.supervisor, second.supervisor)
	require.Same(t, first.passivationStrategy, second.passivationStrategy)

	custom := supervisor.NewSupervisor(supervisor.WithAnyErrorDirective(supervisor.StopDirective))
	strategy := passivation.NewTimeBasedStrategy(time.Minute)
	third, err := newPID(ctx, system.actorAddress("third"), NewMockActor(), &pidSettings{actorSystem: system, supervisor: custom, passivationStrategy: strategy})
	require.NoError(t, err)
	require.Same(t, custom, third.supervisor)
	require.Same(t, strategy, third.passivationStrategy)
}

// TestSpawnChildSharesDefaultSupervisor verifies that a child spawned without
// a supervisor option shares the actor system's default supervisor instead of
// allocating one per child.
func TestSpawnChildSharesDefaultSupervisor(t *testing.T) {
	ctx := context.TODO()

	actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))

	pause.For(time.Second)

	pid, err := actorSystem.Spawn(ctx, "parent", NewMockActor())
	require.NoError(t, err)
	require.NotNil(t, pid)

	child, err := pid.SpawnChild(ctx, "child", NewMockActor())
	require.NoError(t, err)
	require.NotNil(t, child)
	pause.For(500 * time.Millisecond)

	require.Same(t, actorSystem.getDefaultSupervisor(), child.supervisor)

	sibling, err := pid.SpawnChild(ctx, "sibling", NewMockActor())
	require.NoError(t, err)
	require.NotNil(t, sibling)
	pause.For(500 * time.Millisecond)

	require.Same(t, child.supervisor, sibling.supervisor)

	require.NoError(t, actorSystem.Stop(ctx))
}

// TestSpawnChildInheritsSpawnOptions verifies that a child honors the system
// default supervisor configured with WithDefaultSupervisor and the
// reentrancy passed to SpawnChild, as a top-level actor does.
func TestSpawnChildInheritsSpawnOptions(t *testing.T) {
	ctx := context.TODO()
	custom := supervisor.NewSupervisor(supervisor.WithAnyErrorDirective(supervisor.StopDirective))

	actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger), WithDefaultSupervisor(custom))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))
	t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

	parent, err := actorSystem.Spawn(ctx, "parent", NewMockActor())
	require.NoError(t, err)

	child, err := parent.SpawnChild(ctx, "child", NewMockActor(), WithReentrancy(reentrancy.New(reentrancy.WithMode(reentrancy.AllowAll))))
	require.NoError(t, err)

	require.Same(t, custom, child.supervisor)
	require.NotNil(t, child.reentrancy.Load())

	// an explicit supervisor still wins over the system default
	explicit := supervisor.NewSupervisor()
	sibling, err := parent.SpawnChild(ctx, "sibling", NewMockActor(), WithSupervisor(explicit))
	require.NoError(t, err)
	require.Same(t, explicit, sibling.supervisor)
	require.Nil(t, sibling.reentrancy.Load())
}

// TestBuildObserveOptions verifies that the metric attribute cache is built
// only when a metric provider is configured.
func TestBuildObserveOptions(t *testing.T) {
	ctx := context.TODO()

	sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)

	system := sys.(*actorSystem)
	system.noSender.Store(&PID{actorSystem: system})
	system.noSender.Load().setState(runningState, true)
	system.dispatcher.start()
	t.Cleanup(func() { system.dispatcher.signalStop() })

	plain, err := newPID(ctx, system.actorAddress("plain"), NewMockActor(), &pidSettings{actorSystem: system})
	require.NoError(t, err)
	require.Nil(t, plain.observeOptions())

	metered, err := newPID(ctx, system.actorAddress("metered"), NewMockActor(), &pidSettings{actorSystem: system, metricProvider: metric.NewProvider()})
	require.NoError(t, err)
	require.Len(t, metered.observeOptions(), 4)

	// the kind is cached whenever metrics are enabled, so no scrape ever pays
	// for the reflection that resolves it.
	require.Empty(t, plain.metricKind())
	require.Equal(t, types.Name(NewMockActor()), metered.metricKind())

	// under the low cardinality mode the callback reports one series per kind,
	// so a PID caches its kind and no per-actor attribute set at all.
	lowCardinality, err := NewActorSystem("lowCardSys", WithLogger(log.DiscardLogger), WithMetrics(WithLowCardinalityMetrics()))
	require.NoError(t, err)

	aggregating := lowCardinality.(*actorSystem)
	aggregating.noSender.Store(&PID{actorSystem: aggregating})
	aggregating.noSender.Load().setState(runningState, true)
	aggregating.dispatcher.start()
	t.Cleanup(func() { aggregating.dispatcher.signalStop() })

	aggregated, err := newPID(ctx, aggregating.actorAddress("aggregated"), NewMockActor(), &pidSettings{actorSystem: aggregating, metricProvider: metric.NewProvider()})
	require.NoError(t, err)
	require.Nil(t, aggregated.observeOptions())
	require.Equal(t, types.Name(NewMockActor()), aggregated.metricKind())
}

// TestRestartMarker asserts that restartSubtree flags the PID as restarting for
// the duration of the restart, so the teardown it performs is distinguishable
// from a plain stop, and that the flag is cleared once the restart returns.
func TestRestartMarker(t *testing.T) {
	ctx := context.TODO()

	actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))

	pause.For(time.Second)

	marker := &MockRestartMarkerActor{}
	pid, err := actorSystem.Spawn(ctx, "marker", marker, WithLongLived())
	require.NoError(t, err)
	require.NotNil(t, pid)

	marker.self.Store(pid)
	require.False(t, pid.isStateSet(restartingState))

	require.NoError(t, pid.Restart(ctx))
	pause.For(500 * time.Millisecond)

	require.True(t, marker.markedAtStop.Load(), "the restart teardown must run with the restarting bit raised")
	require.False(t, pid.isStateSet(restartingState), "the restarting bit must be cleared once the restart returns")

	require.NoError(t, actorSystem.Stop(ctx))
}

// TestUnhandledCount asserts that the per-PID unhandled counter accumulates one
// increment per ReceiveContext.Unhandled call and, like every other per-PID
// counter, starts over at zero on the incarnation that follows a restart.
func TestUnhandledCount(t *testing.T) {
	ctx := context.TODO()

	actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))

	pause.For(time.Second)

	pid, err := actorSystem.Spawn(ctx, "unhandled", &MockUnhandledActor{}, WithLongLived())
	require.NoError(t, err)
	require.NotNil(t, pid)

	pause.For(500 * time.Millisecond)
	require.Zero(t, pid.unhandledCount.Load())

	const messages = 5
	for range messages {
		require.NoError(t, Tell(ctx, pid, new(testpb.TestSend)))
	}

	require.Eventually(t, func() bool {
		return pid.unhandledCount.Load() == messages
	}, time.Second, 10*time.Millisecond)

	snapshot := pid.Metric(ctx)
	require.NotNil(t, snapshot)
	require.EqualValues(t, messages, snapshot.UnhandledCount())

	require.NoError(t, pid.Restart(ctx))
	pause.For(500 * time.Millisecond)

	require.Zero(t, pid.unhandledCount.Load())

	snapshot = pid.Metric(ctx)
	require.NotNil(t, snapshot)
	require.Zero(t, snapshot.UnhandledCount())

	require.NoError(t, actorSystem.Stop(ctx))
}

// TestMailboxSize asserts the semantics of the per-PID mailbox counters that
// back actor.mailbox.size: one enqueue counted per accepted user message, one
// dequeue counted per message the turn takes out, nothing counted for a refused
// enqueue, no dependence on the actor's lifecycle state, a fresh start after a
// restart, and a reported size that never goes negative. The counters are
// maintained only when metrics are enabled.
func TestMailboxSize(t *testing.T) {
	t.Run("With one enqueue and one dequeue counted per message", func(t *testing.T) {
		ctx := context.TODO()

		actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger), WithMetrics())
		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		blocking := NewMockMailboxBlockingActor()
		pid, err := actorSystem.Spawn(ctx, "blocking", blocking, WithLongLived())
		require.NoError(t, err)
		require.NotNil(t, pid)

		// PostStart bypasses the user mailbox and is never counted; waiting for it
		// keeps the blocking actor's first turn out of the size reading below.
		require.Eventually(t, func() bool {
			return pid.ProcessedCount() >= 1
		}, time.Second, 10*time.Millisecond)
		require.Zero(t, pid.observedMailboxSize())

		require.NoError(t, Tell(ctx, pid, new(testpb.TestSend)))
		<-blocking.entered

		const backlog = 5
		for range backlog {
			require.NoError(t, Tell(ctx, pid, new(testpb.TestSend)))
		}

		// the blocked message has already been dequeued, so only the backlog
		// behind it counts.
		require.Eventually(t, func() bool {
			return pid.observedMailboxSize() == backlog
		}, time.Second, 10*time.Millisecond)

		close(blocking.release)

		require.Eventually(t, func() bool {
			return pid.observedMailboxSize() == 0
		}, time.Second, 10*time.Millisecond)

		require.NoError(t, actorSystem.Stop(ctx))
	})

	t.Run("With a suspended actor still counted", func(t *testing.T) {
		ctx := context.TODO()

		actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger), WithMetrics())
		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		blocking := NewMockMailboxBlockingActor()
		pid, err := actorSystem.Spawn(ctx, "suspended", blocking, WithLongLived())
		require.NoError(t, err)
		require.NotNil(t, pid)

		require.NoError(t, Tell(ctx, pid, new(testpb.TestSend)))
		<-blocking.entered

		pid.suspend("mailbox size test")
		require.True(t, pid.IsSuspended())

		// Tell refuses a suspended target, so the backlog goes straight to the
		// delivery entry point every sender funnels into. A suspended actor with a
		// growing backlog is exactly the case actor.mailbox.size exists to expose.
		const backlog = 3
		for range backlog {
			pid.doReceive(newTellEnvelope(ctx, actorSystem.NoSender(), new(testpb.TestSend)))
		}

		require.Eventually(t, func() bool {
			return pid.observedMailboxSize() == backlog
		}, time.Second, 10*time.Millisecond)

		// a suspended actor handles none of its queued messages, so the backlog
		// stays counted once the blocked handler returns
		close(blocking.release)
		require.Eventually(t, func() bool {
			return pid.schedState.Load() == dispatchIdle
		}, time.Second, 10*time.Millisecond)
		require.EqualValues(t, backlog, pid.observedMailboxSize())

		// reinstating the actor lets the backlog drain
		pid.doReinstate()
		require.Eventually(t, func() bool {
			return pid.observedMailboxSize() == 0
		}, time.Second, 10*time.Millisecond)

		require.NoError(t, actorSystem.Stop(ctx))
	})

	t.Run("With a refused enqueue not counted", func(t *testing.T) {
		ctx := context.TODO()

		actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger), WithMetrics())
		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// this mailbox accepts nothing, so every message is refused and turned
		// into a deadletter instead of waiting in a queue.
		pid, err := actorSystem.Spawn(ctx, "refusing", NewMockActor(), WithLongLived(), WithMailbox(NewMockFailingMailbox()))
		require.NoError(t, err)
		require.NotNil(t, pid)

		for range 3 {
			require.NoError(t, Tell(ctx, pid, new(testpb.TestSend)))
		}

		pause.For(500 * time.Millisecond)
		require.Zero(t, pid.observedMailboxSize())

		require.NoError(t, actorSystem.Stop(ctx))
	})

	t.Run("With the queued messages counted across a restart", func(t *testing.T) {
		ctx := context.TODO()

		actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger), WithMetrics())
		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		blocking := NewMockMailboxBlockingActor()
		pid, err := actorSystem.Spawn(ctx, "restarted", blocking, WithLongLived())
		require.NoError(t, err)
		require.NotNil(t, pid)

		require.NoError(t, Tell(ctx, pid, new(testpb.TestSend)))
		<-blocking.entered

		const backlog = 3
		for range backlog {
			require.NoError(t, Tell(ctx, pid, new(testpb.TestSend)))
		}

		require.Eventually(t, func() bool {
			return pid.observedMailboxSize() == backlog
		}, time.Second, 10*time.Millisecond)

		// the restart tears the actor down at once but waits for the blocked turn
		// before it re-initializes the actor; the backlog stays queued and counted
		// meanwhile, because a restart keeps the mailbox
		restarted := make(chan error, 1)
		go func() { restarted <- pid.Restart(ctx) }()

		require.Eventually(t, func() bool {
			return !pid.IsRunning()
		}, time.Second, 10*time.Millisecond)
		require.EqualValues(t, backlog, pid.observedMailboxSize())

		close(blocking.release)
		require.NoError(t, <-restarted)

		// the new incarnation handles the backlog, and both counters kept
		// counting across the restart
		require.Eventually(t, func() bool {
			return pid.observedMailboxSize() == 0
		}, time.Second, 10*time.Millisecond)
		require.EqualValues(t, 1+backlog, pid.mailboxEnqueued.Load())
		require.EqualValues(t, 1+backlog, pid.mailboxDequeued.Load())

		require.NoError(t, actorSystem.Stop(ctx))
	})

	t.Run("With a negative difference clamped at zero", func(t *testing.T) {
		// the two counters are read one after the other, so the consumer can
		// advance between the loads and the difference dip below zero for an
		// instant. The reported reading never does.
		pid := new(PID)
		pid.mailboxDequeued.Store(1)
		require.Zero(t, pid.observedMailboxSize())
	})

	t.Run("With metrics disabled the counters stay untouched", func(t *testing.T) {
		ctx := context.TODO()

		actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		blocking := NewMockMailboxBlockingActor()
		pid, err := actorSystem.Spawn(ctx, "unmetered", blocking, WithLongLived())
		require.NoError(t, err)
		require.NotNil(t, pid)

		require.False(t, pid.metricsEnabled)

		require.NoError(t, Tell(ctx, pid, new(testpb.TestSend)))
		<-blocking.entered

		for range 5 {
			require.NoError(t, Tell(ctx, pid, new(testpb.TestSend)))
		}

		// the messages are queued, but nothing counts them without metrics.
		pause.For(500 * time.Millisecond)
		require.Zero(t, pid.mailboxEnqueued.Load())
		require.Zero(t, pid.mailboxDequeued.Load())

		close(blocking.release)

		require.NoError(t, actorSystem.Stop(ctx))
	})
}

func TestShutdownPreservesSpawnTimeConfiguration(t *testing.T) {
	t.Run("relocation stays disabled after shutdown", func(t *testing.T) {
		ctx := context.TODO()
		actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		parent, err := actorSystem.Spawn(ctx, "parent", NewMockActor(), WithLongLived(), WithRelocationDisabled())
		require.NoError(t, err)
		require.NotNil(t, parent)

		child, err := parent.SpawnChild(ctx, "child", NewMockActor(), WithLongLived(), WithRelocationDisabled())
		require.NoError(t, err)
		require.NotNil(t, child)
		require.False(t, child.IsRelocatable())

		// the teardown must not flip a spawn-time option: a stopped PID that is
		// still referenced (or still in the tree awaiting DeathWatch cleanup)
		// keeps reporting the configuration it was spawned with.
		require.NoError(t, child.Shutdown(ctx))
		require.False(t, child.IsRunning())
		require.False(t, child.IsRelocatable())

		require.NoError(t, parent.Shutdown(ctx))
		require.False(t, parent.IsRelocatable())

		require.NoError(t, actorSystem.Stop(ctx))
	})

	t.Run("singleton flag survives shutdown", func(t *testing.T) {
		ctx := context.TODO()
		sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))

		actorSystem := sys.(*actorSystem)
		pid, err := actorSystem.configPID(ctx, "singleton", NewMockActor(), WithLongLived(), withSingleton(&singletonSpec{}))
		require.NoError(t, err)
		require.NotNil(t, pid)
		require.True(t, pid.IsSingleton())

		require.NoError(t, pid.Shutdown(ctx))
		require.False(t, pid.IsRunning())
		require.True(t, pid.IsSingleton())

		require.NoError(t, sys.Stop(ctx))
	})
}

func TestRestartPreservesSpawnTimeConfiguration(t *testing.T) {
	t.Run("relocation stays disabled after restart when disabled during spawning", func(t *testing.T) {
		ctx := context.TODO()
		actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		parent, err := actorSystem.Spawn(ctx, "parent", NewMockActor(), WithLongLived(), WithRelocationDisabled())
		require.NoError(t, err)
		require.NotNil(t, parent)

		// child actors are not relocatable
		child, err := parent.SpawnChild(ctx, "child", NewMockActor(), WithLongLived())
		require.NoError(t, err)
		require.NotNil(t, child)
		require.False(t, child.IsRelocatable())

		require.NoError(t, child.Restart(ctx))
		require.True(t, child.IsRunning())
		require.False(t, child.IsRelocatable())

		require.NoError(t, parent.Shutdown(ctx))
		require.False(t, parent.IsRelocatable())

		require.NoError(t, actorSystem.Stop(ctx))
	})

	t.Run("relocation stays enabled after restart when enabled during spawning", func(t *testing.T) {
		ctx := context.TODO()
		actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		parent, err := actorSystem.Spawn(ctx, "parent", NewMockActor(), WithLongLived())
		require.NoError(t, err)
		require.NotNil(t, parent)
		require.True(t, parent.IsRelocatable())

		require.NoError(t, parent.Restart(ctx))
		require.True(t, parent.IsRunning())
		require.True(t, parent.IsRelocatable())

		require.NoError(t, actorSystem.Stop(ctx))
	})
}

// TestPostStartIsTheFirstMessage pins the lifecycle rule behind issue 1422:
// an incarnation handles its own PostStart before any other message, even a
// control message that reaches it first.
func TestPostStartIsTheFirstMessage(t *testing.T) {
	t.Run("With a control and a user message sent before the turn", func(t *testing.T) {
		ctx := context.Background()
		actorSystem := startPostStartTestSystem(t)
		actor := NewMockLifecycleOrderActor()

		pid, err := actorSystem.Spawn(ctx, "actor", actor)
		require.NoError(t, err)
		require.Equal(t, "PostStart", nextHandled(t, actor))

		// Arm the PostStart of a new incarnation as init does, then let a
		// Terminated, which rides the priority system queue, and a user
		// message trigger the turn before PostStart is fired.
		pid.armPostStart(ctx)
		require.NoError(t, Tell(ctx, pid, NewTerminated(pid.Path())))
		require.NoError(t, Tell(ctx, pid, new(testpb.TestSend)))

		require.Equal(t, "PostStart", nextHandled(t, actor))
		require.Equal(t, "Terminated", nextHandled(t, actor))
		require.Equal(t, "TestSend", nextHandled(t, actor))
		require.Nil(t, pid.postStart.Load())
		require.NoError(t, actorSystem.Stop(ctx))
	})

	t.Run("With PostStart armed while a turn is in flight", func(t *testing.T) {
		// A restart can arm PostStart while a worker is still inside a turn
		// of the actor. The turn must handle it before it ends, so nothing
		// pushed meanwhile runs ahead of it.
		ctx := context.Background()
		actorSystem := startPostStartTestSystem(t)
		gate := make(chan types.Unit)
		actor := NewMockParkedLifecycleOrderActor(gate)

		pid, err := actorSystem.Spawn(ctx, "actor", actor)
		require.NoError(t, err)
		require.Equal(t, "PostStart", nextHandled(t, actor))

		// The first message parks the turn; the next two wait in their
		// queues. PostStart is armed while the turn is parked.
		require.NoError(t, Tell(ctx, pid, new(testpb.TestSend)))
		require.Equal(t, "TestSend", nextHandled(t, actor))
		pid.armPostStart(ctx)
		require.NoError(t, Tell(ctx, pid, NewTerminated(pid.Path())))
		require.NoError(t, Tell(ctx, pid, new(testpb.TestSend)))
		close(gate)

		require.Equal(t, "PostStart", nextHandled(t, actor))
		require.Equal(t, "Terminated", nextHandled(t, actor))
		require.Equal(t, "TestSend", nextHandled(t, actor))
		require.Nil(t, pid.postStart.Load())
		require.NoError(t, actorSystem.Stop(ctx))
	})

	t.Run("With a child stopped before the parent's first turn", func(t *testing.T) {
		// One processor keeps the dispatcher from running the parent's first
		// turn while the test spawns and stops the child.
		singleProcessor(t)
		ctx := context.Background()
		actorSystem := startPostStartTestSystem(t)
		parent := NewMockLifecycleOrderActor()

		parentPID, err := actorSystem.Spawn(ctx, "parent", parent)
		require.NoError(t, err)

		childPID, err := parentPID.SpawnChild(ctx, "child", NewMockActor())
		require.NoError(t, err)
		require.NoError(t, childPID.Shutdown(ctx))

		require.Equal(t, "PostStart", nextHandled(t, parent))
		require.Equal(t, "Terminated", nextHandled(t, parent))
		require.NoError(t, actorSystem.Stop(ctx))
	})

	t.Run("With a restart", func(t *testing.T) {
		ctx := context.Background()
		actorSystem := startPostStartTestSystem(t)
		actor := NewMockLifecycleOrderActor()

		pid, err := actorSystem.Spawn(ctx, "actor", actor)
		require.NoError(t, err)
		require.Equal(t, "PostStart", nextHandled(t, actor))

		require.NoError(t, pid.Restart(ctx))
		require.Equal(t, "PostStart", nextHandled(t, actor))
		require.NoError(t, Tell(ctx, pid, new(testpb.TestSend)))
		require.Equal(t, "TestSend", nextHandled(t, actor))
		require.NoError(t, actorSystem.Stop(ctx))
	})
}

// TestDoReceiveRefusesRemoteOverflowOnBoundedMailbox pins the remote
// delivery refusal: a message that arrived over remoting for an actor whose
// blocking BoundedMailbox is full is refused at once with a dead letter and
// repays its credit share, instead of blocking the goroutine that delivers
// it. A remote message that finds room is queued and keeps its share until
// the actor dequeues it.
func TestDoReceiveRefusesRemoteOverflowOnBoundedMailbox(t *testing.T) {
	ctx := context.TODO()

	sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, sys.Start(ctx))
	t.Cleanup(func() { _ = sys.Stop(ctx) })

	const capacity = 2

	blocking := NewMockMailboxBlockingActor()
	pid, err := sys.Spawn(ctx, "blocking", blocking, WithLongLived(), WithMailbox(NewBoundedMailbox(capacity)))
	require.NoError(t, err)
	require.NotNil(t, pid)

	// park the actor on its first message so nothing is dequeued
	require.NoError(t, Tell(ctx, pid, new(testpb.TestSend)))
	<-blocking.entered

	// deliver through the remote tell handler, which marks the message as
	// remote and attaches its credit share
	deliverRemote := func() *dynaport.CreditShare {
		share := dynaport.DetachedCreditShare(1)
		require.NoError(t, sys.(*actorSystem).handleRemoteTellHeld(ctx, nil, pid, new(testpb.TestSend), share))
		return share
	}

	// fill the mailbox through the remote path: a queued message keeps its share
	queued := make([]*dynaport.CreditShare, 0, capacity)
	for range capacity {
		queued = append(queued, deliverRemote())
	}

	require.EqualValues(t, capacity, pid.mailbox.Len())

	for _, share := range queued {
		assert.False(t, share.Released(), "a queued message keeps its share until it is dequeued")
	}

	// the overflow is refused at once: no block, share repaid, dead letter
	var refused *dynaport.CreditShare
	delivered := make(chan struct{})

	go func() {
		refused = deliverRemote()
		close(delivered)
	}()

	select {
	case <-delivered:
	case <-time.After(time.Second):
		t.Fatal("remote delivery blocked on a full BoundedMailbox")
	}

	assert.True(t, refused.Released(), "a refused message must repay its share immediately")
	require.EqualValues(t, capacity, pid.mailbox.Len())
	require.Eventually(t, func() bool {
		return sys.Metric(ctx).DeadlettersCount() == 1
	}, time.Second, 10*time.Millisecond)

	// the queued messages drain once the actor resumes and repay their shares
	close(blocking.release)

	require.Eventually(t, func() bool {
		for _, share := range queued {
			if !share.Released() {
				return false
			}
		}
		return true
	}, time.Second, 10*time.Millisecond)
}

// TestRestartReplaysReentrancyStash pins that a restart keeps the messages a
// StashNonReentrant request stashed before the restart, as it keeps every
// queued message: the new incarnation handles them, in order, after its
// PostStart, instead of leaving them in the stash box until some later
// blocking request happens to complete.
func TestRestartReplaysReentrancyStash(t *testing.T) {
	sys, ctx := newReentrancySystem(t)

	// a target that never answers keeps the requester paused
	target := spawnReentrancyActor(t, sys, ctx, "stash-restart-target", func(*ReceiveContext) {})

	events := make(chan string, 10)

	requester := spawnReentrancyActor(t, sys, ctx, "stash-restart-requester", func(rctx *ReceiveContext) {
		switch msg := rctx.Message().(type) {
		case *PostStart:
			events <- "poststart"
		case *testpb.TestWait:
			rctx.Request(target, msg, WithRequestTimeout(10*time.Second))
		case *testpb.TestLog:
			events <- msg.GetText()
		}
	}, WithReentrancy(reentrancy.New(reentrancy.WithMode(reentrancy.StashNonReentrant))))

	require.Equal(t, "poststart", <-events, "the first incarnation starts")

	// pause the requester on a request, then queue two messages behind it
	require.NoError(t, Tell(ctx, requester, testpb.TestWait_builder{Duration: 1}.Build()))
	require.NoError(t, Tell(ctx, requester, testpb.TestLog_builder{Text: "first"}.Build()))
	require.NoError(t, Tell(ctx, requester, testpb.TestLog_builder{Text: "second"}.Build()))

	require.Eventually(t, func() bool {
		state := requester.stashState.Load()
		return state != nil && state.size.Load() == 2
	}, 2*time.Second, 10*time.Millisecond, "both messages must be stashed behind the pause")

	require.NoError(t, requester.Restart(ctx))

	var received []string

	require.Eventually(t, func() bool {
		for {
			select {
			case event := <-events:
				received = append(received, event)
			default:
				return len(received) == 3
			}
		}
	}, 2*time.Second, 10*time.Millisecond, "the new incarnation must handle PostStart and both stashed messages, got %v", received)

	assert.Equal(t, []string{"poststart", "first", "second"}, received)

	state := requester.stashState.Load()
	require.NotNil(t, state)
	assert.True(t, state.box.IsEmpty(), "the stash is empty after the replay")
}

// TestRestartKeepsExplicitStash pins the other side of the restart replay:
// the stash box is shared with WithStashing, and a stash the actor made on
// its own, with no blocking request in flight, is not replayed by a restart.
// It stays for the new incarnation to unstash when it decides to.
func TestRestartKeepsExplicitStash(t *testing.T) {
	sys, ctx := newReentrancySystem(t)

	events := make(chan string, 10)

	stasher := spawnReentrancyActor(t, sys, ctx, "explicit-stasher", func(rctx *ReceiveContext) {
		switch msg := rctx.Message().(type) {
		case *PostStart:
			events <- "poststart"
		case *testpb.TestLog:
			events <- msg.GetText()
			rctx.Stash()
		}
	}, WithStashing())

	require.Equal(t, "poststart", <-events, "the first incarnation starts")

	require.NoError(t, Tell(ctx, stasher, testpb.TestLog_builder{Text: "first"}.Build()))
	require.NoError(t, Tell(ctx, stasher, testpb.TestLog_builder{Text: "second"}.Build()))
	require.Equal(t, "first", <-events)
	require.Equal(t, "second", <-events)

	require.Eventually(t, func() bool {
		state := stasher.stashState.Load()
		return state != nil && state.size.Load() == 2
	}, 2*time.Second, 10*time.Millisecond, "both messages must be stashed")

	require.NoError(t, stasher.Restart(ctx))
	require.Equal(t, "poststart", <-events, "the new incarnation starts")

	// nothing is replayed: the stash keeps both messages and the actor
	// handles none of them
	pause.For(200 * time.Millisecond)

	select {
	case event := <-events:
		t.Fatalf("a restart must not replay an explicit stash, handled %q", event)
	default:
	}

	state := stasher.stashState.Load()
	require.NotNil(t, state)
	assert.EqualValues(t, 2, state.size.Load())
}

// TestRestartReplayKeepsOrderUnderRePause pins the order of the replay when
// the replayed messages themselves pause the actor again, which is the normal
// case for a StashNonReentrant actor: each replayed message issues a request,
// and the ones behind it are stashed again until the reply. The new
// incarnation must still handle every message in its original order.
func TestRestartReplayKeepsOrderUnderRePause(t *testing.T) {
	const messages = 300

	sys, ctx := newReentrancySystem(t)

	// the target answers only once the gate opens, so the first request
	// keeps the requester paused until the restart
	gate := make(chan struct{})
	target := spawnReentrancyActor(t, sys, ctx, "order-target", func(rctx *ReceiveContext) {
		if _, ok := rctx.Message().(*testpb.TestWait); ok {
			<-gate
			rctx.Response(new(testpb.Reply))
		}
	})

	events := make(chan uint64, messages+8)

	requester := spawnReentrancyActor(t, sys, ctx, "order-requester", func(rctx *ReceiveContext) {
		switch msg := rctx.Message().(type) {
		case *PostStart:
			events <- 0
		case *testpb.TestWait:
			events <- msg.GetDuration()
			rctx.Request(target, msg, WithRequestTimeout(30*time.Second))
		}
	}, WithReentrancy(reentrancy.New(reentrancy.WithMode(reentrancy.StashNonReentrant))))

	require.EqualValues(t, 0, <-events, "the first incarnation starts")

	for seq := uint64(1); seq <= messages; seq++ {
		require.NoError(t, Tell(ctx, requester, testpb.TestWait_builder{Duration: seq}.Build()))
	}

	require.EqualValues(t, 1, <-events, "the first message pauses the requester")
	require.Eventually(t, func() bool {
		state := requester.stashState.Load()
		return state != nil && state.size.Load() == messages-1
	}, 5*time.Second, 10*time.Millisecond, "every other message must be stashed behind the pause")

	require.NoError(t, requester.Restart(ctx))
	close(gate)

	require.EqualValues(t, 0, <-events, "the new incarnation starts")

	for want := uint64(2); want <= messages; want++ {
		select {
		case got := <-events:
			require.Equal(t, want, got, "the replayed messages must keep their order")
		case <-time.After(10 * time.Second):
			t.Fatalf("message %d was never handled by the new incarnation", want)
		}
	}
}

// TestRestartReplaysExplicitStashWithBlockingRequest pins the decision taken
// for the shared stash box: when a blocking request was in flight at the
// restart, the whole box is replayed, a message the actor stashed on its own
// included, as the completion of the last blocking request replays it too.
func TestRestartReplaysExplicitStashWithBlockingRequest(t *testing.T) {
	sys, ctx := newReentrancySystem(t)

	target := spawnReentrancyActor(t, sys, ctx, "mixed-target", func(*ReceiveContext) {})

	events := make(chan string, 10)
	var stashedExplicitly atomic.Bool

	stasher := spawnReentrancyActor(t, sys, ctx, "mixed-stasher", func(rctx *ReceiveContext) {
		switch msg := rctx.Message().(type) {
		case *PostStart:
			events <- "poststart"
		case *testpb.TestWait:
			rctx.Request(target, msg, WithRequestTimeout(10*time.Second))
		case *testpb.TestLog:
			// the first incarnation sets the explicit message aside on its own
			if msg.GetText() == "explicit" && stashedExplicitly.CompareAndSwap(false, true) {
				rctx.Stash()
				return
			}
			events <- msg.GetText()
		}
	}, WithStashing(), WithReentrancy(reentrancy.New(reentrancy.WithMode(reentrancy.StashNonReentrant))))

	require.Equal(t, "poststart", <-events)

	require.NoError(t, Tell(ctx, stasher, testpb.TestLog_builder{Text: "explicit"}.Build()))
	require.Eventually(t, func() bool { return stashedExplicitly.Load() }, 2*time.Second, 10*time.Millisecond)
	require.NoError(t, Tell(ctx, stasher, testpb.TestWait_builder{Duration: 1}.Build()))
	require.NoError(t, Tell(ctx, stasher, testpb.TestLog_builder{Text: "paused"}.Build()))

	require.Eventually(t, func() bool {
		state := stasher.stashState.Load()
		return state != nil && state.size.Load() == 2
	}, 2*time.Second, 10*time.Millisecond, "the explicit message and the paused one must both be stashed")

	require.NoError(t, stasher.Restart(ctx))

	var received []string

	require.Eventually(t, func() bool {
		for {
			select {
			case event := <-events:
				received = append(received, event)
			default:
				return len(received) == 3
			}
		}
	}, 2*time.Second, 10*time.Millisecond, "got %v", received)

	assert.Equal(t, []string{"poststart", "explicit", "paused"}, received)
}

// TestStopAbandonsStash pins that a terminal stop drops the stash as it drops
// the mailbox: an actor restarted later under the same name must not meet
// the messages its dead incarnation had set aside, while its stash buffer
// stays usable.
func TestStopAbandonsStash(t *testing.T) {
	sys, ctx := newReentrancySystem(t)

	events := make(chan string, 10)

	stasher := spawnReentrancyActor(t, sys, ctx, "stop-stasher", func(rctx *ReceiveContext) {
		switch msg := rctx.Message().(type) {
		case *PostStart:
			events <- "poststart"
		case *testpb.TestLog:
			events <- msg.GetText()
			rctx.Stash()
		}
	}, WithStashing())

	require.Equal(t, "poststart", <-events)

	require.NoError(t, Tell(ctx, stasher, testpb.TestLog_builder{Text: "first"}.Build()))
	require.NoError(t, Tell(ctx, stasher, testpb.TestLog_builder{Text: "second"}.Build()))
	require.Equal(t, "first", <-events)
	require.Equal(t, "second", <-events)

	require.Eventually(t, func() bool {
		state := stasher.stashState.Load()
		return state != nil && state.size.Load() == 2
	}, 2*time.Second, 10*time.Millisecond, "both messages must be stashed")

	require.NoError(t, stasher.Shutdown(ctx))

	state := stasher.stashState.Load()
	require.NotNil(t, state, "the stash buffer survives the stop")
	assert.True(t, state.box.IsEmpty(), "a terminal stop abandons the stashed messages")

	// a restart of the stopped actor starts a fresh incarnation that meets
	// none of the abandoned messages, and can stash again
	require.NoError(t, stasher.Restart(ctx))
	require.Equal(t, "poststart", <-events)

	require.NoError(t, Tell(ctx, stasher, testpb.TestLog_builder{Text: "third"}.Build()))
	require.Equal(t, "third", <-events)

	require.Eventually(t, func() bool {
		return stasher.stashState.Load().size.Load() == 1
	}, 2*time.Second, 10*time.Millisecond, "the new incarnation stashes into a buffer that holds only its own message")

	select {
	case event := <-events:
		t.Fatalf("the new incarnation must not meet an abandoned message, handled %q", event)
	default:
	}
}

// TestPIDDeliverTell verifies the one path every Tell takes, on the default
// mailbox, on each built-in one and on a user's own: what the mailbox is given,
// when the actor is scheduled, and the messages that take the general path.
func TestPIDDeliverTell(t *testing.T) {
	sender := &PID{}
	message := new(testpb.TestSend)

	mailboxes := builtInMailboxes(4)
	mailboxes["default"] = func() Mailbox { return nil }
	mailboxes["user's own"] = func() Mailbox { return &MockCountingMailbox{BoundedMailbox: NewBoundedMailbox(4)} }

	for name, newMailbox := range mailboxes {
		newPID := func(pool *dispatcher) *PID {
			if mailbox := newMailbox(); mailbox != nil {
				return newCustomMailboxTestPID(pool, mailbox)
			}

			return newDispatchTestPID(pool)
		}

		t.Run(name+" stores the message and schedules the idle actor", func(t *testing.T) {
			pool := newDispatcher(2, dispatcherThroughput)
			pid := newPID(pool)

			pid.deliverTell(context.Background(), sender, message, nil)
			require.Equal(t, dispatchScheduled, pid.schedState.Load())
			require.Equal(t, 1, pool.readyQueue.globalLen())

			received := dequeueContext(pid.mailbox)
			require.Same(t, message, received.Message())
			require.Same(t, sender, received.Sender())
			require.Nil(t, dequeueContext(pid.mailbox))
		})

		t.Run(name+" does not schedule an actor already scheduled", func(t *testing.T) {
			pool := newDispatcher(2, dispatcherThroughput)
			pid := newPID(pool)
			require.True(t, pid.schedState.TrySchedule())

			pid.deliverTell(context.Background(), sender, message, nil)
			require.Zero(t, pool.readyQueue.globalLen())
			require.False(t, pid.mailbox.IsEmpty())
		})

		t.Run(name+" detaches a cancelable context", func(t *testing.T) {
			pid := newPID(newDispatcher(2, dispatcherThroughput))
			ctx, cancel := context.WithCancel(context.WithValue(context.Background(), mailboxTestCtxKey{}, "v"))
			pid.deliverTell(ctx, sender, message, nil)
			cancel()

			received := dequeueContext(pid.mailbox)
			require.NoError(t, received.Context().Err())
			require.Nil(t, received.Context().Done())
			require.Equal(t, "v", received.Context().Value(mailboxTestCtxKey{}))
		})

		t.Run(name+" counts the message for the mailbox size metric", func(t *testing.T) {
			pid := newPID(newDispatcher(2, dispatcherThroughput))
			pid.metricsEnabled = true

			pid.deliverTell(context.Background(), sender, message, nil)
			require.Equal(t, int64(1), pid.mailboxEnqueued.Load())
		})

		t.Run(name+" leaves a control message to the system queue", func(t *testing.T) {
			pid := newPID(newDispatcher(2, dispatcherThroughput))

			pid.deliverTell(context.Background(), sender, new(PoisonPill), nil)
			require.True(t, pid.mailbox.IsEmpty())
			require.False(t, pid.systemQueue.isEmpty())
			require.Equal(t, dispatchScheduled, pid.schedState.Load())
		})

		t.Run(name+" refuses a message while the system stops", func(t *testing.T) {
			pid := newPID(newDispatcher(2, dispatcherThroughput))
			system := &actorSystem{}
			system.shuttingDown.Store(true)
			pid.actorSystem = system

			pid.deliverTell(context.Background(), sender, message, nil)
			require.True(t, pid.mailbox.IsEmpty())
			require.Equal(t, dispatchIdle, pid.schedState.Load())
		})
	}

	t.Run("dead-letters a message the mailbox refuses", func(t *testing.T) {
		system, ctx := newReentrancySystem(t)
		consumer, err := system.Subscribe()
		require.NoError(t, err)

		mailbox := NewBoundedMailbox(2)
		pid := spawnReentrancyActor(t, system, ctx, "refusing", func(*ReceiveContext) {}, WithMailbox(mailbox))
		mailbox.Dispose()

		pid.deliverTell(ctx, system.NoSender(), message, nil)
		require.Eventually(t, func() bool {
			for event := range consumer.Iterator() {
				if letter, ok := event.Payload().(*Deadletter); ok && letter.Message() == any(message) {
					return letter.Reason() == errors.ErrMailboxDisposed.Error()
				}
			}

			return false
		}, 2*time.Second, 5*time.Millisecond)
	})
}

// TestPIDDeliverTellDoesNotAllocate verifies that a Tell allocates nothing,
// whichever mailbox the actor has.
func TestPIDDeliverTellDoesNotAllocate(t *testing.T) {
	mailboxes := builtInMailboxes(4)
	mailboxes["default"] = func() Mailbox { return nil }
	mailboxes["user's own"] = func() Mailbox { return &MockCountingMailbox{BoundedMailbox: NewBoundedMailbox(4)} }

	for name, newMailbox := range mailboxes {
		t.Run(name, func(t *testing.T) {
			pool := newDispatcher(2, dispatcherThroughput)
			pid := newDispatchTestPID(pool)
			if mailbox := newMailbox(); mailbox != nil {
				pid = newCustomMailboxTestPID(pool, mailbox)
			}

			require.True(t, pid.schedState.TrySchedule())
			ctx, sender, message := context.Background(), &PID{}, new(testpb.TestSend)
			sender.address = address.New("sender", "system", "127.0.0.1", 0)
			sender.path = newPath(sender.address)

			require.Zero(t, testing.AllocsPerRun(1000, func() {
				pid.deliverTell(ctx, sender, message, nil)
				if _, ok := pid.mailbox.Dequeue(); !ok {
					t.Fatal("the message is missing")
				}
			}))
		})
	}
}

// TestActorHandlesOneMessageAtATime verifies, on every mailbox, that an actor
// never handles two messages at once and loses none, whether they are sent with
// Tell or Ask, from outside or from the turns of other actors. The bounded
// mailbox is smaller than the load, so its senders block, workers included: the
// actor must still get a worker to make room (see readyQueue.endSearch).
func TestActorHandlesOneMessageAtATime(t *testing.T) {
	const (
		senders  = 3
		messages = 500
	)

	mailboxes := builtInMailboxes(1 << 13)
	mailboxes["BoundedMailbox"] = func() Mailbox { return NewBoundedMailbox(64) }
	mailboxes["user's own"] = func() Mailbox { return &MockCountingMailbox{BoundedMailbox: NewBoundedMailbox(1 << 13)} }
	mailboxes["default"] = func() Mailbox { return nil }

	for name, newMailbox := range mailboxes {
		t.Run(name, func(t *testing.T) {
			system, ctx := newReentrancySystem(t)
			exclusive := &MockExclusiveActor{expected: 3 * senders * messages, done: make(chan struct{})}

			var opts []SpawnOption
			if mailbox := newMailbox(); mailbox != nil {
				opts = append(opts, WithMailbox(mailbox))
			}

			target, err := system.Spawn(ctx, "exclusive", exclusive, opts...)
			require.NoError(t, err)

			var group errgroup.Group
			for i := range senders {
				relay := spawnReentrancyActor(t, system, ctx, fmt.Sprintf("relay-%d", i), func(rctx *ReceiveContext) {
					if message, ok := rctx.Message().(*testpb.TestSend); ok {
						rctx.Tell(target, message)
					}
				})

				for _, send := range []func() error{
					func() error { return Tell(ctx, target, new(testpb.TestSend)) },
					func() error { return Tell(ctx, relay, new(testpb.TestSend)) },
					func() error {
						_, err := Ask(ctx, target, new(testpb.TestReply), 10*time.Second)
						return err
					},
				} {
					group.Go(func() error {
						for range messages {
							if err := send(); err != nil {
								return err
							}
						}

						return nil
					})
				}
			}

			require.NoError(t, group.Wait())
			select {
			case <-exclusive.done:
			case <-time.After(10 * time.Second):
				t.Fatal("the actor did not handle every message")
			}

			require.False(t, exclusive.overlapped.Load())
		})
	}
}

// TestPIDScheduleFrom verifies where an actor made ready by a send is
// scheduled: on the sending turn's worker when it belongs to the actor's own
// dispatcher, and on the dispatcher's shared queue otherwise.
func TestPIDScheduleFrom(t *testing.T) {
	t.Run("on the worker of the sending turn", func(t *testing.T) {
		d := newDispatcher(2, dispatcherThroughput)
		pid := newDispatchTestPID(d)

		pid.scheduleFrom(d.workers[1])
		require.Same(t, pid, d.readyQueue.locals[1].popRunnext(), "the actor is the turn worker's next actor")
		require.Zero(t, d.readyQueue.locals[1].length())
		require.Zero(t, d.readyQueue.globalLen())
	})

	t.Run("on its own dispatcher for a worker of another one", func(t *testing.T) {
		d := newDispatcher(2, dispatcherThroughput)
		other := newDispatcher(2, dispatcherThroughput)
		pid := newDispatchTestPID(d)

		pid.scheduleFrom(other.workers[0])
		require.Zero(t, other.readyQueue.locals[0].length())
		require.Equal(t, 1, d.readyQueue.globalLen())
	})

	t.Run("on its own dispatcher without a sending turn", func(t *testing.T) {
		d := newDispatcher(2, dispatcherThroughput)
		pid := newDispatchTestPID(d)

		pid.scheduleFrom(nil)
		require.Equal(t, 1, d.readyQueue.globalLen())
	})
}

// TestPIDTellToACustomMailbox verifies that a Tell to an idle actor with a
// custom mailbox schedules it as one on the default mailbox: on the worker of
// the sending turn, or on the dispatcher's shared queue without one.
func TestPIDTellToACustomMailbox(t *testing.T) {
	message := new(testpb.TestSend)

	for name, newMailbox := range builtInMailboxes(4) {
		t.Run(name+" from a turn", func(t *testing.T) {
			pool := newDispatcher(2, dispatcherThroughput)
			t.Cleanup(pool.signalStop)
			recipient := newCustomMailboxTestPID(pool, newMailbox())

			require.NoError(t, (&PID{}).tell(context.Background(), recipient, message, pool.workers[1]))
			require.Same(t, recipient, pool.readyQueue.locals[1].popRunnext(), "the recipient is the turn worker's next actor")
			require.Zero(t, pool.readyQueue.globalLen())
			require.Equal(t, dispatchScheduled, recipient.schedState.Load())
			require.Same(t, message, dequeueContext(recipient.mailbox).Message())
		})

		t.Run(name+" outside a turn", func(t *testing.T) {
			pool := newDispatcher(2, dispatcherThroughput)
			t.Cleanup(pool.signalStop)
			recipient := newCustomMailboxTestPID(pool, newMailbox())

			require.NoError(t, (&PID{}).tell(context.Background(), recipient, message, nil))
			require.Equal(t, 1, pool.readyQueue.globalLen())
			require.Same(t, message, dequeueContext(recipient.mailbox).Message())
		})
	}

	t.Run("does not schedule an actor already scheduled", func(t *testing.T) {
		pool := newDispatcher(2, dispatcherThroughput)
		t.Cleanup(pool.signalStop)
		recipient := newCustomMailboxTestPID(pool, NewUnboundedMailbox())
		require.True(t, recipient.schedState.TrySchedule())

		require.NoError(t, (&PID{}).tell(context.Background(), recipient, message, pool.workers[1]))
		require.False(t, pool.readyQueue.locals[1].runnextSet.Load())
		require.Zero(t, pool.readyQueue.globalLen())
		require.EqualValues(t, 1, recipient.mailbox.Len())
	})

	t.Run("goes through the Enqueue of a type that wraps a built-in mailbox", func(t *testing.T) {
		pool := newDispatcher(2, dispatcherThroughput)
		t.Cleanup(pool.signalStop)
		mailbox := &MockCountingMailbox{BoundedMailbox: NewBoundedMailbox(4)}
		recipient := newCustomMailboxTestPID(pool, mailbox)

		require.NoError(t, (&PID{}).tell(context.Background(), recipient, message, pool.workers[1]))
		require.EqualValues(t, 1, mailbox.enqueued.Load())
		require.Same(t, message, dequeueContext(mailbox).Message())
	})

	t.Run("hands a control message off instead", func(t *testing.T) {
		pool := newDispatcher(2, dispatcherThroughput)
		t.Cleanup(pool.signalStop)
		recipient := newCustomMailboxTestPID(pool, NewUnboundedMailbox())

		require.NoError(t, (&PID{}).tell(context.Background(), recipient, new(PoisonPill), pool.workers[1]))
		require.False(t, pool.readyQueue.locals[1].runnextSet.Load())
		require.Equal(t, 1, pool.readyQueue.globalLen())
		require.True(t, recipient.mailbox.IsEmpty())
		require.False(t, recipient.systemQueue.isEmpty())
	})

	t.Run("does not schedule the actor for a refused message", func(t *testing.T) {
		pool := newDispatcher(2, dispatcherThroughput)
		t.Cleanup(pool.signalStop)
		mailbox := NewBoundedMailbox(2)
		mailbox.Dispose()
		recipient := newCustomMailboxTestPID(pool, mailbox)

		require.NoError(t, (&PID{}).tell(context.Background(), recipient, message, pool.workers[1]))
		require.False(t, pool.readyQueue.locals[1].runnextSet.Load())
		require.Equal(t, dispatchIdle, recipient.schedState.Load())
	})
}

// TestSendFromATurnHandsOffBeforeWaitingForRoom verifies that a Tell and an Ask
// made from a turn into a full BoundedMailbox hand the actor the turn readied to
// another worker before they wait: that actor may be the one that has to make
// room.
func TestSendFromATurnHandsOffBeforeWaitingForRoom(t *testing.T) {
	t.Run("Tell", func(t *testing.T) {
		pool := newDispatcher(2, dispatcherThroughput)
		t.Cleanup(pool.signalStop)
		mailbox := newFullBoundedMailbox(t)
		recipient := newCustomMailboxTestPID(pool, mailbox)
		sender := newDispatchTestPID(pool)
		sender.turnWorker.Store(pool.workers[0])

		var err error
		returned := requireHandOffBeforeWaiting(t, pool, mailbox, func() {
			err = sender.tell(context.Background(), recipient, new(testpb.TestSend), pool.workers[0])
		})

		requireReturns(t, returned)
		require.NoError(t, err)
		require.EqualValues(t, 2, mailbox.Len())
	})

	t.Run("Ask", func(t *testing.T) {
		pool := newDispatcher(2, dispatcherThroughput)
		t.Cleanup(pool.signalStop)
		mailbox := newFullBoundedMailbox(t)
		recipient := newCustomMailboxTestPID(pool, mailbox)
		asker := newDispatchTestPID(pool)
		asker.turnWorker.Store(pool.workers[0])

		var reply any
		var err error
		returned := requireHandOffBeforeWaiting(t, pool, mailbox, func() {
			reply, err = asker.Ask(context.Background(), recipient, new(testpb.TestReply), time.Minute)
		})

		// the message left over from the full mailbox comes out first
		require.Eventually(t, func() bool {
			received := dequeueContext(mailbox)
			if received == nil || received.response == nil {
				return false
			}

			received.response <- new(testpb.Reply)
			return true
		}, 5*time.Second, time.Millisecond)

		requireReturns(t, returned)
		require.NoError(t, err)
		require.IsType(t, new(testpb.Reply), reply)
	})
}

// TestPIDCurrentWorker verifies that the turn's worker reads as nil for a nil
// PID and between turns.
func TestPIDCurrentWorker(t *testing.T) {
	var nilPID *PID
	require.Nil(t, nilPID.currentWorker())

	pid := &PID{}
	require.Nil(t, pid.currentWorker())

	w := &worker{}
	pid.turnWorker.Store(w)
	require.Same(t, w, pid.currentWorker())
}

// TestPIDTurnPublishesItsWorker verifies that a handler runs with its turn's
// worker published, that the worker is cleared once the turn gives the actor
// up, and that a Tell reaches the handler in that worker's
// turn context rather than in a pooled one.
func TestPIDTurnPublishesItsWorker(t *testing.T) {
	sys, ctx := newReentrancySystem(t)

	type observation struct {
		worker  *worker
		context *ReceiveContext
	}

	seen := make(chan observation, 1)
	pid := spawnReentrancyActor(t, sys, ctx, "turn-worker", func(rctx *ReceiveContext) {
		if _, ok := rctx.Message().(*testpb.TestSend); ok {
			seen <- observation{worker: rctx.Self().currentWorker(), context: rctx}
		}
	})

	require.NoError(t, Tell(ctx, pid, new(testpb.TestSend)))

	select {
	case got := <-seen:
		require.NotNil(t, got.worker, "a handler must see its turn's worker")
		require.Same(t, pid.dispatcher, got.worker.dispatcher)
		require.Same(t, &got.worker.turnContext, got.context, "a Tell must arrive in its worker's turn context")
	case <-time.After(5 * time.Second):
		t.Fatal("the message was never handled")
	}

	require.Eventually(t, func() bool {
		return pid.schedState.v.Load() == dispatchIdle && pid.currentWorker() == nil
	}, 5*time.Second, time.Millisecond, "the worker must be cleared when the turn ends")
}

// TestPIDTurnHandlesAnAskInTheTurnContext verifies, on every mailbox, that an Ask is
// handled in the worker's turn context with its reply route, and that the Tell
// after it finds none of that route left.
func TestPIDTurnHandlesAnAskInTheTurnContext(t *testing.T) {
	for name, newMailbox := range builtInMailboxes(4) {
		t.Run(name, func(t *testing.T) {
			d := newDispatcher(2, dispatcherThroughput)
			pid, sender := newCustomMailboxTestPID(d, newMailbox()), newDispatchTestPID(d)
			sender.address = address.New("sender", "system", "127.0.0.1", 0)
			sender.path = newPath(sender.address)
			pid.behaviorStack = newBehaviorStack()

			handled := 0
			pid.behaviorStack.Push(func(rctx *ReceiveContext) {
				handled++
				require.Same(t, &d.workers[0].turnContext, rctx)
				require.Same(t, sender, rctx.Sender())
				require.Same(t, pid, rctx.Self())

				if _, ok := rctx.Message().(*testpb.TestReply); ok {
					rctx.Response("answer")
					return
				}

				require.Nil(t, rctx.response)
				require.Zero(t, rctx.deadline)
			})

			ctx := context.Background()
			ask, response := newAskEnvelope(ctx, sender, new(testpb.TestReply), askDeadline(ctx, time.Minute))
			pid.doReceive(ask)
			pid.runTurn(d.workers[0])
			require.Equal(t, "answer", <-response)

			pid.doReceive(newTellEnvelope(ctx, sender, new(testpb.TestSend)))
			pid.runTurn(d.workers[0])
			require.Equal(t, 2, handled)
		})
	}
}

// TestPIDTurnNamesItselfAsTheReceiver verifies that a message names the actor
// that handles it even when its mailbox served another actor before.
func TestPIDTurnNamesItselfAsTheReceiver(t *testing.T) {
	for name, newMailbox := range builtInMailboxes(4) {
		t.Run(name, func(t *testing.T) {
			d := newDispatcher(2, dispatcherThroughput)
			mailbox, sender := newMailbox(), newDispatchTestPID(d)
			sender.address = address.New("sender", "system", "127.0.0.1", 0)
			sender.path = newPath(sender.address)

			for range 2 {
				pid := newCustomMailboxTestPID(d, mailbox)
				pid.behaviorStack = newBehaviorStack()

				var self *PID
				pid.behaviorStack.Push(func(rctx *ReceiveContext) { self = rctx.Self() })

				pid.deliverTell(context.Background(), sender, new(testpb.TestSend), nil)
				pid.runTurn(d.workers[0])
				require.Same(t, pid, self)
			}
		})
	}
}

// TestPIDYieldClearsTurnWorker verifies that a turn that spends its budget
// while another actor waits for its worker clears its worker before it yields
// the actor, so a send made by the next owner's turn never schedules on this
// worker, and that the yielded actor goes back on this worker's own ring,
// behind the one that waited.
func TestPIDYieldClearsTurnWorker(t *testing.T) {
	d := newDispatcher(2, 1)
	pid := newDispatchTestPID(d)
	pid.behaviorStack = newBehaviorStack()

	var during *worker
	handled := 0
	pid.behaviorStack.Push(func(rctx *ReceiveContext) {
		during = rctx.Self().currentWorker()
		handled++
	})

	mailbox := pid.mailbox.(*UnboundedMailbox)
	enqueueTell(mailbox, context.Background(), nil, new(testpb.TestSend))
	enqueueTell(mailbox, context.Background(), nil, new(testpb.TestSend))
	require.True(t, pid.schedState.TrySchedule())

	waiting := NewMockSchedulable(1)
	d.workers[0].reschedule(waiting)

	pid.runTurn(d.workers[0])

	require.Equal(t, 1, handled, "a budget of one handles one message")
	require.Same(t, d.workers[0], during, "the handler must see its turn's worker")
	require.Nil(t, pid.currentWorker(), "the worker must be cleared before the yield")
	require.Equal(t, dispatchScheduled, pid.schedState.v.Load())
	require.Equal(t, 2, d.readyQueue.locals[0].length())
	require.Same(t, waiting, d.readyQueue.locals[0].popFront().(*MockSchedulable), "the actor that waited runs first")
	require.False(t, pid.mailbox.IsEmpty())
}

// TestPIDTurnAtBudgetExhaustion verifies what a turn does when its budget is
// spent: with no actor waiting for its worker it keeps the actor and goes on
// with a new budget, and it yields as soon as one waits.
func TestPIDTurnAtBudgetExhaustion(t *testing.T) {
	t.Run("keeps the actor when nothing waits", func(t *testing.T) {
		d := newDispatcher(2, 1)
		pid := newDispatchTestPID(d)
		pid.behaviorStack = newBehaviorStack()

		var (
			workers []*worker
			starts  []int64
		)

		pid.behaviorStack.Push(func(rctx *ReceiveContext) {
			workers = append(workers, rctx.Self().currentWorker())
			starts = append(starts, d.readyQueue.locals[0].turnStart.Load())
			// the next budget must start measurably later
			pause.For(time.Millisecond)
		})

		mailbox := pid.mailbox.(*UnboundedMailbox)
		for range 3 {
			enqueueTell(mailbox, context.Background(), nil, new(testpb.TestSend))
		}

		require.True(t, pid.schedState.TrySchedule())

		pid.runTurn(d.workers[0])

		require.Len(t, workers, 3, "one turn handles every message, a budget of one at a time")
		for _, w := range workers {
			require.Same(t, d.workers[0], w, "the turn keeps its worker across budgets")
		}

		require.Greater(t, starts[1], starts[0], "each budget records the turn's start again")
		require.Greater(t, starts[2], starts[1], "each budget records the turn's start again")

		require.Nil(t, pid.currentWorker())
		require.Equal(t, dispatchIdle, pid.schedState.v.Load())
		require.Zero(t, d.readyQueue.locals[0].length(), "the actor never went back on the ring")
		require.Zero(t, d.readyQueue.globalLen())
		require.True(t, pid.mailbox.IsEmpty())
	})

	t.Run("yields once an actor waits", func(t *testing.T) {
		d := newDispatcher(2, 1)
		pid := newDispatchTestPID(d)
		pid.behaviorStack = newBehaviorStack()

		waiting := NewMockSchedulable(1)
		handled := 0
		pid.behaviorStack.Push(func(*ReceiveContext) {
			handled++
			if handled == 2 {
				// no worker of this unstarted dispatcher is parked, so the
				// actor goes on the global queue, which every worker serves
				d.schedule(waiting)
			}
		})

		mailbox := pid.mailbox.(*UnboundedMailbox)
		for range 3 {
			enqueueTell(mailbox, context.Background(), nil, new(testpb.TestSend))
		}

		require.True(t, pid.schedState.TrySchedule())

		pid.runTurn(d.workers[0])

		require.Equal(t, 2, handled, "the turn ends at the first budget spent while an actor waits")
		require.Nil(t, pid.currentWorker())
		require.Equal(t, dispatchScheduled, pid.schedState.v.Load())
		require.Equal(t, 1, d.readyQueue.locals[0].length(), "the yielded actor is on its worker's ring")
		require.Equal(t, 1, d.readyQueue.globalLen())
		require.False(t, pid.mailbox.IsEmpty())
	})
}

// TestPIDWithheldTurnTakenBackRepublishesItsWorker verifies that a turn that
// gives up an actor whose user messages wait, and takes it straight back for a
// PostStart armed meanwhile, publishes its worker again before it runs that
// PostStart, and clears it once it gives the actor up for good.
func TestPIDWithheldTurnTakenBackRepublishesItsWorker(t *testing.T) {
	d := newDispatcher(2, dispatcherThroughput)
	pid := newDispatchTestPID(d)
	pid.behaviorStack = newBehaviorStack()

	armPostStart := func() {
		received := getContext()
		received.open(newTellEnvelope(context.Background(), nil, new(PostStart)), pid)
		pid.postStart.Store(received)
		pid.setState(controlPendingState, true)
	}

	var seen []*worker
	pid.behaviorStack.Push(func(rctx *ReceiveContext) {
		seen = append(seen, rctx.Self().currentWorker())
		if len(seen) == 1 {
			// withhold the user messages and arm another PostStart, so the turn
			// gives the actor up and takes it back for that PostStart
			pid.setState(suspendedState, true)
			armPostStart()
		}
	})

	armPostStart()
	require.True(t, pid.schedState.TrySchedule())

	pid.runTurn(d.workers[0])

	require.Len(t, seen, 2, "both PostStarts must run in the turn")
	require.Same(t, d.workers[0], seen[0])
	require.Same(t, d.workers[0], seen[1], "the turn that took the actor back must publish its worker again")
	require.Nil(t, pid.currentWorker(), "the worker must be cleared once the turn gives the actor up")
	require.Equal(t, dispatchIdle, pid.schedState.v.Load())
}

// TestPIDMarkActivitySkipsRepeatedInstant verifies that markActivity records a
// new instant, and skips one already recorded, which a turn passes for each of
// its messages, without touching the passivation manager again.
func TestPIDMarkActivitySkipsRepeatedInstant(t *testing.T) {
	manager := newPassivationManager(log.DiscardLogger)
	manager.started.Store(true)
	pid := &PID{passivationManager: manager}

	at := time.Now()
	pid.markActivity(at)
	require.Equal(t, at.UnixNano(), pid.latestReceiveTimeNano.Load())
	require.Equal(t, at.UnixNano(), pid.lastPassivationTouch.Load())

	// clear the coalescing window: a store of the same instant would touch again
	pid.lastPassivationTouch.Store(0)
	pid.markActivity(at)
	require.Zero(t, pid.lastPassivationTouch.Load(), "a repeated instant must not touch the manager")

	later := at.Add(time.Duration(passivationTouchInterval))
	pid.markActivity(later)
	require.Equal(t, later.UnixNano(), pid.latestReceiveTimeNano.Load())
	require.Equal(t, later.UnixNano(), pid.lastPassivationTouch.Load())
}

func TestBuildChildSettings(t *testing.T) {
	system, err := NewActorSystem("TestSys")
	require.NoError(t, err)

	timeout := 2 * time.Second
	parent := newPIDAt(system, "parent", 1)
	parent.initMaxRetries.Store(4)
	parent.passivationManager = system.(*actorSystem).passivator

	t.Run("a child inherits the parent's wiring and the system's default supervisor", func(t *testing.T) {
		config := newSpawnConfig(WithInitTimeout(timeout))
		settings, options, err := parent.buildChildSettings(config)
		require.NoError(t, err)

		assert.Same(t, system, settings.actorSystem)
		assert.Same(t, system.(*actorSystem).dispatcher, settings.dispatcher)
		assert.Equal(t, 4, settings.initMaxRetries)
		assert.Equal(t, &timeout, settings.initTimeout)
		assert.Equal(t, parent.remoting, settings.remoting)
		assert.Same(t, parent.passivationManager, settings.passivationManager)
		assert.Same(t, system.(*actorSystem).getDefaultSupervisor(), settings.supervisor)
		assert.Nil(t, settings.mailbox)
		assert.True(t, settings.relocationDisabled)
		assert.Nil(t, options, "a default config adds no option")
	})

	t.Run("the child's own spawn options are kept", func(t *testing.T) {
		sup := supervisor.NewSupervisor()
		mailbox := NewUnboundedMailbox()
		strategy := passivation.NewLongLivedStrategy()
		dependency := NewMockDependency("id", "user", "email")
		config := newSpawnConfig(
			WithSupervisor(sup),
			WithMailbox(mailbox),
			WithPassivationStrategy(strategy),
			WithStashing(),
			WithReentrancy(reentrancy.New(reentrancy.WithMode(reentrancy.AllowAll))),
			WithDependencies(dependency),
		)
		settings, options, err := parent.buildChildSettings(config)
		require.NoError(t, err)

		assert.Same(t, sup, settings.supervisor)
		assert.Same(t, mailbox, settings.mailbox)
		assert.Same(t, strategy, settings.passivationStrategy)
		require.Len(t, options, 3, "stash, reentrancy and dependencies travel as options")

		child := &PID{}
		for _, option := range options {
			option(child)
		}

		assert.NotNil(t, child.stashState.Load())
		assert.NotNil(t, child.reentrancy.Load())
		assert.Equal(t, dependency, child.Dependency("id"))
	})
}

func TestInitRetriesPreStart(t *testing.T) {
	newSystem := func(t *testing.T, retries int) ActorSystem {
		t.Helper()
		system, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger), WithActorInitMaxRetries(retries))
		require.NoError(t, err)
		require.NoError(t, system.Start(context.Background()))
		t.Cleanup(func() { _ = system.Stop(context.Background()) })
		return system
	}

	t.Run("a PreStart that succeeds runs once", func(t *testing.T) {
		system := newSystem(t, 5)
		actor := &MockFlakyPreStartActor{}
		pid, err := system.Spawn(context.Background(), "once", actor)
		require.NoError(t, err)
		require.True(t, pid.IsRunning())
		assert.EqualValues(t, 1, actor.attempts.Load())
	})

	t.Run("a failing PreStart is retried until it succeeds", func(t *testing.T) {
		system := newSystem(t, 5)
		actor := &MockFlakyPreStartActor{failures: 2}
		pid, err := system.Spawn(context.Background(), "flaky", actor)
		require.NoError(t, err)
		require.True(t, pid.IsRunning())
		assert.EqualValues(t, 3, actor.attempts.Load())
	})

	t.Run("the attempts are bounded by the init retries and the last error is reported", func(t *testing.T) {
		system := newSystem(t, 3)
		actor := &MockFlakyPreStartActor{failures: 10}
		_, err := system.Spawn(context.Background(), "exhausted", actor)
		require.ErrorIs(t, err, errors.ErrInitFailure)
		assert.ErrorContains(t, err, "pre-start attempt 3 failed")
		assert.EqualValues(t, 3, actor.attempts.Load())
	})

	t.Run("one init retry means one attempt", func(t *testing.T) {
		system := newSystem(t, 1)
		actor := &MockFlakyPreStartActor{failures: 10}
		_, err := system.Spawn(context.Background(), "single", actor)
		require.ErrorIs(t, err, errors.ErrInitFailure)
		assert.ErrorContains(t, err, "pre-start attempt 1 failed")
		assert.EqualValues(t, 1, actor.attempts.Load())
	})

	t.Run("a failure marked with retry.Stop is not retried", func(t *testing.T) {
		system := newSystem(t, 5)
		actor := &MockFlakyPreStartActor{failures: 10, stopAfterFirst: true}
		_, err := system.Spawn(context.Background(), "stopped", actor)
		require.ErrorIs(t, err, errors.ErrInitFailure)
		assert.ErrorContains(t, err, "pre-start attempt 1 failed")
		assert.EqualValues(t, 1, actor.attempts.Load())
	})

	t.Run("the init timeout bounds the retries", func(t *testing.T) {
		system := newSystem(t, 50)
		actor := &MockFlakyPreStartActor{failures: 1000}
		started := time.Now()
		_, err := system.Spawn(context.Background(), "timed-out", actor, WithInitTimeout(50*time.Millisecond))
		require.ErrorIs(t, err, errors.ErrInitFailure)
		assert.Less(t, time.Since(started), 2*time.Second)
		assert.Less(t, actor.attempts.Load(), int32(50))
	})
}

func TestInitPublishesActorStarted(t *testing.T) {
	ctx := context.Background()
	actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))
	t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

	// started before anyone listens: no event is built for it
	unobserved, err := actorSystem.Spawn(ctx, "unobserved", NewMockActor())
	require.NoError(t, err)

	consumer, err := actorSystem.Subscribe()
	require.NoError(t, err)

	observed, err := actorSystem.Spawn(ctx, "observed", NewMockActor())
	require.NoError(t, err)

	var started []string
	require.Eventually(t, func() bool {
		select {
		case message := <-consumer.Iterator():
			if event, ok := message.Payload().(*ActorStarted); ok {
				started = append(started, event.ActorPath().String())
			}
		default:
		}

		return len(started) > 0
	}, 5*time.Second, 10*time.Millisecond)

	require.NoError(t, actorSystem.Unsubscribe(consumer))
	assert.Contains(t, started, observed.Path().String())
	assert.NotContains(t, started, unobserved.Path().String())
}

// TestPipeToDeliversAnOrdinaryMessage verifies that the result of a piped
// task reaches its receiver as a message that is not an Ask: it carries no
// reply channel, so it takes none from the pool of the asks, and its context
// is not cancelled, also when the pipe ran under a timeout, whose
// cancellation ends with the pipe and not with the message.
func TestPipeToDeliversAnOrdinaryMessage(t *testing.T) {
	ctx := context.Background()
	actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))
	t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

	type delivery struct {
		reply chan any
		err   error
	}

	for name, opts := range map[string][]PipeOption{
		"without a timeout": nil,
		"under a timeout":   {WithTimeout(time.Minute)},
	} {
		t.Run(name, func(t *testing.T) {
			delivered := make(chan delivery, 1)
			receiver := spawnReentrancyActor(t, actorSystem, ctx, "receiver-"+uuid.NewString(), func(rctx *ReceiveContext) {
				if _, ok := rctx.Message().(*testpb.Reply); ok {
					delivered <- delivery{reply: rctx.response, err: rctx.Context().Err()}
				}
			})
			piper := spawnReentrancyActor(t, actorSystem, ctx, "piper-"+uuid.NewString(), func(*ReceiveContext) {})

			require.NoError(t, piper.PipeTo(ctx, receiver, func() (any, error) { return new(testpb.Reply), nil }, opts...))

			select {
			case got := <-delivered:
				require.Nil(t, got.reply, "a piped result is not an Ask and must carry no reply channel")
				require.NoError(t, got.err, "the message must not arrive with a cancelled context")
			case <-time.After(5 * time.Second):
				t.Fatal("the piped result never arrived")
			}
		})
	}
}

func TestAskReusesReplyChannels(t *testing.T) {
	ctx := context.Background()
	actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))
	t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

	asker, err := actorSystem.Spawn(ctx, "asker", NewMockActor())
	require.NoError(t, err)
	responder, err := actorSystem.Spawn(ctx, "responder", NewMockActor())
	require.NoError(t, err)

	t.Run("a steady stream of asks allocates no reply channel", func(t *testing.T) {
		// the first asks put a channel in the pool; the measured ones reuse it
		for range 10 {
			_, err := asker.Ask(ctx, responder, new(testpb.TestReply), time.Second)
			require.NoError(t, err)
		}

		// AllocsPerRun counts the whole process, so the responder's reply
		// object is the one allocation left and the reply channel is none.
		// Other goroutines of a large test run allocate in the same window,
		// and under the race detector a sync.Pool drops a share of what it
		// is given, the reply channels and the ask timers included. So one
		// ask is sampled many times and one clean sample is enough: an ask
		// that never reused its channel would allocate one in every sample.
		message := new(testpb.TestReply)
		var allocs float64
		for range 100 {
			allocs = testing.AllocsPerRun(1, func() {
				_, err := asker.Ask(ctx, responder, message, time.Second)
				require.NoError(t, err)
			})

			if allocs <= 1 {
				break
			}
		}

		assert.LessOrEqual(t, allocs, 1.0)
	})

	t.Run("a reply followed by a forward answers the asker once and poisons no later ask", func(t *testing.T) {
		forwarder, err := actorSystem.Spawn(ctx, "forwarder", &MockReplyThenForwardActor{target: responder})
		require.NoError(t, err)

		for range 50 {
			reply, err := asker.Ask(ctx, forwarder, new(testpb.TestReply), time.Second)
			require.NoError(t, err)
			require.Equal(t, "forwarder", reply.(*testpb.Reply).GetContent())

			// the forwarded reply must never surface on a channel reused here
			reply, err = asker.Ask(ctx, responder, new(testpb.TestReply), time.Second)
			require.NoError(t, err)
			require.Equal(t, "received message", reply.(*testpb.Reply).GetContent())
		}
	})

	t.Run("a timed-out ask abandons its channel and the late reply reaches no later ask", func(t *testing.T) {
		slow, err := actorSystem.Spawn(ctx, "slow", NewMockActor())
		require.NoError(t, err)

		for range 20 {
			_, err := asker.Ask(ctx, slow, new(testpb.TestTimeout), 20*time.Millisecond)
			require.ErrorIs(t, err, errors.ErrRequestTimeout)

			reply, err := asker.Ask(ctx, responder, new(testpb.TestReply), time.Second)
			require.NoError(t, err)
			require.Equal(t, "received message", reply.(*testpb.Reply).GetContent())
		}
	})
}

// TestAskFromATurnHandsOffTheActorItReadied verifies that an actor which
// tells another actor and then asks it, in one turn, gets its reply: the ask
// hands the readied actor, held in the turn's run-next slot, to another
// worker before it blocks, instead of waiting for it with the slot's actor
// unable to run.
func TestAskFromATurnHandsOffTheActorItReadied(t *testing.T) {
	ctx := context.Background()
	actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))
	t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

	target, err := actorSystem.Spawn(ctx, "target", NewMockActor())
	require.NoError(t, err)

	replies := make(chan any, 1)
	asker, err := actorSystem.Spawn(ctx, "asker", &MockTellThenAskActor{target: target, replies: replies})
	require.NoError(t, err)

	require.NoError(t, Tell(ctx, asker, new(tellThenAskStart)))

	select {
	case reply := <-replies:
		require.IsType(t, new(testpb.Reply), reply)
	case <-time.After(5 * time.Second):
		t.Fatal("the ask from the turn never completed")
	}
}

// TestDeathWatchIsToldWithoutAWatchEdge verifies that a spawned actor has no
// watch edge to the death watch in the tree, in either direction, and that
// outside a cluster, where the death watch has nothing to do for a stopped
// actor, the actor does not tell it when it stops.
func TestDeathWatchIsToldWithoutAWatchEdge(t *testing.T) {
	ctx := context.Background()
	actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))
	t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

	pid, err := actorSystem.Spawn(ctx, "watched", NewMockActor())
	require.NoError(t, err)
	require.True(t, pid.isStateSet(deathWatchedState))

	deathWatch := actorSystem.getDeathWatch()
	tree := actorSystem.tree()
	require.NotContains(t, tree.watchers(pid), deathWatch, "the death watch holds no edge on the actor")
	require.Empty(t, tree.watchees(deathWatch), "the death watch watches nothing in the tree")

	before := deathWatch.ProcessedCount()
	require.NoError(t, pid.Shutdown(ctx))
	require.False(t, actorSystem.InCluster())
	require.Never(t, func() bool { return deathWatch.ProcessedCount() > before }, 200*time.Millisecond, 10*time.Millisecond,
		"outside a cluster the death watch must not be told that the actor stopped")
}

// TestFirePostStartFrom verifies where the turn that delivers PostStart is
// queued: on the worker of the parent's turn when the actor was spawned from
// one, and on the dispatcher's ready queue when it was spawned from outside
// the workers.
func TestFirePostStartFrom(t *testing.T) {
	t.Run("a child spawned from a turn is queued on that worker", func(t *testing.T) {
		d := newDispatcher(2, dispatcherThroughput)
		parent := newDispatchTestPID(d)
		child := newDispatchTestPID(d)
		parent.turnWorker.Store(d.workers[1])

		child.firePostStartFrom(parent.currentWorker())
		require.Equal(t, dispatchScheduled, child.schedState.Load())
		require.Same(t, child, d.readyQueue.locals[1].runnext.(*PID), "the child goes to the turn's worker, in its run-next slot")
		require.Zero(t, d.readyQueue.globalLen())
	})

	t.Run("a spawn from outside the workers goes through the ready queue", func(t *testing.T) {
		d := newDispatcher(2, dispatcherThroughput)
		pid := newDispatchTestPID(d)

		pid.firePostStartFrom(nil)
		require.Equal(t, dispatchScheduled, pid.schedState.Load())
		require.Equal(t, 1, d.readyQueue.globalLen(), "no worker is parked, so the actor waits on the global ring")
	})

	t.Run("an actor already scheduled is not queued twice", func(t *testing.T) {
		d := newDispatcher(2, dispatcherThroughput)
		pid := newDispatchTestPID(d)
		require.True(t, pid.schedState.TrySchedule())

		pid.firePostStartFrom(nil)
		require.Zero(t, d.readyQueue.globalLen())
	})
}
