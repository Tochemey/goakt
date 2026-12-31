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
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/tochemey/goakt/v4/datacenter"
	gerrors "github.com/tochemey/goakt/v4/errors"
	"github.com/tochemey/goakt/v4/internal/address"
	"github.com/tochemey/goakt/v4/internal/cluster"
	"github.com/tochemey/goakt/v4/internal/codec"
	"github.com/tochemey/goakt/v4/internal/datacentercontroller"
	"github.com/tochemey/goakt/v4/internal/internalpb"
	dynaport "github.com/tochemey/goakt/v4/internal/net"
	"github.com/tochemey/goakt/v4/internal/pause"
	"github.com/tochemey/goakt/v4/internal/remoteclient"
	"github.com/tochemey/goakt/v4/internal/types"
	"github.com/tochemey/goakt/v4/log"
	mockcluster "github.com/tochemey/goakt/v4/mocks/cluster"
	mocks "github.com/tochemey/goakt/v4/mocks/discovery"
	mocksremote "github.com/tochemey/goakt/v4/mocks/remoteclient"
	"github.com/tochemey/goakt/v4/passivation"
	"github.com/tochemey/goakt/v4/reentrancy"
	"github.com/tochemey/goakt/v4/remote"
	"github.com/tochemey/goakt/v4/test/data/testpb"
)

// nolint
// TestSpawnRouterIsLongLived checks that a router never passivates: its
// routees are long-lived, and a router passivated by the system default would
// take them with it.
func TestSpawnRouterIsLongLived(t *testing.T) {
	ctx := context.TODO()
	actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, actorSystem.Start(ctx))
	t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

	router, err := actorSystem.SpawnRouter(ctx, "router", 2, NewMockActor())
	require.NoError(t, err)
	require.True(t, isLongLivedPassivationStrategy(router.PassivationStrategy()))
}

func TestSpawn(t *testing.T) {
	t.Run("With Spawn an actor when not System started", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		actor := NewMockActor()
		actorRef, err := sys.Spawn(ctx, "Test", actor)
		assert.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrActorSystemNotStarted)
		assert.Nil(t, sys.Metric(ctx))
		assert.Nil(t, actorRef)
		assert.Zero(t, sys.Uptime())
	})
	t.Run("With Spawn an actor when started", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := sys.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		actor := NewMockActor()
		actorRef, err := sys.Spawn(ctx, "Test", actor)
		assert.NoError(t, err)
		assert.NotNil(t, actorRef)

		assert.NotZero(t, sys.Uptime())

		// stop the actor after some time
		pause.For(time.Second)
		err = sys.Stop(ctx)
		assert.NoError(t, err)
	})
	t.Run("With Spawn an actor with invalid actor name", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := sys.Start(ctx)
		require.NoError(t, err)

		actor := NewMockActor()
		actorRef, err := sys.Spawn(ctx, "$omeN@me", actor)
		require.Error(t, err)
		assert.EqualError(t, err, "must contain only word characters (i.e. [a-zA-Z0-9] plus non-leading '-' or '_')")
		assert.Nil(t, actorRef)

		// stop the actor after some time
		pause.For(time.Second)

		t.Cleanup(
			func() {
				err = sys.Stop(ctx)
				assert.NoError(t, err)
			},
		)
	})
	t.Run("With Spawn an actor already exist", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem("test", WithLogger(log.DiscardLogger))

		// start the actor system
		err := sys.Start(ctx)
		assert.NoError(t, err)

		actor := NewMockActor()
		ref1, err := sys.Spawn(ctx, "Test", actor)
		assert.NoError(t, err)
		assert.NotNil(t, ref1)

		ref2, err := sys.Spawn(ctx, "Test", actor)
		assert.NotNil(t, ref2)
		assert.NoError(t, err)

		// point to the same memory address
		assert.True(t, ref1 == ref2)

		// stop the actor after some time
		pause.For(time.Second)

		t.Cleanup(
			func() {
				err = sys.Stop(ctx)
				assert.NoError(t, err)
			},
		)
	})

	t.Run("With Spawn an actor with invalid spawn option", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem("test", WithLogger(log.DiscardLogger))

		// start the actor system
		err := sys.Start(ctx)
		assert.NoError(t, err)

		actor := NewMockActor()
		pid, err := sys.Spawn(ctx, "Test", actor, WithDependencies(NewMockDependency("$omeN@me", "user", "email")))
		require.Error(t, err)
		assert.Nil(t, pid)

		t.Cleanup(
			func() {
				err = sys.Stop(ctx)
				assert.NoError(t, err)
			},
		)
	})
	t.Run("With Spawn an actor with GoAkt system name", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem("test", WithLogger(log.DiscardLogger))

		// start the actor system
		err := sys.Start(ctx)
		assert.NoError(t, err)

		actor := NewMockActor()
		pid, err := sys.Spawn(ctx, "GoAktTest", actor)
		require.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrReservedName)
		assert.Nil(t, pid)

		t.Cleanup(
			func() {
				err = sys.Stop(ctx)
				assert.NoError(t, err)
			},
		)
	})
	t.Run("With Spawn with custom mailbox", func(t *testing.T) {
		ctx := context.TODO()
		actorSystem, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := actorSystem.Start(ctx)
		assert.NoError(t, err)

		// wait for complete start
		pause.For(time.Second)

		// create the black hole actor
		actor := NewMockActor()
		pid, err := actorSystem.Spawn(ctx, "test", actor, WithMailbox(NewBoundedMailbox(10)))
		assert.NoError(t, err)
		assert.NotNil(t, pid)

		// wait a while
		pause.For(time.Second)
		assert.EqualValues(t, 1, pid.ProcessedCount())
		require.True(t, pid.IsRunning())

		counter := 0
		for i := 1; i <= 5; i++ {
			require.NoError(t, Tell(ctx, pid, new(testpb.TestSend)))
			counter = counter + 1
		}

		pause.For(time.Second)

		assert.EqualValues(t, counter, pid.ProcessedCount()-1)
		require.NoError(t, err)

		err = actorSystem.Stop(ctx)
		assert.NoError(t, err)
	})
	t.Run("With Spawn an actor already exist in cluster mode", func(t *testing.T) {
		// create a context
		ctx := context.TODO()
		// start the NATS server
		srv := startNatsServer(t)

		// create and start system cluster
		node1, sd1 := startNATsSystem(t, srv.Addr().String())
		peerAddress1 := node1.PeersAddress()
		require.NotEmpty(t, peerAddress1)

		// create and start system cluster
		node2, sd2 := startNATsSystem(t, srv.Addr().String())
		peerAddress2 := node2.PeersAddress()
		require.NotEmpty(t, peerAddress2)

		pause.For(time.Second)

		// create an actor on node1
		actor := NewMockActor()
		actorName := "actorID"
		_, err := node1.Spawn(ctx, actorName, actor)
		require.NoError(t, err)

		pause.For(200 * time.Millisecond)

		_, err = node2.Spawn(ctx, actorName, actor)
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrActorAlreadyExists)

		// free resource
		require.NoError(t, node2.Stop(ctx))
		assert.NoError(t, node1.Stop(ctx))
		assert.NoError(t, sd2.Close())
		assert.NoError(t, sd1.Close())
		// shutdown the nats server gracefully
		srv.Shutdown()
	})

	t.Run("With Spawn with custom passivation", func(t *testing.T) {
		ctx := context.TODO()
		actorSystem, _ := NewActorSystem("testSys",
			WithLogger(log.DiscardLogger))

		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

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
		// let us send a message to the actor
		err = Tell(ctx, pid, new(testpb.TestSend))
		assert.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrDead)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With Spawn with long lived", func(t *testing.T) {
		ctx := context.TODO()
		actorSystem, _ := NewActorSystem("testSys",
			WithLogger(log.DiscardLogger))

		require.NoError(t, actorSystem.Start(ctx))

		// create the actor path
		pid, err := actorSystem.Spawn(ctx, "test", NewMockActor(),
			WithLongLived())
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
		assert.NoError(t, err)
		assert.True(t, pid.IsRunning())
		assert.NoError(t, actorSystem.Stop(ctx))
	})

	t.Run("With Spawn on remote node", func(t *testing.T) {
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

		actorName := "actorName"
		actor := NewMockExchanger()

		// define the spawn options
		opts := []SpawnOption{
			WithHostAndPort(node2.Host(), node2.Port()),
			WithRelocationDisabled(),
		}

		pid, err := node1.Spawn(ctx, actorName, actor, opts...)
		require.NoError(t, err)
		require.NotNil(t, pid)
		require.True(t, pid.IsRemote())

		local, err := node1.Spawn(ctx, "localActor", actor)
		require.NoError(t, err)
		require.NotNil(t, local)
		require.True(t, local.IsLocal())

		message := new(testpb.TestReply)
		response, err := local.Ask(ctx, pid, message, time.Minute)
		require.NoError(t, err)
		require.NotNil(t, response)

		reply, ok := response.(*testpb.Reply)
		require.True(t, ok)
		expected := new(testpb.Reply)
		assert.True(t, proto.Equal(expected, reply))

		require.NoError(t, node2.Stop(ctx))
		require.NoError(t, node1.Stop(ctx))
		require.NoError(t, node3.Stop(ctx))
		require.NoError(t, sd1.Close())
		require.NoError(t, sd3.Close())
		require.NoError(t, sd2.Close())
		srv.Shutdown()
	})

	t.Run("With Spawn on remote node with remoting disabled", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := sys.Start(ctx)
		assert.NoError(t, err)

		actorName := "actorName"
		actor := NewMockExchanger()
		opts := []SpawnOption{
			WithHostAndPort(sys.Host(), sys.Port()),
		}
		pid, err := sys.Spawn(ctx, actorName, actor, opts...)
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrRemotingDisabled)
		require.Nil(t, pid)

		err = sys.Stop(ctx)
		assert.NoError(t, err)
	})

	t.Run("With SpawnNamedFromFunc when actor already exist", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)

		logger := log.DiscardLogger
		host := "127.0.0.1"

		newActorSystem, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, ports[0])))

		require.NoError(t, err)

		// start the actor system
		err = newActorSystem.Start(ctx)
		require.NoError(t, err)

		receiveFn := func(_ context.Context, message any) error {
			expected := testpb.Reply_builder{Content: "test spawn from func"}.Build()
			actual, ok := message.(*testpb.Reply)
			require.True(t, ok)
			assert.True(t, proto.Equal(expected, actual))
			return nil
		}

		actorName := "name"
		actorRef, err := newActorSystem.SpawnNamedFromFunc(ctx, actorName, receiveFn)
		assert.NoError(t, err)
		assert.NotNil(t, actorRef)

		// stop the actor after some time
		pause.For(time.Second)

		// send a message to the actor
		require.NoError(t, Tell(ctx, actorRef, testpb.Reply_builder{Content: "test spawn from func"}.Build()))

		newInstance, err := newActorSystem.SpawnNamedFromFunc(ctx, actorName, receiveFn)
		require.NoError(t, err)
		require.NotNil(t, newInstance)
		require.True(t, newInstance.Equals(actorRef))

		err = newActorSystem.Stop(ctx)
		assert.NoError(t, err)
	})
	t.Run("With SpawnNamedFromFunc when actor name is invalid", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)

		logger := log.DiscardLogger
		host := "127.0.0.1"

		newActorSystem, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, ports[0])))

		require.NoError(t, err)

		// start the actor system
		err = newActorSystem.Start(ctx)
		require.NoError(t, err)

		receiveFn := func(_ context.Context, message any) error {
			expected := testpb.Reply_builder{Content: "test spawn from func"}.Build()
			actual, ok := message.(*testpb.Reply)
			require.True(t, ok)
			assert.True(t, proto.Equal(expected, actual))
			return nil
		}

		actorName := strings.Repeat("a", 256)
		actorRef, err := newActorSystem.SpawnNamedFromFunc(ctx, actorName, receiveFn)
		assert.Error(t, err)
		assert.Nil(t, actorRef)

		err = newActorSystem.Stop(ctx)
		assert.NoError(t, err)
	})
	t.Run("With SpawnFromFunc (cluster/remote enabled)", func(t *testing.T) {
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
		provider := new(mocks.Provider)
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

		receiveFn := func(_ context.Context, message any) error {
			expected := testpb.Reply_builder{Content: "test spawn from func"}.Build()
			actual, ok := message.(*testpb.Reply)
			require.True(t, ok)
			assert.True(t, proto.Equal(expected, actual))
			return nil
		}

		actorRef, err := newActorSystem.SpawnFromFunc(ctx, receiveFn)
		assert.NoError(t, err)
		assert.NotNil(t, actorRef)

		// stop the actor after some time
		pause.For(time.Second)

		// send a message to the actor
		require.NoError(t, Tell(ctx, actorRef, testpb.Reply_builder{Content: "test spawn from func"}.Build()))

		t.Cleanup(
			func() {
				err = newActorSystem.Stop(ctx)
				assert.NoError(t, err)
				provider.AssertExpectations(t)
			},
		)
	})

	t.Run("With SpawnNamedFromFunc (cluster/remote enabled) already exists", func(t *testing.T) {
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
		provider := new(mocks.Provider)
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

		receiveFn := func(_ context.Context, message any) error {
			expected := testpb.Reply_builder{Content: "test spawn from func"}.Build()
			actual, ok := message.(*testpb.Reply)
			require.True(t, ok)
			assert.True(t, proto.Equal(expected, actual))
			return nil
		}

		actorName := "name"
		actorRef, err := newActorSystem.SpawnNamedFromFunc(ctx, actorName, receiveFn)
		require.NoError(t, err)
		require.NotNil(t, actorRef)

		// stop the actor after some time
		pause.For(time.Second)

		// send a message to the actor
		require.NoError(t, Tell(ctx, actorRef, testpb.Reply_builder{Content: "test spawn from func"}.Build()))

		actorRef, err = newActorSystem.SpawnNamedFromFunc(ctx, actorName, receiveFn)
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrActorAlreadyExists)
		require.Nil(t, actorRef)

		t.Cleanup(
			func() {
				err = newActorSystem.Stop(ctx)
				assert.NoError(t, err)
				provider.AssertExpectations(t)
			},
		)
	})

	t.Run("With SpawnFromFunc with PreStart error", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := sys.Start(ctx)
		assert.NoError(t, err)

		receiveFn := func(_ context.Context, message any) error {
			expected := testpb.Reply_builder{Content: "test spawn from func"}.Build()
			actual, ok := message.(*testpb.Reply)
			require.True(t, ok)
			assert.True(t, proto.Equal(expected, actual))
			return nil
		}

		preStart := func(ctx context.Context) error {
			return errors.New("failed")
		}

		actorRef, err := sys.SpawnFromFunc(ctx, receiveFn, WithPreStart(preStart))
		assert.Error(t, err)
		assert.Nil(t, actorRef)

		t.Cleanup(
			func() {
				err = sys.Stop(ctx)
				assert.NoError(t, err)
			},
		)
	})
	t.Run("With SpawnFromFunc with PreStop error", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := sys.Start(ctx)
		assert.NoError(t, err)

		receiveFn := func(ctx context.Context, message any) error {
			expected := testpb.Reply_builder{Content: "test spawn from func"}.Build()
			actual, ok := message.(*testpb.Reply)
			require.True(t, ok)
			assert.True(t, proto.Equal(expected, actual))
			return nil
		}

		postStop := func(ctx context.Context) error {
			return errors.New("failed")
		}

		actorRef, err := sys.SpawnFromFunc(ctx, receiveFn, WithPostStop(postStop))
		assert.NoError(t, err)
		assert.NotNil(t, actorRef)

		// stop the actor after some time
		pause.For(time.Second)

		// send a message to the actor
		require.NoError(t, Tell(ctx, actorRef, testpb.Reply_builder{Content: "test spawn from func"}.Build()))

		t.Cleanup(
			func() {
				assert.Error(t, sys.Stop(ctx))
			},
		)
	})
	t.Run("With SpawnFromFunc with ReceiveFunc error", func(t *testing.T) {
		ctx := context.TODO()
		actorSystem, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := actorSystem.Start(ctx)
		assert.NoError(t, err)

		// wait for complete start
		pause.For(time.Second)

		// create a deadletter subscriber
		consumer, err := actorSystem.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, consumer)

		mockErr := errors.New("failed to process message")
		receiveFn := func(ctx context.Context, message any) error { // nolint
			return mockErr
		}

		pid, err := actorSystem.SpawnFromFunc(ctx, receiveFn)
		assert.NoError(t, err)
		assert.NotNil(t, pid)

		pause.For(time.Second)

		msg := new(testpb.TestSend)
		// send a message to the actor
		require.NoError(t, Tell(ctx, pid, msg))

		pause.For(time.Second)

		// the actor will be suspended because there is no supervisor strategy
		require.True(t, pid.IsSuspended())

		var items []*ActorSuspended
		for message := range consumer.Iterator() {
			payload := message.Payload()
			suspended, ok := payload.(*ActorSuspended)
			if ok {
				items = append(items, suspended)
			}
		}

		require.Len(t, items, 1)
		item := items[0]
		assert.True(t, pid.Path().Equals(item.ActorPath()))
		assert.Equal(t, mockErr.Error(), item.Reason())

		// unsubscribe the consumer
		err = actorSystem.Unsubscribe(consumer)
		require.NoError(t, err)

		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With SpawnFromFunc with actorSystem not started", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		receiveFn := func(_ context.Context, message any) error {
			expected := testpb.Reply_builder{Content: "test spawn from func"}.Build()
			actual, ok := message.(*testpb.Reply)
			require.True(t, ok)
			assert.True(t, proto.Equal(expected, actual))
			return nil
		}

		preStart := func(_ context.Context) error {
			return errors.New("failed")
		}

		actorRef, err := sys.SpawnFromFunc(ctx, receiveFn, WithPreStart(preStart))
		assert.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrActorSystemNotStarted)
		assert.Nil(t, actorRef)
	})
	t.Run("SpawnOn with single node cluster", func(t *testing.T) {
		// create a context
		ctx := context.TODO()
		// start the NATS server
		srv := startNatsServer(t)

		// create and start system cluster
		node, sd := startNATsSystem(t, srv.Addr().String())
		peerAddress1 := node.PeersAddress()
		require.NotEmpty(t, peerAddress1)
		require.NotNil(t, sd)

		// create an actor on node1
		actor := NewMockActor()
		actorName := "actorID"
		_, err := node.SpawnOn(ctx, actorName, actor)
		require.NoError(t, err)

		// free resources
		require.NoError(t, node.Stop(ctx))
		require.NoError(t, sd.Close())

		// shutdown the nats server gracefully
		srv.Shutdown()
	})
	t.Run("SpawnOn happy path", func(t *testing.T) {
		// create a context
		ctx := context.TODO()
		// start the NATS server
		srv := startNatsServer(t)

		// create and start system cluster
		node1, sd1 := startNATsSystem(t, srv.Addr().String())
		peerAddress1 := node1.PeersAddress()
		require.NotEmpty(t, peerAddress1)
		require.NotNil(t, sd1)

		// create and start system cluster
		node2, sd2 := startNATsSystem(t, srv.Addr().String())
		peerAddress2 := node2.PeersAddress()
		require.NotEmpty(t, peerAddress2)
		require.NotNil(t, sd2)

		// create and start system cluster
		node3, sd3 := startNATsSystem(t, srv.Addr().String())
		peerAddress3 := node3.PeersAddress()
		require.NotEmpty(t, peerAddress3)
		require.NotNil(t, sd3)

		pause.For(time.Second)

		// create an actor on node1
		actor := NewMockActor()
		actorName := "actorID"
		_, err := node1.SpawnOn(ctx, actorName, actor)
		require.NoError(t, err)

		pause.For(200 * time.Millisecond)

		// either we can locate the actor or try to recreate it
		_, err = node2.Spawn(ctx, actorName, actor)
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrActorAlreadyExists)

		_, err = node1.SpawnOn(ctx, actorName, actor)
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrActorAlreadyExists)

		// free resources
		require.NoError(t, node2.Stop(ctx))
		require.NoError(t, node1.Stop(ctx))
		require.NoError(t, node3.Stop(ctx))

		require.NoError(t, sd3.Close())
		require.NoError(t, sd2.Close())
		require.NoError(t, sd1.Close())

		// shutdown the nats server gracefully
		srv.Shutdown()
	})
	t.Run("With the same name spawned on two nodes at once", func(t *testing.T) {
		ctx := context.Background()
		srv := startNatsServer(t)
		t.Cleanup(srv.Shutdown)

		systems, providers := startNATsSystems(t, srv.Addr().String(), 3)
		nodes, observer := []ActorSystem{systems[0], systems[1]}, systems[2]

		t.Cleanup(func() {
			for i, system := range systems {
				assert.NoError(t, system.Stop(context.WithoutCancel(ctx)))
				assert.NoError(t, providers[i].Close())
			}
		})

		// let membership settle before the nodes place actors
		pause.For(time.Second)

		// each spawn waits in PreStart until the other has entered PreStart
		// too, so both pass the duplicate check before either publishes
		const actorName = "contested"
		overlap := newSpawnOverlap(2)
		pids := make([]*PID, len(nodes))
		errs := make([]error, len(nodes))

		var wg sync.WaitGroup
		for i, node := range nodes {
			wg.Go(func() {
				pids[i], errs[i] = node.SpawnOn(ctx, actorName, &MockOverlapActor{overlap: overlap}, WithPlacement(Local), WithRelocationDisabled(), WithInitTimeout(2*otherSpawnsTimeout))
			})
		}
		wg.Wait()

		require.True(t, overlap.allSpawnsEntered(), "both spawns must pass the duplicate check before either publishes")

		// exactly one spawn claims the name; the other fails with the error a
		// taken name returns and leaves no actor behind
		winner := -1
		for i, err := range errs {
			if err == nil {
				winner = i
				continue
			}

			require.ErrorIs(t, err, gerrors.ErrActorAlreadyExists)
			require.Nil(t, pids[i])
		}

		require.NotEqual(t, -1, winner, "one of the two spawns must succeed")
		require.True(t, pids[winner].IsRunning())

		loser := nodes[1-winner].(*actorSystem)
		require.Eventually(t, func() bool {
			_, ok := loser.actors.nodeByName(actorName)
			return !ok
		}, 5*time.Second, 100*time.Millisecond, "the losing spawn must leave no local actor behind")

		// the loser's cleanup is fenced by its own incarnation: once it has
		// run, the winner's record is still the one every node resolves
		pause.For(time.Second)

		resolved, err := observer.ActorOf(ctx, actorName)
		require.NoError(t, err)
		require.Equal(t, pids[winner].ID(), resolved.ID())

		for _, system := range systems {
			exists, err := system.ActorExists(ctx, actorName)
			require.NoError(t, err)
			require.True(t, exists)
		}
	})
	t.Run("SpawnOn when actor system not started", func(t *testing.T) {
		// create a context
		ctx := context.TODO()

		actorSystem, _ := NewActorSystem("testSys",
			WithLogger(log.DiscardLogger))

		// create an actor on node1
		actor := NewMockActor()
		actorName := "actorID"
		_, err := actorSystem.SpawnOn(ctx, actorName, actor)
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrActorSystemNotStarted)
	})
	t.Run("SpawnOn when actor name is invalid", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger

		// create the actor system
		actorSystem, err := NewActorSystem(
			"test",
			WithLogger(logger),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = actorSystem.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		// create an actor on node1
		actor := NewMockActor()
		actorName := strings.Repeat("a", 256)
		_, err = actorSystem.SpawnOn(ctx, actorName, actor)
		require.Error(t, err)

		err = actorSystem.Stop(ctx)
		require.NoError(t, err)
	})
	t.Run("SpawnOn when cluster peers lookup fails", func(t *testing.T) {
		ctx := context.TODO()
		clusterMock := new(mockcluster.Cluster)

		system := newReplicationSystem(clusterMock)
		system.remoting = remoteclient.NewClient()
		system.remotingEnabled.Store(true)

		actor := NewMockActor()
		actorName := "actorID"

		clusterMock.EXPECT().ActorExists(mock.Anything, actorName).Return(false, nil)
		clusterMock.EXPECT().Members(mock.Anything).Return(nil, assert.AnError)

		t.Cleanup(func() {
			system.remoting.Close()
			clusterMock.AssertExpectations(t)
		})

		_, err := system.SpawnOn(ctx, actorName, actor)
		require.Error(t, err)
		assert.ErrorIs(t, err, assert.AnError)
		assert.ErrorContains(t, err, "failed to fetch cluster nodes")
	})
	t.Run("SpawnOn remote carries the dispatcher", func(t *testing.T) {
		ctx := context.TODO()
		clusterMock := mockcluster.NewCluster(t)
		remotingMock := mocksremote.NewClient(t)

		system := newReplicationSystem(clusterMock)
		system.remoting = remotingMock

		actor := NewMockActor()
		actorName := "actorID"
		peer := &cluster.Peer{Host: "127.0.0.1", RemotingPort: 9000}

		clusterMock.EXPECT().ActorExists(mock.Anything, actorName).Return(false, nil).Once()
		clusterMock.EXPECT().Members(mock.Anything).Return([]*cluster.Peer{peer}, nil).Once()
		remotingMock.EXPECT().RemoteSpawn(mock.Anything, peer.Host, peer.RemotingPort, mock.MatchedBy(func(request *remote.SpawnRequest) bool {
			return request.Dispatcher == "db"
		})).
			Return(new("goakt://test@127.0.0.1:9000/actor"), nil).
			Once()

		_, err := system.SpawnOn(ctx, actorName, actor, WithPlacement(Random), WithDispatcher("db"))
		require.NoError(t, err)
	})
	t.Run("SpawnOn remote includes reentrancy config", func(t *testing.T) {
		ctx := context.TODO()
		clusterMock := mockcluster.NewCluster(t)
		remotingMock := mocksremote.NewClient(t)

		system := newReplicationSystem(clusterMock)
		system.remoting = remotingMock

		actor := NewMockActor()
		actorName := "actorID"
		peer := &cluster.Peer{Host: "127.0.0.1", RemotingPort: 9000}

		clusterMock.EXPECT().ActorExists(mock.Anything, actorName).Return(false, nil).Once()
		clusterMock.EXPECT().Members(mock.Anything).Return([]*cluster.Peer{peer}, nil).Once()
		remotingMock.EXPECT().RemoteSpawn(mock.Anything, peer.Host, peer.RemotingPort, mock.Anything).
			Run(func(_ context.Context, _ string, _ int, request *remote.SpawnRequest) {
				require.NotNil(t, request.Reentrancy)
				require.Equal(t, reentrancy.AllowAll, request.Reentrancy.Mode())
				require.Equal(t, 7, request.Reentrancy.MaxInFlight())
			}).
			Return(new("goakt://test@127.0.0.1:9000/actor"), nil).
			Once()

		_, err := system.SpawnOn(ctx, actorName, actor,
			WithPlacement(Random),
			WithReentrancy(reentrancy.New(
				reentrancy.WithMode(reentrancy.AllowAll),
				reentrancy.WithMaxInFlight(7),
			)),
		)
		require.NoError(t, err)
	})
	t.Run("SpawnOn when cluster has no members spawns locally", func(t *testing.T) {
		ctx := context.TODO()
		sys, err := NewActorSystem("spawn-no-peers", WithLogger(log.DiscardLogger))
		require.NoError(t, err)

		actorSystem := sys.(*actorSystem)
		err = actorSystem.Start(ctx)
		require.NoError(t, err)

		pause.For(time.Second)

		clusterMock := mockcluster.NewCluster(t)

		actorSystem.locker.Lock()
		actorSystem.cluster = clusterMock
		actorSystem.locker.Unlock()
		actorSystem.clusterEnabled.Store(true)

		t.Cleanup(func() {
			actorSystem.clusterEnabled.Store(false)
			actorSystem.locker.Lock()
			actorSystem.cluster = nil
			actorSystem.locker.Unlock()
			assert.NoError(t, actorSystem.Stop(ctx))
		})

		actor := NewMockActor()
		actorName := "actorID"

		clusterMock.EXPECT().ActorExists(mock.Anything, actorName).Return(false, nil).Twice()
		clusterMock.EXPECT().Members(mock.Anything).Return([]*cluster.Peer{}, nil).Once()
		clusterMock.EXPECT().Actors(mock.Anything, mock.Anything).Return(nil, nil).Once()
		clusterMock.EXPECT().PutActor(mock.Anything, mock.Anything).Return(nil).Once()

		_, err = actorSystem.SpawnOn(ctx, actorName, actor)
		require.NoError(t, err)

		pause.For(200 * time.Millisecond)

		actors, err := actorSystem.Actors(ctx, time.Second)
		require.NoError(t, err)
		require.Len(t, actors, 1)
		assert.Equal(t, actorName, actors[0].Name())
	})
	t.Run("SpawnOn with least load placement and no peers spawns locally", func(t *testing.T) {
		ctx := context.TODO()
		sys, err := NewActorSystem("spawn-least-load", WithLogger(log.DiscardLogger))
		require.NoError(t, err)

		actorSystem := sys.(*actorSystem)
		err = actorSystem.Start(ctx)
		require.NoError(t, err)

		pause.For(time.Second)

		clusterMock := mockcluster.NewCluster(t)

		actorSystem.locker.Lock()
		actorSystem.cluster = clusterMock
		actorSystem.locker.Unlock()
		actorSystem.clusterEnabled.Store(true)

		t.Cleanup(func() {
			actorSystem.clusterEnabled.Store(false)
			actorSystem.locker.Lock()
			actorSystem.cluster = nil
			actorSystem.locker.Unlock()
			assert.NoError(t, actorSystem.Stop(ctx))
		})

		actor := NewMockActor()
		actorName := "actorID"

		// Return empty peers list, so LeastLoad should default to local spawn
		clusterMock.EXPECT().ActorExists(mock.Anything, actorName).Return(false, nil).Twice()
		clusterMock.EXPECT().Members(mock.Anything).Return([]*cluster.Peer{}, nil)
		clusterMock.EXPECT().Actors(mock.Anything, mock.Anything).Return(nil, nil).Once()
		clusterMock.EXPECT().PutActor(mock.Anything, mock.Anything).Return(nil).Once()

		_, err = actorSystem.SpawnOn(ctx, actorName, actor, WithPlacement(LeastLoad))
		require.NoError(t, err)

		pause.For(200 * time.Millisecond)

		// Verify actor was spawned locally
		actors, err := actorSystem.Actors(ctx, time.Second)
		require.NoError(t, err)
		require.Len(t, actors, 1)
		assert.Equal(t, actorName, actors[0].Name())
	})
	t.Run("SpawnOn with random placement", func(t *testing.T) {
		// create a context
		ctx := context.TODO()
		// start the NATS server
		srv := startNatsServer(t)

		// create and start system cluster
		node1, sd1 := startNATsSystem(t, srv.Addr().String())
		peerAddress1 := node1.PeersAddress()
		require.NotEmpty(t, peerAddress1)
		require.NotNil(t, sd1)

		// create and start system cluster
		node2, sd2 := startNATsSystem(t, srv.Addr().String())
		peerAddress2 := node2.PeersAddress()
		require.NotEmpty(t, peerAddress2)
		require.NotNil(t, sd2)

		// create and start system cluster
		node3, sd3 := startNATsSystem(t, srv.Addr().String())
		peerAddress3 := node3.PeersAddress()
		require.NotEmpty(t, peerAddress3)
		require.NotNil(t, sd3)

		pause.For(time.Second)

		// create an actor on node1
		actor := NewMockActor()
		actorName := "actorID"
		_, err := node1.SpawnOn(ctx, actorName, actor, WithPlacement(Random))
		require.NoError(t, err)

		pause.For(200 * time.Millisecond)

		// either we can locate the actor or try to recreate it
		_, err = node2.Spawn(ctx, actorName, actor)
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrActorAlreadyExists)

		// free resources
		require.NoError(t, node2.Stop(ctx))
		require.NoError(t, node1.Stop(ctx))
		require.NoError(t, node3.Stop(ctx))

		require.NoError(t, sd3.Close())
		require.NoError(t, sd2.Close())
		require.NoError(t, sd1.Close())

		// shutdown the nats server gracefully
		srv.Shutdown()
	})
	t.Run("SpawnOn with local placement", func(t *testing.T) {
		// create a context
		ctx := context.TODO()
		// start the NATS server
		srv := startNatsServer(t)

		// create and start system cluster
		node1, sd1 := startNATsSystem(t, srv.Addr().String())
		peerAddress1 := node1.PeersAddress()
		require.NotEmpty(t, peerAddress1)
		require.NotNil(t, sd1)

		// create and start system cluster
		node2, sd2 := startNATsSystem(t, srv.Addr().String())
		peerAddress2 := node2.PeersAddress()
		require.NotEmpty(t, peerAddress2)
		require.NotNil(t, sd2)

		// create and start system cluster
		node3, sd3 := startNATsSystem(t, srv.Addr().String())
		peerAddress3 := node3.PeersAddress()
		require.NotEmpty(t, peerAddress3)
		require.NotNil(t, sd3)

		pause.For(time.Second)

		// create an actor on node1
		actor := NewMockActor()
		actorName := "actorID"
		_, err := node1.SpawnOn(ctx, actorName, actor, WithPlacement(Local))
		require.NoError(t, err)

		pause.For(200 * time.Millisecond)

		// either we can locate the actor or try to recreate it
		_, err = node2.Spawn(ctx, actorName, actor)
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrActorAlreadyExists)

		// free resources
		require.NoError(t, node2.Stop(ctx))
		require.NoError(t, node1.Stop(ctx))
		require.NoError(t, node3.Stop(ctx))

		require.NoError(t, sd3.Close())
		require.NoError(t, sd2.Close())
		require.NoError(t, sd1.Close())

		// shutdown the nats server gracefully
		srv.Shutdown()
	})
	t.Run("SpawnOn with least-load placement", func(t *testing.T) {
		// create a context
		ctx := context.TODO()
		// start the NATS server
		srv := startNatsServer(t)

		// create and start system cluster
		node1, sd1 := startNATsSystem(t, srv.Addr().String())
		peerAddress1 := node1.PeersAddress()
		require.NotEmpty(t, peerAddress1)
		require.NotNil(t, sd1)

		// create and start system cluster
		node2, sd2 := startNATsSystem(t, srv.Addr().String())
		peerAddress2 := node2.PeersAddress()
		require.NotEmpty(t, peerAddress2)
		require.NotNil(t, sd2)

		// create and start system cluster
		node3, sd3 := startNATsSystem(t, srv.Addr().String())
		peerAddress3 := node3.PeersAddress()
		require.NotEmpty(t, peerAddress3)
		require.NotNil(t, sd3)

		pause.For(time.Second)

		// we create three actors on node1 to simulate load
		for i := range 3 {
			_, err := node1.Spawn(ctx, fmt.Sprintf("actor1%d", i), NewMockActor())
			require.NoError(t, err)
		}

		pause.For(time.Second)

		// we create two actors on node2 to simulate load
		for i := range 2 {
			_, err := node2.Spawn(ctx, fmt.Sprintf("actor2%d", i), NewMockActor())
			require.NoError(t, err)
		}

		pause.For(time.Second)

		// we create two actors on node2 to simulate load
		for i := range 4 {
			_, err := node3.Spawn(ctx, fmt.Sprintf("actor3%d", i), NewMockActor())
			require.NoError(t, err)
		}

		pause.For(time.Second)

		// try creating an actor on node1 and it will be placed on node2
		actor := NewMockActor()
		actorName := "actorID"
		_, err := node1.SpawnOn(ctx, actorName, actor, WithPlacement(LeastLoad))
		require.NoError(t, err)

		pause.For(time.Second)

		metric := node2.Metric(ctx)
		require.Exactly(t, int64(3), metric.ActorsCount())

		_, err = node2.Spawn(ctx, actorName, actor)
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrActorAlreadyExists)

		// free resources
		require.NoError(t, node2.Stop(ctx))
		require.NoError(t, node1.Stop(ctx))
		require.NoError(t, node3.Stop(ctx))

		require.NoError(t, sd3.Close())
		require.NoError(t, sd2.Close())
		require.NoError(t, sd1.Close())

		// shutdown the nats server gracefully
		srv.Shutdown()
	})
	t.Run("SpawnOn with Brotli compression", func(t *testing.T) {
		// create a context
		ctx := context.TODO()
		// start the NATS server
		srv := startNatsServer(t)

		// create and start system cluster
		node1, sd1 := startNATsSystem(t, srv.Addr().String(), withTestCompression(remote.BrotliCompression))
		peerAddress1 := node1.PeersAddress()
		require.NotEmpty(t, peerAddress1)
		require.NotNil(t, sd1)

		// create and start system cluster
		node2, sd2 := startNATsSystem(t, srv.Addr().String(), withTestCompression(remote.BrotliCompression))
		peerAddress2 := node2.PeersAddress()
		require.NotEmpty(t, peerAddress2)
		require.NotNil(t, sd2)

		// create and start system cluster
		node3, sd3 := startNATsSystem(t, srv.Addr().String(), withTestCompression(remote.BrotliCompression))
		peerAddress3 := node3.PeersAddress()
		require.NotEmpty(t, peerAddress3)
		require.NotNil(t, sd3)

		pause.For(time.Second)

		// we create three actors on node1 to simulate load
		for i := range 3 {
			_, err := node1.Spawn(ctx, fmt.Sprintf("actor1%d", i), NewMockActor())
			require.NoError(t, err)
		}

		// we create two actors on node2 to simulate load
		for i := range 2 {
			_, err := node2.Spawn(ctx, fmt.Sprintf("actor2%d", i), NewMockActor())
			require.NoError(t, err)
		}

		// we create two actors on node2 to simulate load
		for i := range 4 {
			_, err := node3.Spawn(ctx, fmt.Sprintf("actor3%d", i), NewMockActor())
			require.NoError(t, err)
		}

		pause.For(time.Second)

		// try creating an actor on node1 and it will be placed on node2
		actor := NewMockActor()
		actorName := "actorID"
		_, err := node1.SpawnOn(ctx, actorName, actor, WithPlacement(LeastLoad))
		require.NoError(t, err)

		pause.For(200 * time.Millisecond)

		metric := node2.Metric(ctx)
		require.Exactly(t, int64(3), metric.ActorsCount())

		_, err = node2.Spawn(ctx, actorName, actor)
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrActorAlreadyExists)

		// free resources
		require.NoError(t, node2.Stop(ctx))
		require.NoError(t, node1.Stop(ctx))
		require.NoError(t, node3.Stop(ctx))

		require.NoError(t, sd3.Close())
		require.NoError(t, sd2.Close())
		require.NoError(t, sd1.Close())

		// shutdown the nats server gracefully
		srv.Shutdown()
	})
	t.Run("SpawnOn with Zstandard compression", func(t *testing.T) {
		// create a context
		ctx := context.TODO()
		// start the NATS server
		srv := startNatsServer(t)

		// create and start system cluster
		node1, sd1 := startNATsSystem(t, srv.Addr().String(), withTestCompression(remote.ZstdCompression))
		peerAddress1 := node1.PeersAddress()
		require.NotEmpty(t, peerAddress1)
		require.NotNil(t, sd1)

		// create and start system cluster
		node2, sd2 := startNATsSystem(t, srv.Addr().String(), withTestCompression(remote.ZstdCompression))
		peerAddress2 := node2.PeersAddress()
		require.NotEmpty(t, peerAddress2)
		require.NotNil(t, sd2)

		// create and start system cluster
		node3, sd3 := startNATsSystem(t, srv.Addr().String(), withTestCompression(remote.ZstdCompression))
		peerAddress3 := node3.PeersAddress()
		require.NotEmpty(t, peerAddress3)
		require.NotNil(t, sd3)

		pause.For(time.Second)

		// we create three actors on node1 to simulate load
		for i := range 3 {
			_, err := node1.Spawn(ctx, fmt.Sprintf("actor1%d", i), NewMockActor())
			require.NoError(t, err)
		}

		// we create two actors on node2 to simulate load
		for i := range 2 {
			_, err := node2.Spawn(ctx, fmt.Sprintf("actor2%d", i), NewMockActor())
			require.NoError(t, err)
		}

		// we create two actors on node2 to simulate load
		for i := range 4 {
			_, err := node3.Spawn(ctx, fmt.Sprintf("actor3%d", i), NewMockActor())
			require.NoError(t, err)
		}

		pause.For(time.Second)

		// try creating an actor on node1 and it will be placed on node2
		actor := NewMockActor()
		actorName := "actorID"
		_, err := node1.SpawnOn(ctx, actorName, actor, WithPlacement(LeastLoad))
		require.NoError(t, err)

		pause.For(200 * time.Millisecond)

		metric := node2.Metric(ctx)
		require.Exactly(t, int64(3), metric.ActorsCount())

		_, err = node2.Spawn(ctx, actorName, actor)
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrActorAlreadyExists)

		// free resources
		require.NoError(t, node2.Stop(ctx))
		require.NoError(t, node1.Stop(ctx))
		require.NoError(t, node3.Stop(ctx))

		require.NoError(t, sd3.Close())
		require.NoError(t, sd2.Close())
		require.NoError(t, sd1.Close())

		// shutdown the nats server gracefully
		srv.Shutdown()
	})
	t.Run("SpawnOn with Gzip compression", func(t *testing.T) {
		// create a context
		ctx := context.TODO()
		// start the NATS server
		srv := startNatsServer(t)

		// create and start system cluster
		node1, sd1 := startNATsSystem(t, srv.Addr().String(), withTestCompression(remote.GzipCompression))
		peerAddress1 := node1.PeersAddress()
		require.NotEmpty(t, peerAddress1)
		require.NotNil(t, sd1)

		// create and start system cluster
		node2, sd2 := startNATsSystem(t, srv.Addr().String(), withTestCompression(remote.GzipCompression))
		peerAddress2 := node2.PeersAddress()
		require.NotEmpty(t, peerAddress2)
		require.NotNil(t, sd2)

		// create and start system cluster
		node3, sd3 := startNATsSystem(t, srv.Addr().String(), withTestCompression(remote.GzipCompression))
		peerAddress3 := node3.PeersAddress()
		require.NotEmpty(t, peerAddress3)
		require.NotNil(t, sd3)

		pause.For(time.Second)

		// we create three actors on node1 to simulate load
		for i := range 3 {
			_, err := node1.Spawn(ctx, fmt.Sprintf("actor1%d", i), NewMockActor())
			require.NoError(t, err)
		}

		// we create two actors on node2 to simulate load
		for i := range 2 {
			_, err := node2.Spawn(ctx, fmt.Sprintf("actor2%d", i), NewMockActor())
			require.NoError(t, err)
		}

		// we create two actors on node2 to simulate load
		for i := range 4 {
			_, err := node3.Spawn(ctx, fmt.Sprintf("actor3%d", i), NewMockActor())
			require.NoError(t, err)
		}

		pause.For(time.Second)

		// try creating an actor on node1 and it will be placed on node2
		actor := NewMockActor()
		actorName := "actorID"
		_, err := node1.SpawnOn(ctx, actorName, actor, WithPlacement(LeastLoad))
		require.NoError(t, err)

		pause.For(200 * time.Millisecond)

		metric := node2.Metric(ctx)
		require.Exactly(t, int64(3), metric.ActorsCount())

		_, err = node2.Spawn(ctx, actorName, actor)
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrActorAlreadyExists)

		// free resources
		require.NoError(t, node2.Stop(ctx))
		require.NoError(t, node1.Stop(ctx))
		require.NoError(t, node3.Stop(ctx))

		require.NoError(t, sd3.Close())
		require.NoError(t, sd2.Close())
		require.NoError(t, sd1.Close())

		// shutdown the nats server gracefully
		srv.Shutdown()
	})
	t.Run("SpawnOn happy path with role-based", func(t *testing.T) {
		// create a context
		ctx := context.TODO()
		// start the NATS server
		srv := startNatsServer(t)

		roles := []string{"backend", "api", "worker"}

		// create and start system cluster
		node1, sd1 := startNATsSystem(t, srv.Addr().String(), withTestRoles(roles...))
		peerAddress1 := node1.PeersAddress()
		require.NotEmpty(t, peerAddress1)
		require.NotNil(t, sd1)

		// create and start system cluster
		node2, sd2 := startNATsSystem(t, srv.Addr().String(), withTestRoles(roles...))
		peerAddress2 := node2.PeersAddress()
		require.NotEmpty(t, peerAddress2)
		require.NotNil(t, sd2)

		// create and start system cluster
		node3, sd3 := startNATsSystem(t, srv.Addr().String(), withTestRoles(roles...))
		peerAddress3 := node3.PeersAddress()
		require.NotEmpty(t, peerAddress3)
		require.NotNil(t, sd3)

		pause.For(time.Second)

		// create an actor on node1
		actor := NewMockActor()
		actorName := "actorID"
		role := "api"
		_, err := node1.SpawnOn(ctx, actorName, actor, WithRole(role))
		require.NoError(t, err)

		pause.For(200 * time.Millisecond)

		_, err = node2.Spawn(ctx, actorName, actor)
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrActorAlreadyExists)

		_, err = node1.SpawnOn(ctx, actorName, actor, WithRole(role))
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrActorAlreadyExists)

		// free resources
		require.NoError(t, node2.Stop(ctx))
		require.NoError(t, node1.Stop(ctx))
		require.NoError(t, node3.Stop(ctx))

		require.NoError(t, sd3.Close())
		require.NoError(t, sd2.Close())
		require.NoError(t, sd1.Close())

		// shutdown the nats server gracefully
		srv.Shutdown()
	})
	t.Run("SpawnOn when no peers found for the given role", func(t *testing.T) {
		// create a context
		ctx := context.TODO()
		// start the NATS server
		srv := startNatsServer(t)

		roles := []string{"backend", "api", "worker"}

		// create and start system cluster
		node1, sd1 := startNATsSystem(t, srv.Addr().String(), withTestRoles(roles...))
		peerAddress1 := node1.PeersAddress()
		require.NotEmpty(t, peerAddress1)
		require.NotNil(t, sd1)

		// create and start system cluster
		node2, sd2 := startNATsSystem(t, srv.Addr().String(), withTestRoles(roles...))
		peerAddress2 := node2.PeersAddress()
		require.NotEmpty(t, peerAddress2)
		require.NotNil(t, sd2)

		// create and start system cluster
		node3, sd3 := startNATsSystem(t, srv.Addr().String(), withTestRoles(roles...))
		peerAddress3 := node3.PeersAddress()
		require.NotEmpty(t, peerAddress3)
		require.NotNil(t, sd3)

		pause.For(time.Second)

		// create an actor on node1
		actor := NewMockActor()
		actorName := "actorID"
		role := "frontend"
		_, err := node1.SpawnOn(ctx, actorName, actor, WithRole(role))
		require.Error(t, err)
		assert.ErrorContains(t, err, fmt.Sprintf("no nodes with role %s found in the cluster", role))

		_, err = node3.SpawnOn(ctx, actorName, actor, WithRole(role))
		require.Error(t, err)
		assert.ErrorContains(t, err, fmt.Sprintf("no nodes with role %s found in the cluster", role))

		// free resources
		require.NoError(t, node2.Stop(ctx))
		require.NoError(t, node1.Stop(ctx))
		require.NoError(t, node3.Stop(ctx))

		require.NoError(t, sd3.Close())
		require.NoError(t, sd2.Close())
		require.NoError(t, sd1.Close())

		// shutdown the nats server gracefully
		srv.Shutdown()
	})

	t.Run("SpawnOn happy path with role-based and local placement", func(t *testing.T) {
		// create a context
		ctx := context.TODO()
		// start the NATS server
		srv := startNatsServer(t)

		roles := []string{"backend", "api", "worker"}

		// create and start system cluster
		node1, sd1 := startNATsSystem(t, srv.Addr().String(), withTestRoles(roles...))
		peerAddress1 := node1.PeersAddress()
		require.NotEmpty(t, peerAddress1)
		require.NotNil(t, sd1)

		// create and start system cluster
		node2, sd2 := startNATsSystem(t, srv.Addr().String(), withTestRoles(roles...))
		peerAddress2 := node2.PeersAddress()
		require.NotEmpty(t, peerAddress2)
		require.NotNil(t, sd2)

		// create and start system cluster
		node3, sd3 := startNATsSystem(t, srv.Addr().String(), withTestRoles(roles...))
		peerAddress3 := node3.PeersAddress()
		require.NotEmpty(t, peerAddress3)
		require.NotNil(t, sd3)

		pause.For(time.Second)

		// create an actor on node1
		actor := NewMockActor()
		actorName := "actorID"
		role := "api"
		_, err := node1.SpawnOn(ctx, actorName, actor, WithRole(role), WithPlacement(Local))
		require.NoError(t, err)

		pause.For(200 * time.Millisecond)
		actors, err := node1.Actors(ctx, time.Second)
		require.NoError(t, err)
		assert.Len(t, actors, 1)
		got := actors[0]
		assert.Equal(t, actorName, got.Name())

		_, err = node2.Spawn(ctx, actorName, actor)
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrActorAlreadyExists)

		_, err = node1.SpawnOn(ctx, actorName, actor, WithRole(role))
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrActorAlreadyExists)

		// free resources
		require.NoError(t, node2.Stop(ctx))
		require.NoError(t, node1.Stop(ctx))
		require.NoError(t, node3.Stop(ctx))

		require.NoError(t, sd3.Close())
		require.NoError(t, sd2.Close())
		require.NoError(t, sd1.Close())

		// shutdown the nats server gracefully
		srv.Shutdown()
	})
	t.Run("SpawnOn with round-robin placement", func(t *testing.T) {
		// create a context
		ctx := context.TODO()
		// start the NATS server
		srv := startNatsServer(t)

		// create and start system cluster
		node1, sd1 := startNATsSystem(t, srv.Addr().String())
		peerAddress1 := node1.PeersAddress()
		require.NotEmpty(t, peerAddress1)
		require.NotNil(t, sd1)

		// create and start system cluster
		node2, sd2 := startNATsSystem(t, srv.Addr().String())
		peerAddress2 := node2.PeersAddress()
		require.NotEmpty(t, peerAddress2)
		require.NotNil(t, sd2)

		// create and start system cluster
		node3, sd3 := startNATsSystem(t, srv.Addr().String())
		peerAddress3 := node3.PeersAddress()
		require.NotEmpty(t, peerAddress3)
		require.NotNil(t, sd3)

		pause.For(time.Second)

		// create an actor on node1
		actor := NewMockActor()
		actorName := "actorID"
		_, err := node1.SpawnOn(ctx, actorName, actor, WithPlacement(RoundRobin))
		require.NoError(t, err)

		pause.For(200 * time.Millisecond)

		// either we can locate the actor or try to recreate it
		_, err = node2.Spawn(ctx, actorName, actor)
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrActorAlreadyExists)

		// free resources
		require.NoError(t, node2.Stop(ctx))
		require.NoError(t, node1.Stop(ctx))
		require.NoError(t, node3.Stop(ctx))

		require.NoError(t, sd3.Close())
		require.NoError(t, sd2.Close())
		require.NoError(t, sd1.Close())

		// shutdown the nats server gracefully
		srv.Shutdown()
	})
	t.Run("SpawnOn with round-robin when getting next value failed", func(t *testing.T) {
		ctx := t.Context()
		clmock := mockcluster.NewCluster(t)
		system := newReplicationSystem(clmock)
		system.remoting = remoteclient.NewClient()
		system.remotingEnabled.Store(true)
		system.clusterEnabled.Store(true)

		peers := []*cluster.Peer{
			{Host: "10.0.0.2"},
			{Host: "10.0.0.3"},
		}

		actorName := "actorID"
		clmock.EXPECT().ActorExists(ctx, actorName).Return(false, nil).Once()
		clmock.EXPECT().Members(ctx).Return(peers, nil).Once()
		clmock.EXPECT().NextRoundRobinValue(ctx, cluster.ActorsRoundRobinKey).Return(-1, assert.AnError).Once()

		actor := NewMockActor()
		_, err := system.SpawnOn(ctx, actorName, actor, WithPlacement(RoundRobin))
		require.Error(t, err)
		assert.ErrorIs(t, err, assert.AnError)
	})

	t.Run("SpawnOn with WithDataCenter delegates to spawnOnDatacenter", func(t *testing.T) {
		ctx := context.Background()
		remotingMock := mocksremote.NewClient(t)
		targetDC := datacenter.DataCenter{Name: "dc-west", Region: "r", Zone: "z"}
		sys := startDatacenterSystem(t, func(_ context.Context) ([]datacenter.DataCenterRecord, error) {
			return []datacenter.DataCenterRecord{{
				ID:        targetDC.ID(),
				State:     datacenter.DataCenterActive,
				Endpoints: []string{"127.0.0.1:9999"},
			}}, nil
		}, remotingMock)

		remotingMock.EXPECT().
			RemoteSpawn(mock.Anything, "127.0.0.1", 9999, mock.MatchedBy(func(req *remote.SpawnRequest) bool {
				return req.Name == "actor-1" &&
					req.Kind != "" &&
					req.Relocatable == true &&
					req.EnableStashing == false &&
					req.Dispatcher == "db"
			})).
			Return(new("goakt://test@127.0.0.1:9000/actor"), nil).
			Once()

		actor := NewMockActor()
		_, err := sys.SpawnOn(ctx, "actor-1", actor, WithDataCenter(&targetDC), WithDispatcher("db"))
		require.NoError(t, err)
		remotingMock.AssertExpectations(t)
	})
	t.Run("With Spawn when RemoteSpawn fails", func(t *testing.T) {
		ctx := context.TODO()
		remotingMock := mocksremote.NewClient(t)
		clusterMock := mockcluster.NewCluster(t)

		system := newReplicationSystem(clusterMock)
		system.remoting = remotingMock
		system.remotingEnabled.Store(true)

		host := "127.0.0.1"
		port := 9000
		actorName := "actorID"
		actor := NewMockActor()

		remotingMock.EXPECT().
			RemoteSpawn(mock.Anything, host, port, mock.MatchedBy(func(req *remote.SpawnRequest) bool {
				return req.Name == actorName && req.Kind != "" && req.Dispatcher == "db"
			})).
			Return(nil, assert.AnError).
			Once()

		pid, err := system.Spawn(ctx, actorName, actor, WithHostAndPort(host, port), WithDispatcher("db"))
		require.Error(t, err)
		assert.ErrorIs(t, err, assert.AnError)
		assert.Nil(t, pid)
	})
	t.Run("With a top-level name equal to a child's name", func(t *testing.T) {
		ctx := context.TODO()
		sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))

		pause.For(time.Second)

		parent, err := sys.Spawn(ctx, "p1", NewMockSupervisor())
		require.NoError(t, err)
		child, err := parent.SpawnChild(ctx, "kid", NewMockSupervised())
		require.NoError(t, err)

		// a running child named kid does not satisfy a top-level spawn of kid
		topLevel, err := sys.Spawn(ctx, "kid", NewMockActor())
		require.NoError(t, err)
		require.NotSame(t, child, topLevel)
		require.True(t, strings.HasSuffix(topLevel.ID(), "/kid"), topLevel.ID())
		require.False(t, strings.HasSuffix(topLevel.ID(), "/p1/kid"), topLevel.ID())
		require.True(t, child.IsRunning())
		require.True(t, topLevel.IsRunning())

		// the bare name now resolves the top-level actor, whose ID matches it exactly
		actual, err := sys.ActorOf(ctx, "kid")
		require.NoError(t, err)
		require.Same(t, topLevel, actual)

		actual, err = sys.ActorOf(ctx, "p1/kid")
		require.NoError(t, err)
		require.Same(t, child, actual)

		// the same holds for SpawnNamedFromFunc
		fnChild, err := parent.SpawnChild(ctx, "kid2", NewMockSupervised())
		require.NoError(t, err)

		fnTopLevel, err := sys.SpawnNamedFromFunc(ctx, "kid2", func(context.Context, any) error { return nil })
		require.NoError(t, err)
		require.NotSame(t, fnChild, fnTopLevel)
		require.False(t, strings.HasSuffix(fnTopLevel.ID(), "/p1/kid2"), fnTopLevel.ID())

		// a top-level name cannot take a child's qualified name
		_, err = sys.Spawn(ctx, "p1/kid", NewMockActor())
		require.Error(t, err)
		_, err = sys.SpawnNamedFromFunc(ctx, "p1/kid", func(context.Context, any) error { return nil })
		require.Error(t, err)

		require.NoError(t, sys.Stop(ctx))
	})
	t.Run("With Kill then Spawn returning a new running actor", func(t *testing.T) {
		// one processor keeps the death watch from handling the killed actor's
		// Terminated before the name is spawned again
		singleProcessor(t)
		ctx := context.Background()
		system, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, system.Start(ctx))
		t.Cleanup(func() { require.NoError(t, system.Stop(ctx)) })

		killed, err := system.Spawn(ctx, "worker", NewMockActor())
		require.NoError(t, err)
		actors := system.NumActors()

		require.NoError(t, system.Kill(ctx, "worker"))

		spawned, err := system.Spawn(ctx, "worker", NewMockActor())
		require.NoError(t, err)
		require.NotSame(t, killed, spawned)
		require.True(t, spawned.IsRunning())
		require.Equal(t, actors, system.NumActors())

		// the death watch handling the old Terminated leaves the new actor in place
		pause.For(100 * time.Millisecond)
		found, err := system.ActorOf(ctx, "worker")
		require.NoError(t, err)
		require.Same(t, spawned, found)
		require.Equal(t, actors, system.NumActors())
	})
	t.Run("With Kill then lookups finding no actor", func(t *testing.T) {
		singleProcessor(t)
		ctx := context.Background()
		system, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, system.Start(ctx))
		t.Cleanup(func() { require.NoError(t, system.Stop(ctx)) })

		_, err = system.Spawn(ctx, "worker", NewMockActor())
		require.NoError(t, err)
		actors := system.NumActors()

		require.NoError(t, system.Kill(ctx, "worker"))

		_, err = system.ActorOf(ctx, "worker")
		require.ErrorIs(t, err, gerrors.ErrActorNotFound)

		exists, err := system.ActorExists(ctx, "worker")
		require.NoError(t, err)
		require.False(t, exists)

		require.ErrorIs(t, system.Kill(ctx, "worker"), gerrors.ErrActorNotFound)
		require.Equal(t, actors-1, system.NumActors())
	})
	t.Run("With Kill then Spawn in cluster mode writing over the stopped actor's record", func(t *testing.T) {
		// one processor keeps the death watch from removing the killed actor's
		// registry record before the name is spawned again
		singleProcessor(t)
		ctx := context.TODO()
		srv := startNatsServer(t)

		node, sd := startNATsSystem(t, srv.Addr().String())
		require.NotNil(t, sd)

		killed, err := node.Spawn(ctx, "worker", NewMockActor())
		require.NoError(t, err)
		require.NoError(t, node.Kill(ctx, "worker"))

		spawned, err := node.Spawn(ctx, "worker", NewMockActor())
		require.NoError(t, err)
		require.NotSame(t, killed, spawned)
		require.True(t, spawned.IsRunning())

		// the death watch removal is fenced by the killed incarnation, so the
		// new actor's record survives it
		pause.For(time.Second)
		exists, err := node.(*actorSystem).getCluster().ActorExists(ctx, "worker")
		require.NoError(t, err)
		require.True(t, exists)

		require.NoError(t, node.Stop(ctx))
		require.NoError(t, sd.Close())
		srv.Shutdown()
	})
	t.Run("With a name held by an actor that is not running", func(t *testing.T) {
		ctx := context.Background()
		system, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, system.Start(ctx))
		t.Cleanup(func() { require.NoError(t, system.Stop(ctx)) })

		// an actor that holds its name without running is alive or not gone
		// yet, so the name is taken whichever of these states it is in
		states := map[string]pidState{
			"suspended":   suspendedState,
			"stopping":    stoppingState,
			"passivating": passivatingState,
		}

		for label, state := range states {
			holder, err := system.Spawn(ctx, label, NewMockActor())
			require.NoError(t, err)
			actors := system.NumActors()
			holder.setState(state, true)
			t.Cleanup(func() { holder.setState(state, false) })
			require.False(t, holder.IsRunning(), label)

			second := NewMockRestartFailingActor()
			pid, err := system.Spawn(ctx, label, second)
			require.ErrorIs(t, err, gerrors.ErrActorAlreadyExists, label)
			require.Nil(t, pid, label)

			fromFunc, err := system.SpawnNamedFromFunc(ctx, label, func(context.Context, any) error { return nil })
			require.ErrorIs(t, err, gerrors.ErrActorAlreadyExists, label)
			require.Nil(t, fromFunc, label)

			// no second actor was started, and the holder still owns the name
			require.Zero(t, second.starts.Load(), label)
			require.Equal(t, actors, system.NumActors(), label)
			node, ok := system.tree().node(holder.ID())
			require.True(t, ok, label)
			require.Same(t, holder, node.value(), label)

			// once the holder runs again, a spawn of the name returns it
			holder.setState(state, false)
			pid, err = system.Spawn(ctx, label, second)
			require.NoError(t, err, label)
			require.Same(t, holder, pid, label)
			require.Zero(t, second.starts.Load(), label)
		}
	})
	t.Run("With a suspended actor killed then spawned again", func(t *testing.T) {
		ctx := context.Background()
		system, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, system.Start(ctx))
		t.Cleanup(func() { require.NoError(t, system.Stop(ctx)) })

		suspended, err := system.Spawn(ctx, "worker", NewMockActor())
		require.NoError(t, err)
		suspended.suspend("test")

		_, err = system.Spawn(ctx, "worker", NewMockActor())
		require.ErrorIs(t, err, gerrors.ErrActorAlreadyExists)

		// killing the suspended actor frees the name
		require.NoError(t, system.Kill(ctx, "worker"))

		spawned, err := system.Spawn(ctx, "worker", NewMockActor())
		require.NoError(t, err)
		require.NotSame(t, suspended, spawned)
		require.True(t, spawned.IsRunning())
	})
	t.Run("With SpawnSingleton on a name held by a suspended actor", func(t *testing.T) {
		ctx := context.Background()
		system := newSingletonClusterSystem(t)
		clusterMock := mockcluster.NewCluster(t)

		system.locker.Lock()
		system.cluster = clusterMock
		system.locker.Unlock()

		// one claim only: the second spawn is refused before it builds an actor
		clusterMock.EXPECT().ActorExists(mock.Anything, "singleton").Return(false, nil).Twice()
		clusterMock.EXPECT().PutActor(mock.Anything, mock.Anything).Return(nil).Once()

		holder, err := system.spawnSingletonOnLocal(ctx, "singleton", NewMockActor(), nil, time.Second, 100*time.Millisecond, 1, nil)
		require.NoError(t, err)
		// this bare system has no singleton manager to parent the actor, so it
		// is registered in the tree by hand
		require.NoError(t, system.tree().addRootNode(holder))
		holder.setState(suspendedState, true)

		second := NewMockRestartFailingActor()
		pid, err := system.spawnSingletonOnLocal(ctx, "singleton", second, nil, time.Second, 100*time.Millisecond, 1, nil)
		require.ErrorIs(t, err, gerrors.ErrActorAlreadyExists)
		require.Nil(t, pid)
		require.Zero(t, second.starts.Load())
	})
}

func TestSpawnInitTimeoutOption(t *testing.T) {
	ctx := context.TODO()
	sys, err := NewActorSystem("testSys",
		WithLogger(log.DiscardLogger),
		WithActorInitTimeout(time.Second))
	require.NoError(t, err)
	require.NoError(t, sys.Start(ctx))

	t.Run("override is applied", func(t *testing.T) {
		pid, err := sys.Spawn(ctx, "override", NewMockActor(), WithInitTimeout(5*time.Second))
		require.NoError(t, err)
		require.NotNil(t, pid.initTimeout.Load())
		require.Equal(t, 5*time.Second, pid.effectiveInitTimeout())
	})

	t.Run("system default is used when unset", func(t *testing.T) {
		pid, err := sys.Spawn(ctx, "inherited", NewMockActor())
		require.NoError(t, err)
		require.Nil(t, pid.initTimeout.Load())
		require.Equal(t, time.Second, pid.effectiveInitTimeout())
	})

	t.Cleanup(func() {
		require.NoError(t, sys.Stop(ctx))
	})
}

func TestWireSpawnOptionsDispatcher(t *testing.T) {
	ctx := context.TODO()
	sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, sys.Start(ctx))
	t.Cleanup(func() { _ = sys.Stop(ctx) })
	x := sys.(*actorSystem)

	t.Run("replays the dispatcher the record names", func(t *testing.T) {
		props := internalpb.Actor_builder{
			Address:     address.New("relocated", "testSys", "127.0.0.1", 0).String(),
			Type:        types.Name(NewMockActor()),
			Relocatable: true,
			Dispatcher:  new("db"),
		}.Build()

		opts, err := x.wireSpawnOptions(props)
		require.NoError(t, err)
		require.Equal(t, "db", newSpawnConfig(opts...).dispatcher)
	})

	t.Run("leaves the default dispatcher when the record names none", func(t *testing.T) {
		props := internalpb.Actor_builder{
			Address:     address.New("relocated-default", "testSys", "127.0.0.1", 0).String(),
			Type:        types.Name(NewMockActor()),
			Relocatable: true,
		}.Build()

		opts, err := x.wireSpawnOptions(props)
		require.NoError(t, err)
		require.Empty(t, newSpawnConfig(opts...).dispatcher)
	})
}

func TestWireSpawnOptionsInitTimeout(t *testing.T) {
	ctx := context.TODO()
	sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, sys.Start(ctx))
	x := sys.(*actorSystem)

	t.Run("replays an explicit override", func(t *testing.T) {
		props := internalpb.Actor_builder{
			Address:     address.New("relocated", "testSys", "127.0.0.1", 0).String(),
			Type:        types.Name(NewMockActor()),
			Relocatable: true,
			InitTimeout: durationpb.New(4 * time.Second),
		}.Build()

		opts, err := x.wireSpawnOptions(props)
		require.NoError(t, err)

		cfg := newSpawnConfig(opts...)
		require.NotNil(t, cfg.initTimeout)
		require.Equal(t, 4*time.Second, *cfg.initTimeout)
	})

	t.Run("leaves the timeout unset when the record carries none", func(t *testing.T) {
		props := internalpb.Actor_builder{
			Address:     address.New("relocated-default", "testSys", "127.0.0.1", 0).String(),
			Type:        types.Name(NewMockActor()),
			Relocatable: true,
		}.Build()

		opts, err := x.wireSpawnOptions(props)
		require.NoError(t, err)

		cfg := newSpawnConfig(opts...)
		require.Nil(t, cfg.initTimeout)
	})

	t.Cleanup(func() {
		require.NoError(t, sys.Stop(ctx))
	})
}

func TestRemoteSpawnInitTimeout(t *testing.T) {
	ctx := context.TODO()
	ports := dynaport.Get(1)
	host := "127.0.0.1"

	sys, err := NewActorSystem("testSys",
		WithLogger(log.DiscardLogger),
		WithActorInitTimeout(2*time.Second),
		WithRemote(remote.NewConfig(host, ports[0])))
	require.NoError(t, err)
	require.NoError(t, sys.Start(ctx))

	actor := NewMockActor()
	require.NoError(t, sys.Register(ctx, actor))

	remoting := remoteclient.NewClient()

	t.Run("override travels to the hosting node", func(t *testing.T) {
		actorName := "remote-override"
		_, err = remoting.RemoteSpawn(ctx, host, ports[0], &remote.SpawnRequest{
			Name:        actorName,
			Kind:        types.Name(actor),
			InitTimeout: 6 * time.Second,
		})
		require.NoError(t, err)

		node, ok := sys.(*actorSystem).actors.nodeByName(actorName)
		require.True(t, ok)
		pid := node.value()
		require.NotNil(t, pid)
		require.NotNil(t, pid.initTimeout.Load())
		require.Equal(t, 6*time.Second, pid.effectiveInitTimeout())
	})

	t.Run("hosting node default is used when the request carries none", func(t *testing.T) {
		actorName := "remote-default"
		_, err = remoting.RemoteSpawn(ctx, host, ports[0], &remote.SpawnRequest{
			Name: actorName,
			Kind: types.Name(actor),
		})
		require.NoError(t, err)

		node, ok := sys.(*actorSystem).actors.nodeByName(actorName)
		require.True(t, ok)
		pid := node.value()
		require.NotNil(t, pid)
		require.Nil(t, pid.initTimeout.Load())
		require.Equal(t, 2*time.Second, pid.effectiveInitTimeout())
	})

	t.Run("Spawn with host and port carries the override", func(t *testing.T) {
		actorName := "remote-spawn-api"
		_, err = sys.Spawn(ctx, actorName, NewMockActor(),
			WithHostAndPort(host, ports[0]),
			WithInitTimeout(7*time.Second))
		require.NoError(t, err)

		node, ok := sys.(*actorSystem).actors.nodeByName(actorName)
		require.True(t, ok)
		pid := node.value()
		require.NotNil(t, pid)
		require.NotNil(t, pid.initTimeout.Load())
		require.Equal(t, 7*time.Second, pid.effectiveInitTimeout())
	})

	remoting.Close()
	t.Cleanup(func() {
		require.NoError(t, sys.Stop(ctx))
	})
}

func TestSpawnOnDatacenter(t *testing.T) {
	ctx := context.Background()

	t.Run("returns ErrDataCenterNotReady when controller is nil", func(t *testing.T) {
		dcConfig := datacenter.NewConfig()
		dcConfig.ControlPlane = &MockControlPlane{}
		dcConfig.DataCenter = datacenter.DataCenter{Name: "local", Region: "r", Zone: "z"}

		sys := newReplicationSystem(mockcluster.NewCluster(t))
		sys.remoting = mocksremote.NewClient(t)
		sys.remotingEnabled.Store(true)
		sys.clusterConfig = NewClusterConfig().WithDataCenter(dcConfig)
		sys.dataCenterController = nil

		config := newSpawnConfig(WithDataCenter(&datacenter.DataCenter{Name: "dc-west", Region: "r", Zone: "z"}))
		actor := NewMockActor()

		_, err := sys.spawnOnDatacenter(ctx, "actor-1", actor, config)
		require.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrDataCenterNotReady)
	})

	t.Run("returns ErrDataCenterStaleRecords when cache is stale", func(t *testing.T) {
		dcConfig := datacenter.NewConfig()
		dcConfig.ControlPlane = &MockControlPlane{
			listActive: func(context.Context) ([]datacenter.DataCenterRecord, error) {
				return []datacenter.DataCenterRecord{{
					ID:        "dc-west",
					State:     datacenter.DataCenterActive,
					Endpoints: []string{"127.0.0.1:9999"},
				}}, nil
			},
		}
		dcConfig.DataCenter = datacenter.DataCenter{Name: "local", Region: "r", Zone: "z"}
		dcConfig.MaxCacheStaleness = 1 * time.Millisecond
		dcConfig.CacheRefreshInterval = 5 * time.Millisecond

		controller, err := datacentercontroller.NewController(dcConfig, []string{"127.0.0.1:8080"})
		require.NoError(t, err)
		startCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err = controller.Start(startCtx)
		cancel()
		require.NoError(t, err)
		t.Cleanup(func() {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), time.Second)
			_ = controller.Stop(stopCtx)
			stopCancel()
		})

		// Wait until cache is stale (past MaxCacheStaleness)
		pause.For(5 * time.Millisecond)

		sys := newReplicationSystem(mockcluster.NewCluster(t))
		sys.remoting = mocksremote.NewClient(t)
		sys.remotingEnabled.Store(true)
		sys.clusterConfig = NewClusterConfig().WithDataCenter(dcConfig)
		sys.dataCenterController = controller

		config := newSpawnConfig(WithDataCenter(&datacenter.DataCenter{Name: "dc-west", Region: "r", Zone: "z"}))
		actor := NewMockActor()

		_, err = sys.spawnOnDatacenter(ctx, "actor-1", actor, config)
		require.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrDataCenterStaleRecords)
	})

	t.Run("returns ErrDataCenterRecordNotFound when target DC not in active records", func(t *testing.T) {
		remotingMock := mocksremote.NewClient(t)
		sys := startDatacenterSystem(t, func(_ context.Context) ([]datacenter.DataCenterRecord, error) {
			return []datacenter.DataCenterRecord{{
				ID:        "dc-other",
				State:     datacenter.DataCenterActive,
				Endpoints: []string{"127.0.0.1:9999"},
			}}, nil
		}, remotingMock)

		config := newSpawnConfig(WithDataCenter(&datacenter.DataCenter{Name: "dc-west", Region: "r", Zone: "z"}))
		actor := NewMockActor()

		_, err := sys.spawnOnDatacenter(ctx, "actor-1", actor, config)
		require.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrDataCenterRecordNotFound)
	})

	t.Run("returns ErrDataCenterRecordNotFound when no active records", func(t *testing.T) {
		remotingMock := mocksremote.NewClient(t)
		sys := startDatacenterSystem(t, func(_ context.Context) ([]datacenter.DataCenterRecord, error) {
			return nil, nil
		}, remotingMock)

		config := newSpawnConfig(WithDataCenter(&datacenter.DataCenter{Name: "dc-west", Region: "r", Zone: "z"}))
		actor := NewMockActor()

		_, err := sys.spawnOnDatacenter(ctx, "actor-1", actor, config)
		require.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrDataCenterRecordNotFound)
	})

	t.Run("returns ErrDataCenterRecordNotFound when target DC record exists but state is not ACTIVE", func(t *testing.T) {
		remotingMock := mocksremote.NewClient(t)
		targetDC := datacenter.DataCenter{Name: "dc-west", Region: "r", Zone: "z"}
		sys := startDatacenterSystem(t, func(_ context.Context) ([]datacenter.DataCenterRecord, error) {
			return []datacenter.DataCenterRecord{{
				ID:        targetDC.ID(),
				State:     datacenter.DataCenterDraining,
				Endpoints: []string{"127.0.0.1:9999"},
			}}, nil
		}, remotingMock)

		config := newSpawnConfig(WithDataCenter(&targetDC))
		actor := NewMockActor()

		_, err := sys.spawnOnDatacenter(ctx, "actor-1", actor, config)
		require.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrDataCenterRecordNotFound)
	})

	t.Run("returns error when endpoint has invalid host:port format", func(t *testing.T) {
		remotingMock := mocksremote.NewClient(t)
		targetDC := datacenter.DataCenter{Name: "dc-west", Region: "r", Zone: "z"}
		sys := startDatacenterSystem(t, func(_ context.Context) ([]datacenter.DataCenterRecord, error) {
			return []datacenter.DataCenterRecord{{
				ID:        targetDC.ID(),
				State:     datacenter.DataCenterActive,
				Endpoints: []string{"no-colon-invalid"},
			}}, nil
		}, remotingMock)

		config := newSpawnConfig(WithDataCenter(&targetDC))
		actor := NewMockActor()

		_, err := sys.spawnOnDatacenter(ctx, "actor-1", actor, config)
		require.Error(t, err)
		assert.ErrorContains(t, err, "failed to split host and port from endpoint")
	})

	t.Run("returns error when endpoint port is not numeric", func(t *testing.T) {
		remotingMock := mocksremote.NewClient(t)
		targetDC := datacenter.DataCenter{Name: "dc-west", Region: "r", Zone: "z"}
		sys := startDatacenterSystem(t, func(_ context.Context) ([]datacenter.DataCenterRecord, error) {
			return []datacenter.DataCenterRecord{{
				ID:        targetDC.ID(),
				State:     datacenter.DataCenterActive,
				Endpoints: []string{"127.0.0.1:notaport"},
			}}, nil
		}, remotingMock)

		config := newSpawnConfig(WithDataCenter(&targetDC))
		actor := NewMockActor()

		_, err := sys.spawnOnDatacenter(ctx, "actor-1", actor, config)
		require.Error(t, err)
		assert.ErrorContains(t, err, "failed to convert port to int")
	})

	t.Run("returns RemoteSpawn error when remoting fails", func(t *testing.T) {
		remotingMock := mocksremote.NewClient(t)
		targetDC := datacenter.DataCenter{Name: "dc-west", Region: "r", Zone: "z"}
		sys := startDatacenterSystem(t, func(_ context.Context) ([]datacenter.DataCenterRecord, error) {
			return []datacenter.DataCenterRecord{{
				ID:        targetDC.ID(),
				State:     datacenter.DataCenterActive,
				Endpoints: []string{"127.0.0.1:9999"},
			}}, nil
		}, remotingMock)

		remotingMock.EXPECT().
			RemoteSpawn(mock.Anything, "127.0.0.1", 9999, mock.MatchedBy(func(req *remote.SpawnRequest) bool {
				return req.Name == "actor-1" && req.Kind != "" && !req.Relocatable
			})).
			Return(nil, gerrors.ErrTypeNotRegistered).
			Once()

		config := newSpawnConfig(WithDataCenter(&targetDC), WithRelocationDisabled())
		actor := NewMockActor()

		_, err := sys.spawnOnDatacenter(ctx, "actor-1", actor, config)
		require.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrTypeNotRegistered)
	})

	t.Run("succeeds and calls RemoteSpawn with correct request", func(t *testing.T) {
		remotingMock := mocksremote.NewClient(t)
		targetDC := datacenter.DataCenter{Name: "dc-west", Region: "r", Zone: "z"}
		sys := startDatacenterSystem(t, func(_ context.Context) ([]datacenter.DataCenterRecord, error) {
			return []datacenter.DataCenterRecord{{
				ID:        targetDC.ID(),
				State:     datacenter.DataCenterActive,
				Endpoints: []string{"127.0.0.1:9999"},
			}}, nil
		}, remotingMock)

		remotingMock.EXPECT().
			RemoteSpawn(mock.Anything, "127.0.0.1", 9999, mock.MatchedBy(func(req *remote.SpawnRequest) bool {
				return req.Name == "actor-1" &&
					req.Kind != "" &&
					req.Relocatable == true &&
					req.EnableStashing == false
			})).
			Return(new("goakt://test@127.0.0.1:9000/actor"), nil).
			Once()

		config := newSpawnConfig(WithDataCenter(&targetDC))
		actor := NewMockActor()

		_, err := sys.spawnOnDatacenter(ctx, "actor-1", actor, config)
		require.NoError(t, err)
		remotingMock.AssertExpectations(t)
	})

	t.Run("passes relocatable and passivation from config to RemoteSpawn", func(t *testing.T) {
		remotingMock := mocksremote.NewClient(t)
		targetDC := datacenter.DataCenter{Name: "dc-west", Region: "r", Zone: "z"}
		passivationStrategy := passivation.NewTimeBasedStrategy(30 * time.Second)
		sys := startDatacenterSystem(t, func(_ context.Context) ([]datacenter.DataCenterRecord, error) {
			return []datacenter.DataCenterRecord{{
				ID:        targetDC.ID(),
				State:     datacenter.DataCenterActive,
				Endpoints: []string{"192.168.1.10:9000"},
			}}, nil
		}, remotingMock)

		remotingMock.EXPECT().
			RemoteSpawn(mock.Anything, "192.168.1.10", 9000, mock.MatchedBy(func(req *remote.SpawnRequest) bool {
				return req.Relocatable == false &&
					req.PassivationStrategy != nil &&
					req.EnableStashing == true
			})).
			Return(new("goakt://test@127.0.0.1:9000/actor"), nil).
			Once()

		config := newSpawnConfig(
			WithDataCenter(&targetDC),
			WithRelocationDisabled(),
			WithPassivationStrategy(passivationStrategy),
			WithStashing(),
		)
		actor := NewMockActor()

		_, err := sys.spawnOnDatacenter(ctx, "actor-2", actor, config)
		require.NoError(t, err)
		remotingMock.AssertExpectations(t)
	})
}

func TestRecreateActorFromWireRestoresRecordOnFailure(t *testing.T) {
	// releaseDepartedEntry removes the registry record before the respawn; when
	// the respawn then fails, the record must be restored so the actor stays
	// recoverable instead of being silently lost
	clusterMock := mockcluster.NewCluster(t)
	system := newReplicationSystem(clusterMock)
	system.registry = types.NewRegistry()
	system.reflection = newReflection(system.registry)

	departedNode := "127.0.0.1:8080"
	record := internalpb.Actor_builder{
		Address:     address.New("phoenix", system.name, "127.0.0.1", 8080).String(),
		Type:        "unregistered.Type",
		Relocatable: true,
	}.Build()

	clusterMock.EXPECT().GetActor(mock.Anything, "phoenix").Return(record, nil).Once()
	clusterMock.EXPECT().RemoveActor(mock.Anything, "phoenix", mock.Anything).Return(nil, nil).Once()
	// the restore after the failed instantiation
	clusterMock.EXPECT().PutActor(mock.Anything, record).Return(nil).Once()

	err := system.recreateActorFromWire(context.Background(), record, departedNode)
	require.Error(t, err)
	clusterMock.AssertExpectations(t)
}

func TestRecreateActorFromWireRestoreFailureKeepsRespawnError(t *testing.T) {
	// a failed restore is logged, not propagated: the caller reports the
	// respawn error itself
	clusterMock := mockcluster.NewCluster(t)
	system := newReplicationSystem(clusterMock)
	system.registry = types.NewRegistry()
	system.reflection = newReflection(system.registry)

	departedNode := "127.0.0.1:8080"
	record := internalpb.Actor_builder{
		Address:     address.New("phoenix", system.name, "127.0.0.1", 8080).String(),
		Type:        "unregistered.Type",
		Relocatable: true,
	}.Build()

	clusterMock.EXPECT().GetActor(mock.Anything, "phoenix").Return(record, nil).Once()
	clusterMock.EXPECT().RemoveActor(mock.Anything, "phoenix", mock.Anything).Return(nil, nil).Once()
	clusterMock.EXPECT().PutActor(mock.Anything, record).Return(assert.AnError).Once()

	err := system.recreateActorFromWire(context.Background(), record, departedNode)
	require.Error(t, err)
	require.NotErrorIs(t, err, assert.AnError)
	clusterMock.AssertExpectations(t)
}

func TestRecreateActorFromWireRestoresRecordOnSpawnOptionsFailure(t *testing.T) {
	// the actor type is registered but its serialized dependencies cannot be
	// rebuilt: the record must be restored so the actor stays recoverable
	clusterMock := mockcluster.NewCluster(t)
	system := newReplicationSystem(clusterMock)
	system.registry = types.NewRegistry()
	system.registry.Register(new(MockActor))
	system.reflection = newReflection(system.registry)

	departedNode := "127.0.0.1:8080"
	record := internalpb.Actor_builder{
		Address:     address.New("phoenix", system.name, "127.0.0.1", 8080).String(),
		Type:        types.Name(new(MockActor)),
		Relocatable: true,
		Dependencies: []*internalpb.Dependency{
			internalpb.Dependency_builder{TypeName: "unregistered.Dependency"}.Build(),
		},
	}.Build()

	clusterMock.EXPECT().GetActor(mock.Anything, "phoenix").Return(record, nil).Once()
	clusterMock.EXPECT().RemoveActor(mock.Anything, "phoenix", mock.Anything).Return(nil, nil).Once()
	clusterMock.EXPECT().PutActor(mock.Anything, record).Return(nil).Once()

	err := system.recreateActorFromWire(context.Background(), record, departedNode)
	require.Error(t, err)
	clusterMock.AssertExpectations(t)
}

func TestSpawnPublishFailureStopsActor(t *testing.T) {
	// a spawn whose synchronous cluster publication fails must return the
	// error and leave nothing behind: the actor is stopped and removed
	ctx := context.Background()
	sys, err := NewActorSystem("spawn-publish-failure", WithLogger(log.DiscardLogger))
	require.NoError(t, err)

	actorSystem := sys.(*actorSystem)
	require.NoError(t, actorSystem.Start(ctx))

	pause.For(time.Second)

	clusterMock := mockcluster.NewCluster(t)

	actorSystem.locker.Lock()
	actorSystem.cluster = clusterMock
	actorSystem.locker.Unlock()
	actorSystem.clusterEnabled.Store(true)

	t.Cleanup(func() {
		actorSystem.clusterEnabled.Store(false)
		actorSystem.locker.Lock()
		actorSystem.cluster = nil
		actorSystem.locker.Unlock()
		assert.NoError(t, actorSystem.Stop(ctx))
	})

	actorName := "publish-failure"
	removed := make(chan struct{}, 1)
	clusterMock.EXPECT().ActorExists(mock.Anything, actorName).Return(false, nil).Once()
	clusterMock.EXPECT().PutActor(mock.Anything, mock.Anything).Return(assert.AnError).Once()
	// the rollback stops the actor, whose death watch removes it from the cluster
	clusterMock.EXPECT().RemoveActor(mock.Anything, actorName, mock.Anything).RunAndReturn(func(context.Context, string, string) (*internalpb.Actor, error) {
		removed <- struct{}{}
		return nil, nil
	}).Once()

	pid, err := actorSystem.Spawn(ctx, actorName, NewMockActor())
	require.Error(t, err)
	assert.ErrorIs(t, err, assert.AnError)
	assert.Nil(t, pid)

	// the death watch removes the failed actor asynchronously
	select {
	case <-removed:
	case <-time.After(time.Second):
		t.Fatal("failed spawn must remove the actor from the cluster")
	}

	_, ok := actorSystem.actors.nodeByName(actorName)
	require.False(t, ok, "failed spawn must leave no actor behind")
}

func TestSpawnSingletonPublishFailureLeavesNothingBehind(t *testing.T) {
	// a singleton spawn whose synchronous cluster publication fails must
	// leave no actor behind so the singleton can be created elsewhere
	ctx := context.Background()
	sys, err := NewActorSystem("singleton-publish-failure", WithLogger(log.DiscardLogger))
	require.NoError(t, err)

	actorSystem := sys.(*actorSystem)
	require.NoError(t, actorSystem.Start(ctx))

	pause.For(time.Second)

	clusterMock := mockcluster.NewCluster(t)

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

	actorName := "singleton-publish-failure"
	clusterMock.EXPECT().ActorExists(mock.Anything, actorName).Return(false, nil).Once()
	clusterMock.EXPECT().PutActor(mock.Anything, mock.Anything).Return(assert.AnError).Once()
	// the death watch removes the failed actor from the cluster best-effort
	clusterMock.EXPECT().RemoveActor(mock.Anything, actorName, mock.Anything).Return(nil, nil).Maybe()

	pid, err := actorSystem.spawnSingletonOnLocal(ctx, actorName, NewMockActor(), nil, time.Second, 100*time.Millisecond, 1, nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, assert.AnError)
	assert.Nil(t, pid)

	require.Eventually(t, func() bool {
		_, ok := actorSystem.actors.nodeByName(actorName)
		return !ok
	}, time.Second, 10*time.Millisecond, "failed singleton spawn must leave no actor behind")
}

// TestSpawnOnImmediateCrossNodeVisibility is the regression test for
// https://github.com/Tochemey/goakt/issues/1263: SpawnOn only returns once the
// actor's registry record is written to the cluster store, so an immediate
// name-based lookup and send from another node must succeed without retries.
func TestSpawnOnImmediateCrossNodeVisibility(t *testing.T) {
	ctx := context.Background()

	// start the NATS server
	srv := startNatsServer(t)
	t.Cleanup(srv.Shutdown)

	systems, providers := startNATsSystems(t, srv.Addr().String(), 2)
	node1, node2 := systems[0], systems[1]
	sd1, sd2 := providers[0], providers[1]

	t.Cleanup(func() {
		assert.NoError(t, node1.Stop(ctx))
		assert.NoError(t, node2.Stop(ctx))
		assert.NoError(t, sd1.Close())
		assert.NoError(t, sd2.Close())
	})

	// each actor spawned on node1 must be resolvable and reachable from node2
	// immediately, with no retry and no settling pause
	for i := range 10 {
		name := fmt.Sprintf("cross-node-%d", i)

		pid, err := node1.SpawnOn(ctx, name, NewMockActor(), WithPlacement(Local))
		require.NoError(t, err)
		require.NotNil(t, pid)

		remotePID, err := node2.ActorOf(ctx, name)
		require.NoError(t, err, "actor=%s must be visible from another node as soon as SpawnOn returns", name)
		require.NotNil(t, remotePID)
		require.True(t, remotePID.IsRemote())

		// a message sent right away must reach the actor
		reply, err := Ask(ctx, remotePID, new(testpb.TestReply), time.Second)
		require.NoError(t, err, "actor=%s must be reachable from another node as soon as SpawnOn returns", name)
		require.NotNil(t, reply)
	}
}

// TestConcurrentSpawnSameNameCreatesSingleActor verifies that many goroutines
// racing to Spawn the same name converge on a single live actor: only one
// instance starts, every caller gets the same PID, and the tree holds exactly
// one node for that name.
func TestConcurrentSpawnSameNameCreatesSingleActor(t *testing.T) {
	ctx := context.Background()
	sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, sys.Start(ctx))
	t.Cleanup(func() { _ = sys.Stop(ctx) })

	starts := &atomic.Int64{}
	pids, errs := spawnConcurrently(t, 64, func() (*PID, error) {
		return sys.Spawn(ctx, "concurrent", &MockInstanceCountingActor{starts: starts})
	})

	requireSamePID(t, pids, errs)
	require.EqualValues(t, 1, starts.Load(), "more than one actor instance was created")

	node, ok := sys.tree().nodeByName("concurrent")
	require.True(t, ok)
	require.Equal(t, pids[0], node.value())
	require.EqualValues(t, 1, sys.NumActors())
}

// TestConcurrentSpawnNamedFromFuncSingleActor exercises the same race on the
// function-based spawn path.
func TestConcurrentSpawnNamedFromFuncSingleActor(t *testing.T) {
	ctx := context.Background()
	sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, sys.Start(ctx))
	t.Cleanup(func() { _ = sys.Stop(ctx) })

	receiveFn := func(context.Context, any) error { return nil }
	pids, errs := spawnConcurrently(t, 64, func() (*PID, error) {
		return sys.SpawnNamedFromFunc(ctx, "func-actor", receiveFn)
	})

	requireSamePID(t, pids, errs)
	node, ok := sys.tree().nodeByName("func-actor")
	require.True(t, ok)
	require.Equal(t, pids[0], node.value())
	require.EqualValues(t, 1, sys.NumActors())
}

// TestConcurrentSpawnChildCreatesSingleChild exercises the race on the child
// spawn path (PID.SpawnChild).
func TestConcurrentSpawnChildCreatesSingleChild(t *testing.T) {
	ctx := context.Background()
	sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, sys.Start(ctx))
	t.Cleanup(func() { _ = sys.Stop(ctx) })

	parent, err := sys.Spawn(ctx, "parent", NewMockActor())
	require.NoError(t, err)

	starts := &atomic.Int64{}
	pids, errs := spawnConcurrently(t, 64, func() (*PID, error) {
		return parent.SpawnChild(ctx, "child", &MockInstanceCountingActor{starts: starts})
	})

	requireSamePID(t, pids, errs)
	require.EqualValues(t, 1, starts.Load(), "more than one child instance was created")

	children := parent.Children()
	require.Len(t, children, 1)
	require.Equal(t, pids[0], children[0])
}

// TestCompleteSpawnDuplicateReturnsCanonical exercises the completeSpawn safety
// net directly (bypassing the singleflight serialization): completing the spawn
// of a second, distinct PID instance for an already-registered identity must
// return the canonical instance, leave the canonical tree node intact and
// running, and must not inflate the actors counter.
func TestCompleteSpawnDuplicateReturnsCanonical(t *testing.T) {
	ctx := context.Background()
	sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, sys.Start(ctx))
	t.Cleanup(func() { _ = sys.Stop(ctx) })

	actorSys := sys.(*actorSystem)
	canonical, err := sys.Spawn(ctx, "dup", NewMockActor())
	require.NoError(t, err)
	before := sys.NumActors()

	// A distinct instance sharing the same identity (name/address).
	duplicate, err := actorSys.configPID(ctx, "dup", NewMockActor())
	require.NoError(t, err)
	require.NotSame(t, canonical, duplicate)

	got, err := actorSys.completeSpawn(ctx, actorSys.getUserGuardian(), duplicate)
	require.NoError(t, err)
	require.Same(t, canonical, got, "completeSpawn must return the canonical instance")
	require.Equal(t, before, sys.NumActors(), "duplicate handling must undo the counter bump")

	// The canonical node survives duplicate handling: still in the tree, still
	// the same instance, still running.
	node, ok := actorSys.tree().nodeByName("dup")
	require.True(t, ok)
	require.Same(t, canonical, node.value())
	require.True(t, canonical.IsRunning())

	// NOTE: the duplicate is intentionally not shut down here (and completeSpawn
	// intentionally does not stop it): its shutdown would resolve tree state by
	// the shared pid.ID() and detach the canonical node.
}

// TestTreeAddNodeDuplicateReturnsSentinel asserts the tree reports a duplicate
// insertion with the typed sentinel completeSpawn relies on.
func TestTreeAddNodeDuplicateReturnsSentinel(t *testing.T) {
	ctx := context.Background()
	sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, sys.Start(ctx))
	t.Cleanup(func() { _ = sys.Stop(ctx) })

	actorSys := sys.(*actorSystem)
	pid, err := sys.Spawn(ctx, "sentinel", NewMockActor())
	require.NoError(t, err)

	err = actorSys.tree().addNode(actorSys.getUserGuardian(), pid)
	require.ErrorIs(t, err, errNodeAlreadyExists)
}

// TestRunSpawnActivationHonorsCallerContext verifies the wait on an in-flight
// spawn is context-aware: a waiter whose context is canceled stops waiting with
// ctx.Err() instead of blocking until the winner finishes, an already-done
// context is rejected without starting or joining a flight, and in both cases
// the caller's own spawn function never runs.
func TestRunSpawnActivationHonorsCallerContext(t *testing.T) {
	x := new(actorSystem)

	started := make(chan struct{})
	release := make(chan struct{})
	winnerDone := make(chan struct{})
	go func() {
		defer close(winnerDone)
		_, _ = x.runSpawnActivation(context.Background(), "key", func() (*PID, error) {
			close(started)
			<-release
			return nil, nil
		})
	}()
	<-started

	// a waiter abandons the in-flight spawn when its own context is canceled
	ctx, cancel := context.WithCancel(context.Background())
	ran := atomic.NewBool(false)
	waiterErr := make(chan error, 1)
	go func() {
		_, err := x.runSpawnActivation(ctx, "key", func() (*PID, error) {
			ran.Store(true)
			return nil, nil
		})
		waiterErr <- err
	}()
	pause.For(50 * time.Millisecond) // let the waiter join the flight
	cancel()
	require.ErrorIs(t, <-waiterErr, context.Canceled)
	require.False(t, ran.Load(), "the abandoned caller's spawn function must not run")

	// an already-done context is rejected upfront, while the flight is still in progress
	_, err := x.runSpawnActivation(ctx, "key", func() (*PID, error) {
		ran.Store(true)
		return nil, nil
	})
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, ran.Load(), "the rejected caller's spawn function must not run")

	close(release)
	<-winnerDone
}

// TestRunSpawnActivationRefusedDuringShutdown verifies that no local spawn runs
// once the system is shutting down, whether or not it is coordinated by a key.
func TestRunSpawnActivationRefusedDuringShutdown(t *testing.T) {
	for _, key := range []string{"", "key"} {
		t.Run(fmt.Sprintf("With key %q", key), func(t *testing.T) {
			x := new(actorSystem)
			want := new(PID)
			runs := 0
			spawn := func() (*PID, error) {
				runs++
				return want, nil
			}

			pid, err := x.runSpawnActivation(context.Background(), key, spawn)
			require.NoError(t, err)
			require.Same(t, want, pid)

			x.shuttingDown.Store(true)

			pid, err = x.runSpawnActivation(context.Background(), key, spawn)
			require.ErrorIs(t, err, gerrors.ErrActorSystemNotStarted)
			require.Nil(t, pid)
			require.Equal(t, 1, runs, "the refused spawn must not run")
		})
	}
}

// TestSpawnRefusedDuringShutdown verifies that an actor cannot be spawned while
// Stop runs, even under a parent that is still running: an actor that keeps
// spawning children would otherwise add them as fast as Stop removes them, and
// Stop would not return.
func TestSpawnRefusedDuringShutdown(t *testing.T) {
	ctx := context.Background()
	hook := new(MockSpawningShutdownHook)

	system, err := NewActorSystem("test", WithLogger(log.DiscardLogger), WithCoordinatedShutdown(hook))
	require.NoError(t, err)
	require.NoError(t, system.Start(ctx))

	hook.parent, err = system.Spawn(ctx, "parent", NewMockActor())
	require.NoError(t, err)
	_, err = hook.parent.SpawnChild(ctx, "child", NewMockActor())
	require.NoError(t, err)

	require.NoError(t, system.Stop(ctx))

	require.Len(t, hook.spawnErrs, 3)

	for api, spawnErr := range hook.spawnErrs {
		assert.ErrorIs(t, spawnErr, gerrors.ErrActorSystemNotStarted, api)
	}
}

// TestRunSpawnActivationRetriesInheritedCancellation verifies a waiter does not
// fail with a cancellation that was never its own: when the winning caller's
// context aborts the shared spawn, a waiter whose context is still live re-runs
// the spawn once instead of surfacing the winner's context error.
func TestRunSpawnActivationRetriesInheritedCancellation(t *testing.T) {
	x := new(actorSystem)

	winnerCtx, winnerCancel := context.WithCancel(context.Background())
	entered := make(chan struct{})
	winnerDone := make(chan error, 1)
	go func() {
		_, err := x.runSpawnActivation(winnerCtx, "key", func() (*PID, error) {
			close(entered)
			// the winner's spawn is aborted by its own context
			<-winnerCtx.Done()
			return nil, winnerCtx.Err()
		})
		winnerDone <- err
	}()
	<-entered

	// join the in-flight spawn as a waiter with a healthy context
	reran := atomic.NewBool(false)
	waiterDone := make(chan error, 1)
	go func() {
		_, err := x.runSpawnActivation(context.Background(), "key", func() (*PID, error) {
			reran.Store(true)
			return nil, nil
		})
		waiterDone <- err
	}()

	// let the waiter coalesce onto the winner's flight, then abort the winner.
	// If the waiter joins late it simply starts its own flight, which passes too.
	pause.For(50 * time.Millisecond)
	winnerCancel()

	require.ErrorIs(t, <-winnerDone, context.Canceled)
	require.NoError(t, <-waiterDone)
	require.True(t, reran.Load(), "the waiter must re-run the spawn after inheriting the winner's cancellation")
}

func TestWireSpawnOptionsRestoresReliableDelivery(t *testing.T) {
	t.Run("With a producer and its durable queue", func(t *testing.T) {
		clusterMock := mockcluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.registry = types.NewRegistry()
		system.registry.Register(&MockDurableQueue{})
		system.reflection = newReflection(system.registry)

		queue := &MockDurableQueue{}
		dependencies, err := codec.EncodeDependencies(queue)
		require.NoError(t, err)

		wire := producerDeliveryConfig("orders-consumer")
		wire.producer.durableQueueID = queue.ID()

		props := internalpb.Actor_builder{
			Address:          address.New("orders-producer", system.name, "127.0.0.1", 8080).String(),
			Type:             types.Name(new(MockActor)),
			Relocatable:      true,
			Dependencies:     dependencies,
			ReliableDelivery: wire.toProto(),
		}.Build()

		opts, err := system.wireSpawnOptions(props)
		require.NoError(t, err)

		config := newSpawnConfig(opts...)
		require.NotNil(t, config.reliableDelivery)
		assert.Equal(t, "orders-consumer", config.reliableDelivery.producer.consumerName)
		require.NotNil(t, config.durableQueue)
		assert.IsType(t, &MockDurableQueue{}, config.durableQueue)
		require.NoError(t, config.Validate())
	})

	t.Run("With the queue type unregistered", func(t *testing.T) {
		clusterMock := mockcluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.registry = types.NewRegistry()
		system.reflection = newReflection(system.registry)

		queue := &MockDurableQueue{}
		dependencies, err := codec.EncodeDependencies(queue)
		require.NoError(t, err)

		wire := producerDeliveryConfig("orders-consumer")
		wire.producer.durableQueueID = queue.ID()

		props := internalpb.Actor_builder{
			Address:          address.New("orders-producer", system.name, "127.0.0.1", 8080).String(),
			Type:             types.Name(new(MockActor)),
			Relocatable:      true,
			Dependencies:     dependencies,
			ReliableDelivery: wire.toProto(),
		}.Build()

		_, err = system.wireSpawnOptions(props)
		require.Error(t, err)
	})

	t.Run("With the queue dependency missing from the record", func(t *testing.T) {
		clusterMock := mockcluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.registry = types.NewRegistry()
		system.reflection = newReflection(system.registry)

		wire := producerDeliveryConfig("orders-consumer")
		wire.producer.durableQueueID = "orders-queue"

		props := internalpb.Actor_builder{
			Address:          address.New("orders-producer", system.name, "127.0.0.1", 8080).String(),
			Type:             types.Name(new(MockActor)),
			Relocatable:      true,
			ReliableDelivery: wire.toProto(),
		}.Build()

		_, err := system.wireSpawnOptions(props)
		require.ErrorContains(t, err, "missing from the endpoint dependencies")
	})
}

func TestRecreateActorFromWireReliableEndpoint(t *testing.T) {
	// a relocated reliable endpoint record is respawned through the ordinary
	// spawn transaction: the reliable settings and durable queue come back
	// from the wire record, a fresh controller companion is created under the
	// new incarnation, and the departed activation's controller record is
	// withdrawn
	ctx := context.Background()
	sys, err := NewActorSystem("reliable-relocation", WithLogger(log.DiscardLogger))
	require.NoError(t, err)

	actorSystem := sys.(*actorSystem)
	require.NoError(t, actorSystem.Start(ctx))

	pause.For(time.Second)

	require.NoError(t, actorSystem.Register(ctx, &MockReliableProducer{}))
	require.NoError(t, actorSystem.Inject(&MockDurableQueue{}))

	clusterMock := mockcluster.NewCluster(t)

	actorSystem.locker.Lock()
	actorSystem.cluster = clusterMock
	actorSystem.locker.Unlock()
	actorSystem.clusterEnabled.Store(true)

	t.Cleanup(func() {
		actorSystem.clusterEnabled.Store(false)
		actorSystem.locker.Lock()
		actorSystem.cluster = nil
		actorSystem.locker.Unlock()
		assert.NoError(t, actorSystem.Stop(ctx))
	})

	departedNode := "127.0.0.1:7777"
	oldIncarnation := uuid.NewString()
	oldCompanion := reliableCompanionName(ReliableControllerRoleProducer, oldIncarnation)

	queue := &MockDurableQueue{}
	dependencies, err := codec.EncodeDependencies(queue)
	require.NoError(t, err)

	wire := producerDeliveryConfig("orders-consumer")
	wire.producer.durableQueueID = queue.ID()

	record := internalpb.Actor_builder{
		Address:          address.New("orders-producer", actorSystem.name, "127.0.0.1", 7777).String(),
		Type:             types.Name(&MockReliableProducer{}),
		Relocatable:      true,
		IncarnationId:    oldIncarnation,
		Dependencies:     dependencies,
		ReliableDelivery: wire.toProto(),
	}.Build()

	companionRecord := internalpb.Actor_builder{
		Address:       address.New(oldCompanion, actorSystem.name, "127.0.0.1", 7777).String(),
		IncarnationId: uuid.NewString(),
	}.Build()

	// the endpoint and departed companion records are released before the
	// respawn, each removal fenced by the incarnation its record carried
	clusterMock.EXPECT().GetActor(mock.Anything, "orders-producer").Return(record, nil).Once()
	clusterMock.EXPECT().RemoveActor(mock.Anything, "orders-producer", oldIncarnation).Return(nil, nil).Once()
	clusterMock.EXPECT().GetActor(mock.Anything, oldCompanion).Return(companionRecord, nil).Once()
	clusterMock.EXPECT().RemoveActor(mock.Anything, oldCompanion, companionRecord.GetIncarnationId()).Return(nil, nil).Once()
	// the respawn publishes the endpoint and its fresh companion, each write
	// claiming its own name
	clusterMock.EXPECT().ActorExists(mock.Anything, "orders-producer").Return(false, nil).Once()
	clusterMock.EXPECT().PutActor(mock.Anything, mock.Anything).Return(nil).Twice()

	require.NoError(t, actorSystem.recreateActorFromWire(ctx, record, departedNode))

	node, ok := actorSystem.actors.nodeByName("orders-producer")
	require.True(t, ok)

	endpoint := node.value()
	require.NotNil(t, endpoint.reliableDelivery())
	assert.Equal(t, "orders-consumer", endpoint.reliableDelivery().producer.consumerName)
	require.NotNil(t, endpoint.durableQueue())
	assert.NotEqual(t, oldIncarnation, endpoint.incarnationID())

	companion, err := actorSystem.resolveReliableCompanion(ctx, "orders-producer", ReliableControllerRoleProducer, nil)
	require.NoError(t, err)
	assert.Equal(t, reliableCompanionName(ReliableControllerRoleProducer, endpoint.incarnationID()), companion.Name())

	clusterMock.AssertExpectations(t)
}

func TestRecreateActorFromWireNonRelocatableReliableEndpoint(t *testing.T) {
	// a non-relocatable reliable endpoint is lost with its node by design, but
	// its records are withdrawn instead of leaking: the endpoint publishes
	// with if-absent semantics, so a leaked record would block the name
	// cluster-wide
	clusterMock := mockcluster.NewCluster(t)
	system := newReplicationSystem(clusterMock)

	departedNode := "127.0.0.1:7777"
	incarnation := uuid.NewString()
	companionName := reliableCompanionName(ReliableControllerRoleConsumer, incarnation)

	record := internalpb.Actor_builder{
		Address:          address.New("orders-consumer", system.name, "127.0.0.1", 7777).String(),
		Type:             types.Name(new(MockActor)),
		Relocatable:      false,
		IncarnationId:    incarnation,
		ReliableDelivery: consumerDeliveryConfig("orders-producer").toProto(),
	}.Build()

	companionRecord := internalpb.Actor_builder{
		Address: address.New(companionName, system.name, "127.0.0.1", 7777).String(),
	}.Build()

	clusterMock.EXPECT().GetActor(mock.Anything, "orders-consumer").Return(record, nil).Once()
	clusterMock.EXPECT().RemoveActor(mock.Anything, "orders-consumer", mock.Anything).Return(nil, nil).Once()
	clusterMock.EXPECT().GetActor(mock.Anything, companionName).Return(companionRecord, nil).Once()
	clusterMock.EXPECT().RemoveActor(mock.Anything, companionName, mock.Anything).Return(nil, nil).Once()

	require.NoError(t, system.recreateActorFromWire(context.Background(), record, departedNode))

	_, ok := system.actors.nodeByName("orders-consumer")
	assert.False(t, ok, "a non-relocatable reliable endpoint must never respawn")

	clusterMock.AssertExpectations(t)
}

func TestRecreateActorFromWireNonRelocatableOrdinaryActorUntouched(t *testing.T) {
	// ordinary non-relocatable actors keep their historical semantics: no
	// registry mutation at all
	clusterMock := mockcluster.NewCluster(t)
	system := newReplicationSystem(clusterMock)

	record := internalpb.Actor_builder{
		Address:     address.New("worker", system.name, "127.0.0.1", 7777).String(),
		Type:        types.Name(new(MockActor)),
		Relocatable: false,
	}.Build()

	require.NoError(t, system.recreateActorFromWire(context.Background(), record, "127.0.0.1:7777"))
	clusterMock.AssertExpectations(t)
}

func TestSpawnSingletonRetryClassification(t *testing.T) {
	clusterMock := mockcluster.NewCluster(t)
	system := newReplicationSystem(clusterMock)

	// terminal classifications are asserted through the preserved message
	t.Run("With a legacy singleton-exists error terminal", func(t *testing.T) {
		var confirmed string
		err := system.spawnSingletonRetryError(context.Background(), gerrors.ErrSingletonAlreadyExists, "kind", "", "name", &confirmed) //nolint:staticcheck // the deprecated sentinel is exactly what old-version hosts emit
		require.ErrorContains(t, err, "singleton already exists")
	})

	t.Run("With a name conflict and a blank actor name terminal", func(t *testing.T) {
		var confirmed string
		err := system.handleSingletonNameConflict(context.Background(), gerrors.NewErrActorAlreadyExists("name"), "kind", "", "  ", &confirmed)
		require.ErrorContains(t, err, "already exists")
	})

	t.Run("With a name conflict under a done context terminal", func(t *testing.T) {
		done, cancel := context.WithCancel(context.Background())
		cancel()

		var confirmed string
		err := system.handleSingletonNameConflict(done, gerrors.NewErrActorAlreadyExists("name"), "kind", "", "name", &confirmed)
		require.ErrorContains(t, err, "context canceled")
	})

	t.Run("With a network timeout retryable", func(t *testing.T) {
		assert.True(t, shouldRetrySpawnSingleton(&net.DNSError{IsTimeout: true}))
	})

	t.Run("With an invalid confirmed singleton address", func(t *testing.T) {
		pid, err := system.resolveExistingSingleton(context.Background(), "missing-singleton", "not-an-address")
		require.Error(t, err)
		assert.Nil(t, pid)
	})

	t.Run("With a fallback singleton lookup failure surfaced", func(t *testing.T) {
		clusterMock.EXPECT().GetActor(mock.Anything, "flaky-singleton").Return(nil, errors.New("registry down")).Once()

		pid, err := system.resolveExistingSingleton(context.Background(), "flaky-singleton", "")
		require.Error(t, err)
		assert.Nil(t, pid)
		assert.NotErrorIs(t, err, gerrors.ErrActorNotFound)
	})

	t.Run("With no coalescing key the activation runs directly", func(t *testing.T) {
		want := &PID{}
		pid, err := system.runSpawnActivation(context.Background(), "", func() (*PID, error) { return want, nil })
		require.NoError(t, err)
		assert.Same(t, want, pid)
	})
}

func TestSpawnOnReliableRejections(t *testing.T) {
	clusterMock := mockcluster.NewCluster(t)
	system := newReplicationSystem(clusterMock)

	t.Run("With a data center placement", func(t *testing.T) {
		target := &datacenter.DataCenter{Name: "dc-west", Region: "r", Zone: "z"}
		_, err := system.SpawnOn(context.Background(), "dc-endpoint", NewMockActor(), AsReliableProducer("consumer"), WithDataCenter(target))
		require.ErrorContains(t, err, "cannot be placed on another data center")
	})

	t.Run("With an explicit peer address in cluster mode", func(t *testing.T) {
		clusterMock.EXPECT().ActorExists(mock.Anything, "peer-endpoint").Return(false, nil).Once()

		_, err := system.SpawnOn(context.Background(), "peer-endpoint", NewMockActor(), AsReliableProducer("consumer", WithReliableRemoteConsumer("127.0.0.1", 9000)))
		require.ErrorIs(t, err, gerrors.ErrReliablePeerClusterConflict)
	})
}

func TestRecreateActorFromWireEarlyBranches(t *testing.T) {
	t.Run("With an invalid record address", func(t *testing.T) {
		clusterMock := mockcluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)

		err := system.recreateActorFromWire(context.Background(), internalpb.Actor_builder{Address: "not-an-address"}.Build(), "10.0.0.2:9000")
		require.Error(t, err)
	})

	t.Run("With a system actor skipped", func(t *testing.T) {
		clusterMock := mockcluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)

		record := internalpb.Actor_builder{Address: "goakt://test-replication@10.0.0.2:9000/GoAktSystemHelper"}.Build()
		require.NoError(t, system.recreateActorFromWire(context.Background(), record, "10.0.0.2:9000"))
	})

	t.Run("With a singleton skipped", func(t *testing.T) {
		clusterMock := mockcluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)

		record := internalpb.Actor_builder{Address: "goakt://test-replication@10.0.0.2:9000/lonely", Singleton: &internalpb.SingletonSpec{}}.Build()
		require.NoError(t, system.recreateActorFromWire(context.Background(), record, "10.0.0.2:9000"))
	})

	t.Run("With a non-relocatable reliable endpoint withdrawing records", func(t *testing.T) {
		clusterMock := mockcluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)

		record := internalpb.Actor_builder{
			Address:          "goakt://test-replication@10.0.0.2:9000/orders",
			IncarnationId:    uuid.NewString(),
			Relocatable:      false,
			ReliableDelivery: producerDeliveryConfig("consumer").toProto(),
		}.Build()

		// the endpoint release fails and is logged; the companion release still
		// runs and the relocation returns cleanly because the endpoint is lost
		// with its node by design
		clusterMock.EXPECT().GetActor(mock.Anything, "orders").Return(nil, errors.New("registry down")).Once()
		clusterMock.EXPECT().GetActor(mock.Anything, mock.MatchedBy(func(name string) bool {
			return strings.HasPrefix(name, reliableProducerControllerNamePrefix)
		})).Return(nil, cluster.ErrActorNotFound).Once()

		require.NoError(t, system.recreateActorFromWire(context.Background(), record, "10.0.0.2:9000"))
	})
}

func TestReleaseDepartedEntryBranches(t *testing.T) {
	t.Run("With the record owned by another node", func(t *testing.T) {
		clusterMock := mockcluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		clusterMock.EXPECT().GetActor(mock.Anything, "keeper").Return(internalpb.Actor_builder{Address: "goakt://test-replication@10.0.0.9:9000/keeper"}.Build(), nil).Once()

		proceed, err := system.releaseDepartedEntry(context.Background(), "keeper", "10.0.0.2:9000")
		require.NoError(t, err)
		assert.False(t, proceed)
	})

	t.Run("With a remove failure", func(t *testing.T) {
		clusterMock := mockcluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		record := internalpb.Actor_builder{Address: "goakt://test-replication@10.0.0.2:9000/goner", IncarnationId: uuid.NewString()}.Build()
		clusterMock.EXPECT().GetActor(mock.Anything, "goner").Return(record, nil).Once()
		clusterMock.EXPECT().RemoveActor(mock.Anything, "goner", record.GetIncarnationId()).Return(nil, errors.New("registry down")).Once()

		proceed, err := system.releaseDepartedEntry(context.Background(), "goner", "10.0.0.2:9000")
		require.Error(t, err)
		assert.False(t, proceed)
	})

	t.Run("With the record claimed by another incarnation since the read", func(t *testing.T) {
		clusterMock := mockcluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		record := internalpb.Actor_builder{Address: "goakt://test-replication@10.0.0.2:9000/taken", IncarnationId: uuid.NewString()}.Build()
		reowned := internalpb.Actor_builder{Address: "goakt://test-replication@10.0.0.9:9000/taken", IncarnationId: uuid.NewString()}.Build()
		clusterMock.EXPECT().GetActor(mock.Anything, "taken").Return(record, nil).Once()
		clusterMock.EXPECT().RemoveActor(mock.Anything, "taken", record.GetIncarnationId()).Return(reowned, nil).Once()

		// the actor lives under its new owner: no respawn, no error
		proceed, err := system.releaseDepartedEntry(context.Background(), "taken", "10.0.0.2:9000")
		require.NoError(t, err)
		assert.False(t, proceed)
	})
}

func TestRestoreDepartedEntry(t *testing.T) {
	record := internalpb.Actor_builder{Address: "goakt://test-replication@10.0.0.2:9000/restored", IncarnationId: uuid.NewString()}.Build()

	t.Run("With the name owned by another incarnation", func(t *testing.T) {
		clusterMock := mockcluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		buf := &safeBuffer{}
		logger := log.NewSlog(log.DebugLevel, buf)
		system.logger = logger
		clusterMock.EXPECT().PutActor(mock.Anything, record).Return(cluster.ErrActorAlreadyExists).Once()

		// the live activation keeps the name: the restore is skipped and not
		// reported as a failure
		system.restoreDepartedEntry(context.Background(), record)
		_ = logger.Flush()
		require.Contains(t, buf.String(), "skipping restore of registry record")
		require.NotContains(t, buf.String(), "failed to restore registry record")
	})

	t.Run("With a restore failure", func(t *testing.T) {
		clusterMock := mockcluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		buf := &safeBuffer{}
		logger := log.NewSlog(log.DebugLevel, buf)
		system.logger = logger
		clusterMock.EXPECT().PutActor(mock.Anything, record).Return(assert.AnError).Once()

		system.restoreDepartedEntry(context.Background(), record)
		_ = logger.Flush()
		require.Contains(t, buf.String(), "failed to restore registry record")
	})
}

func TestSpawnRemotePlacementAddressHandling(t *testing.T) {
	t.Run("With a malformed confirmation from a host-and-port spawn", func(t *testing.T) {
		clusterMock := mockcluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		remotingMock := mocksremote.NewClient(t)
		system.remoting = remotingMock
		system.remotingEnabled.Store(true)

		malformed := "not-an-address"
		remotingMock.EXPECT().RemoteSpawn(mock.Anything, "10.0.0.7", 9000, mock.Anything).Return(&malformed, nil).Once()

		_, err := system.Spawn(context.Background(), "afar", NewMockActor(), WithHostAndPort("10.0.0.7", 9000))
		require.ErrorContains(t, err, "failed to parse address")
	})

	t.Run("With a remote placement failure on SpawnOn", func(t *testing.T) {
		clusterMock := mockcluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		remotingMock := mocksremote.NewClient(t)
		system.remoting = remotingMock

		clusterMock.EXPECT().ActorExists(mock.Anything, "placed").Return(false, nil).Once()
		clusterMock.EXPECT().Members(mock.Anything).Return([]*cluster.Peer{{Host: "10.0.0.7", RemotingPort: 9000}}, nil).Once()
		remotingMock.EXPECT().RemoteSpawn(mock.Anything, "10.0.0.7", 9000, mock.Anything).Return(nil, errors.New("remote node down")).Once()

		_, err := system.SpawnOn(context.Background(), "placed", NewMockActor(), WithPlacement(Random))
		require.ErrorContains(t, err, "remote node down")
	})

	t.Run("With a malformed confirmation on SpawnOn", func(t *testing.T) {
		clusterMock := mockcluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		remotingMock := mocksremote.NewClient(t)
		system.remoting = remotingMock

		malformed := "not-an-address"
		clusterMock.EXPECT().ActorExists(mock.Anything, "placed-bad").Return(false, nil).Once()
		clusterMock.EXPECT().Members(mock.Anything).Return([]*cluster.Peer{{Host: "10.0.0.7", RemotingPort: 9000}}, nil).Once()
		remotingMock.EXPECT().RemoteSpawn(mock.Anything, "10.0.0.7", 9000, mock.Anything).Return(&malformed, nil).Once()

		_, err := system.SpawnOn(context.Background(), "placed-bad", NewMockActor(), WithPlacement(Random))
		require.ErrorContains(t, err, "failed to parse address")
	})
}

func TestSpawnOnHashBased(t *testing.T) {
	self := &cluster.Peer{Host: "127.0.0.1", PeersPort: 9000, RemotingPort: 8080, Roles: []string{"payments"}}
	owner := &cluster.Peer{Host: "10.0.0.7", PeersPort: 9500, RemotingPort: 9000}

	t.Run("With the partition owner on another node", func(t *testing.T) {
		clusterMock := mockcluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		remotingMock := mocksremote.NewClient(t)
		system.remoting = remotingMock

		confirmed := address.New("placed", system.Name(), owner.Host, owner.RemotingPort).String()
		clusterMock.EXPECT().ActorExists(mock.Anything, "placed").Return(false, nil).Once()
		clusterMock.EXPECT().Members(mock.Anything).Return([]*cluster.Peer{self, owner}, nil).Once()
		clusterMock.EXPECT().PartitionOwner(mock.Anything, "placed").Return(owner, nil).Once()
		remotingMock.EXPECT().RemoteSpawn(mock.Anything, owner.Host, owner.RemotingPort, mock.Anything).Return(&confirmed, nil).Once()

		pid, err := system.SpawnOn(context.Background(), "placed", NewMockActor(), WithPlacement(HashBased))
		require.NoError(t, err)
		require.Equal(t, owner.Host, pid.Path().Host())
		require.Equal(t, owner.RemotingPort, pid.Path().Port())
	})

	t.Run("With the partition owner on this node", func(t *testing.T) {
		clusterMock := mockcluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		// no remoting expectation: a remote spawn fails the test
		system.remoting = mocksremote.NewClient(t)

		clusterMock.EXPECT().PartitionOwner(mock.Anything, "placed").Return(self, nil).Once()

		peer, err := system.selectPlacementPeer(context.Background(), "placed", []*cluster.Peer{owner, self}, newSpawnConfig(WithPlacement(HashBased)))
		require.NoError(t, err)
		require.Nil(t, peer)
	})

	t.Run("With a partition owner that does not advertise the role", func(t *testing.T) {
		clusterMock := mockcluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.remoting = mocksremote.NewClient(t)

		clusterMock.EXPECT().ActorExists(mock.Anything, "placed").Return(false, nil).Once()
		clusterMock.EXPECT().Members(mock.Anything).Return([]*cluster.Peer{self, owner}, nil).Once()
		clusterMock.EXPECT().PartitionOwner(mock.Anything, "placed").Return(owner, nil).Once()

		pid, err := system.SpawnOn(context.Background(), "placed", NewMockActor(), WithPlacement(HashBased), WithRole("payments"))
		require.ErrorContains(t, err, fmt.Sprintf("partition owner %s of actor placed does not advertise role payments", owner.PeerAddress()))
		require.Nil(t, pid)
	})

	t.Run("With a partition owner that is no longer a member", func(t *testing.T) {
		clusterMock := mockcluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		// no remoting expectation: a remote spawn to the departed owner fails the test
		system.remoting = mocksremote.NewClient(t)

		departed := &cluster.Peer{Host: "10.0.0.9", PeersPort: 9500, RemotingPort: 9000}
		clusterMock.EXPECT().ActorExists(mock.Anything, "placed").Return(false, nil).Once()
		clusterMock.EXPECT().Members(mock.Anything).Return([]*cluster.Peer{self, owner}, nil).Once()
		clusterMock.EXPECT().PartitionOwner(mock.Anything, "placed").Return(departed, nil).Once()

		pid, err := system.SpawnOn(context.Background(), "placed", NewMockActor(), WithPlacement(HashBased))
		require.ErrorContains(t, err, fmt.Sprintf("partition owner %s of actor placed is no longer a cluster member", departed.PeerAddress()))
		require.Nil(t, pid)
	})

	t.Run("With a partition owner lookup failure", func(t *testing.T) {
		clusterMock := mockcluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.remoting = mocksremote.NewClient(t)

		clusterMock.EXPECT().ActorExists(mock.Anything, "placed").Return(false, nil).Once()
		clusterMock.EXPECT().Members(mock.Anything).Return([]*cluster.Peer{self, owner}, nil).Once()
		clusterMock.EXPECT().PartitionOwner(mock.Anything, "placed").Return(nil, assert.AnError).Once()

		pid, err := system.SpawnOn(context.Background(), "placed", NewMockActor(), WithPlacement(HashBased))
		require.ErrorIs(t, err, assert.AnError)
		require.Nil(t, pid)
	})

	t.Run("In non-cluster mode the actor is spawned locally", func(t *testing.T) {
		ctx := context.TODO()
		system, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, system.Start(ctx))

		pid, err := system.SpawnOn(ctx, "placed", NewMockActor(), WithPlacement(HashBased))
		require.NoError(t, err)
		require.True(t, pid.IsLocal())

		local, ok := system.(*actorSystem).localActor("placed")
		require.True(t, ok)
		require.Equal(t, pid.ID(), local.ID())

		require.NoError(t, system.Stop(ctx))
	})

	t.Run("With a three-node cluster every actor runs on its partition owner", func(t *testing.T) {
		ctx := context.TODO()
		srv := startNatsServer(t)
		systems, providers := startNATsSystems(t, srv.Addr().String(), 3)

		nodes := make(map[string]ActorSystem, len(systems))
		for _, system := range systems {
			nodes[system.PeersAddress()] = system
		}

		names := make([]string, 30)
		for i := range names {
			names[i] = fmt.Sprintf("hashed-%d", i)
		}

		owners := awaitPartitionOwners(t, systems, names)

		// the callers rotate, so every caller places names it owns and names
		// other nodes own, and the actor always lands on the owner
		covered := make(map[string]types.Unit, len(systems))
		for index, name := range names {
			caller := systems[index%len(systems)]
			_, err := caller.SpawnOn(ctx, name, NewMockActor(), WithPlacement(HashBased))
			require.NoError(t, err)

			ownerNode, ok := nodes[owners[name]]
			require.Truef(t, ok, "actor %s: owner %s is not a cluster node", name, owners[name])
			covered[owners[name]] = types.Unit{}

			pid, ok := ownerNode.(*actorSystem).localActor(name)
			require.Truef(t, ok, "actor %s is not on its partition owner %s", name, owners[name])
			require.True(t, pid.IsRunning())
		}

		// thirty names spread over every node
		require.Len(t, covered, len(systems))

		for index, system := range systems {
			require.NoError(t, system.Stop(ctx))
			require.NoError(t, providers[index].Close())
		}

		srv.Shutdown()
	})

	t.Run("With concurrent spawns of one name exactly one actor runs, on the owner", func(t *testing.T) {
		ctx := context.TODO()
		srv := startNatsServer(t)
		systems, providers := startNATsSystems(t, srv.Addr().String(), 3)

		const name = "contended"
		owners := awaitPartitionOwners(t, systems, []string{name})

		// every node spawns the name several times at once, and every call
		// targets the owner: the owner's own concurrent spawns coalesce onto one
		// activation and share its PID (see runSpawnActivation), the others are
		// refused because the name is taken
		type outcome struct {
			pid *PID
			err error
		}

		const spawnsPerNode = 4
		start := make(chan types.Unit)
		outcomes := make(chan outcome, spawnsPerNode*len(systems))

		var wg sync.WaitGroup
		for _, system := range systems {
			for range spawnsPerNode {
				wg.Go(func() {
					<-start
					pid, err := system.SpawnOn(ctx, name, NewMockActor(), WithPlacement(HashBased))
					outcomes <- outcome{pid: pid, err: err}
				})
			}
		}

		close(start)
		wg.Wait()
		close(outcomes)

		var ownerNode ActorSystem
		for _, system := range systems {
			if system.PeersAddress() == owners[name] {
				ownerNode = system
			}
		}

		require.NotNil(t, ownerNode)
		actors := make(map[string]types.Unit)
		for result := range outcomes {
			if result.err != nil {
				require.ErrorIs(t, result.err, gerrors.ErrActorAlreadyExists)
				continue
			}

			require.Equal(t, ownerNode.Port(), result.pid.Path().Port())
			actors[result.pid.ID()] = types.Unit{}
		}

		require.Len(t, actors, 1)

		for _, system := range systems {
			pid, ok := system.(*actorSystem).localActor(name)
			if system.PeersAddress() == owners[name] {
				require.True(t, ok)
				require.True(t, pid.IsRunning())
				continue
			}

			require.False(t, ok)
		}

		for index, system := range systems {
			require.NoError(t, system.Stop(ctx))
			require.NoError(t, providers[index].Close())
		}

		srv.Shutdown()
	})
}

func TestSpawnSingletonWithRoleOnRemoteLeader(t *testing.T) {
	leader := &cluster.Peer{Host: "10.0.0.7", PeersPort: 9500, RemotingPort: 9000, Roles: []string{"billing"}, CreatedAt: 1}

	t.Run("With a remote spawn failure", func(t *testing.T) {
		clusterMock := mockcluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		remotingMock := mocksremote.NewClient(t)
		system.remoting = remotingMock

		clusterMock.EXPECT().Members(mock.Anything).Return([]*cluster.Peer{leader}, nil).Once()
		remotingMock.EXPECT().RemoteSpawn(mock.Anything, "10.0.0.7", 9000, mock.Anything).Return(nil, errors.New("leader unreachable")).Once()

		_, err := system.spawnSingletonWithRole(context.Background(), clusterMock, "lonely", NewMockActor(), "billing", time.Second, 100*time.Millisecond, 3, nil)
		require.ErrorContains(t, err, "leader unreachable")
	})

	t.Run("With a malformed confirmation", func(t *testing.T) {
		clusterMock := mockcluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		remotingMock := mocksremote.NewClient(t)
		system.remoting = remotingMock

		malformed := "not-an-address"
		clusterMock.EXPECT().Members(mock.Anything).Return([]*cluster.Peer{leader}, nil).Once()
		remotingMock.EXPECT().RemoteSpawn(mock.Anything, "10.0.0.7", 9000, mock.Anything).Return(&malformed, nil).Once()

		_, err := system.spawnSingletonWithRole(context.Background(), clusterMock, "lonely", NewMockActor(), "billing", time.Second, 100*time.Millisecond, 3, nil)
		require.ErrorContains(t, err, "failed to parse address")
	})

	t.Run("With a confirmed remote singleton", func(t *testing.T) {
		clusterMock := mockcluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		remotingMock := mocksremote.NewClient(t)
		system.remoting = remotingMock

		confirmed := "goakt://test-replication@10.0.0.7:9000/lonely"
		clusterMock.EXPECT().Members(mock.Anything).Return([]*cluster.Peer{leader}, nil).Once()
		remotingMock.EXPECT().RemoteSpawn(mock.Anything, "10.0.0.7", 9000, mock.Anything).Return(&confirmed, nil).Once()

		pid, err := system.spawnSingletonWithRole(context.Background(), clusterMock, "lonely", NewMockActor(), "billing", time.Second, 100*time.Millisecond, 3, nil)
		require.NoError(t, err)
		require.NotNil(t, pid)
		assert.True(t, pid.IsRemote())
		assert.Equal(t, "lonely", pid.Name())
	})
}
