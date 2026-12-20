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
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/signal"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	noopmetric "go.opentelemetry.io/otel/metric/noop"
	"go.uber.org/atomic"
	"google.golang.org/protobuf/proto"

	gerrors "github.com/tochemey/goakt/v4/errors"
	"github.com/tochemey/goakt/v4/eventstream"
	"github.com/tochemey/goakt/v4/extension"
	"github.com/tochemey/goakt/v4/hash"
	"github.com/tochemey/goakt/v4/internal/address"
	"github.com/tochemey/goakt/v4/internal/cluster"
	"github.com/tochemey/goakt/v4/internal/internalpb"
	"github.com/tochemey/goakt/v4/internal/metric"
	dynaport "github.com/tochemey/goakt/v4/internal/net"
	"github.com/tochemey/goakt/v4/internal/pause"
	"github.com/tochemey/goakt/v4/internal/remoteclient"
	"github.com/tochemey/goakt/v4/internal/tlstest"
	"github.com/tochemey/goakt/v4/internal/types"
	"github.com/tochemey/goakt/v4/internal/xsync"
	"github.com/tochemey/goakt/v4/log"
	mockscluster "github.com/tochemey/goakt/v4/mocks/cluster"
	mocksdiscovery "github.com/tochemey/goakt/v4/mocks/discovery"
	mocksextension "github.com/tochemey/goakt/v4/mocks/extension"
	mocksremote "github.com/tochemey/goakt/v4/mocks/remoteclient"
	"github.com/tochemey/goakt/v4/passivation"
	"github.com/tochemey/goakt/v4/remote"
	"github.com/tochemey/goakt/v4/supervisor"
	"github.com/tochemey/goakt/v4/test/data/testpb"
	gtls "github.com/tochemey/goakt/v4/tls"
)

// nolint
func TestActorSystem(t *testing.T) {
	t.Run("New instance with Defaults", func(t *testing.T) {
		actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NotNil(t, actorSystem)
		var iface any = actorSystem
		_, ok := iface.(ActorSystem)
		assert.True(t, ok)
		assert.Equal(t, "testSys", actorSystem.Name())
		pids, err := actorSystem.Actors(context.Background(), time.Second)
		require.NoError(t, err)
		assert.Empty(t, pids)
		assert.NotNil(t, actorSystem.Logger())
	})
	t.Run("New instance with Defaults and TLS", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// load the TLS test fixtures
		info, err := tlstest.Load("../test/data/certs")
		require.NoError(t, err)

		serverConfig := info.ServerConfig
		clientConfig := info.ClientConfig
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "127.0.0.1"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort, remote.WithTLS(&gtls.Info{
				ClientConfig: clientConfig,
				ServerConfig: serverConfig,
			}))),
		)
		// assert there are no error
		require.NoError(t, err)
		require.NotNil(t, sys)
		require.NoError(t, sys.Start(ctx))
		pause.For(time.Second)
		require.NoError(t, sys.Stop(ctx))
	})
	t.Run("When already started", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "127.0.0.1"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		// assert there are no error
		require.NoError(t, err)
		require.NotNil(t, sys)
		require.NoError(t, sys.Start(ctx))

		err = sys.Start(ctx)
		require.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrActorSystemAlreadyStarted)

		pause.For(500 * time.Millisecond)
		require.NoError(t, sys.Stop(ctx))
	})
	t.Run("When started again after Stop", func(t *testing.T) {
		ctx := context.TODO()
		eviction, err := NewEvictionStrategy(100, LRU, 10)
		require.NoError(t, err)

		sys, err := NewActorSystem(
			"test",
			WithLogger(log.DiscardLogger),
			WithExtensions(NewMockExtension()),
			WithEvictionStrategy(eviction, time.Second),
		)
		require.NoError(t, err)

		require.NoError(t, sys.Start(ctx))
		require.NoError(t, sys.Stop(ctx))

		// the second run processes messages and keeps the configured extension
		require.NoError(t, sys.Start(ctx))
		require.True(t, sys.Running())
		require.NotNil(t, sys.Extension(NewMockExtension().ID()))

		pid, err := sys.Spawn(ctx, "restarted", NewMockActor())
		require.NoError(t, err)

		reply, err := Ask(ctx, pid, new(testpb.TestReply), time.Second)
		require.NoError(t, err)
		require.NotNil(t, reply)

		require.NoError(t, sys.Stop(ctx))
	})
	t.Run("When metrics instruments cannot be created", func(t *testing.T) {
		ctx := context.TODO()
		sys, err := NewActorSystem(
			"testSys",
			WithLogger(log.DiscardLogger),
		)
		require.NoError(t, err)

		t.Cleanup(func() { otel.SetMeterProvider(noopmetric.NewMeterProvider()) })

		errInstrument := assert.AnError
		baseProvider := noopmetric.NewMeterProvider()
		otel.SetMeterProvider(&MockMeterProvider{
			MeterProvider: baseProvider,
			meter: MockInstrumentFailingMeter{
				Meter: baseProvider.Meter("test"),
				failures: map[string]error{
					"actorsystem.deadletters.count": errInstrument,
				},
			},
		})

		sysImpl := sys.(*actorSystem)
		sysImpl.metricProvider = metric.NewProvider()

		err = sys.Start(ctx)
		require.Error(t, err)
		require.ErrorIs(t, err, errInstrument)
	})
	t.Run("When metrics callback registration fails", func(t *testing.T) {
		ctx := context.TODO()
		sys, err := NewActorSystem(
			"testSys",
			WithLogger(log.DiscardLogger),
		)
		require.NoError(t, err)

		t.Cleanup(func() { otel.SetMeterProvider(noopmetric.NewMeterProvider()) })

		errRegister := assert.AnError
		baseProvider := noopmetric.NewMeterProvider()
		otel.SetMeterProvider(&MockMeterProvider{
			MeterProvider: baseProvider,
			meter: MockRegisterCallbackFailingMeter{
				Meter: baseProvider.Meter("test"),
				err:   errRegister,
			},
		})

		sysImpl := sys.(*actorSystem)
		sysImpl.metricProvider = metric.NewProvider()

		err = sys.Start(ctx)
		require.Error(t, err)
		require.False(t, sys.Running())
	})
	t.Run("When metrics callback fails fetching cluster members", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)

		sys, err := NewActorSystem(
			"testSys",
			WithLogger(log.DiscardLogger),
			WithMetrics(),
		)
		require.NoError(t, err)

		sysImpl := sys.(*actorSystem)
		sysImpl.cluster = clusterMock
		sysImpl.clusterEnabled.Store(true)

		immediate := &MockImmediateMeter{
			MockManualMeter: &MockManualMeter{
				Meter: noopmetric.NewMeterProvider().Meter("test"),
			},
			system:  sysImpl,
			cluster: clusterMock,
		}

		otel.SetMeterProvider(&MockManualMeterProvider{
			MeterProvider: noopmetric.NewMeterProvider(),
			meter:         immediate,
		})
		t.Cleanup(func() { otel.SetMeterProvider(noopmetric.NewMeterProvider()) })

		sysImpl.metricProvider = metric.NewProvider()

		clusterMock.EXPECT().Members(mock.Anything).Return(nil, assert.AnError)

		err = sysImpl.registerMetrics()
		require.Error(t, err)
		require.ErrorIs(t, err, assert.AnError)
	})
	t.Run("When metrics enabled without cluster", func(t *testing.T) {
		ctx := context.TODO()

		sys, err := NewActorSystem(
			"testSys",
			WithLogger(log.DiscardLogger),
			WithMetrics(),
		)
		require.NoError(t, err)

		require.NoError(t, sys.Start(ctx))
		require.NoError(t, sys.Stop(ctx))
	})

	t.Run("New instance with Missing Name", func(t *testing.T) {
		sys, err := NewActorSystem("")
		assert.Error(t, err)
		assert.Nil(t, sys)
		require.ErrorIs(t, err, gerrors.ErrNameRequired)
	})
	t.Run("With invalid actor system Name", func(t *testing.T) {
		sys, err := NewActorSystem("$omeN@me")
		assert.Error(t, err)
		assert.Nil(t, sys)
		require.ErrorIs(t, err, gerrors.ErrInvalidActorSystemName)
	})
	t.Run("With RemoteActor/ActorOf with clustering enabled", func(t *testing.T) {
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
		provider := new(mocksdiscovery.Provider)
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

		require.NotZero(t, newActorSystem.PeersPort())
		assert.EqualValues(t, clusterPort, newActorSystem.PeersPort())
		require.NotZero(t, newActorSystem.DiscoveryPort())
		assert.EqualValues(t, gossipPort, newActorSystem.DiscoveryPort())

		// create an actor
		actorName := uuid.NewString()
		actor := NewMockActor()
		actorRef, err := newActorSystem.Spawn(ctx, actorName, actor)
		assert.NoError(t, err)
		assert.NotNil(t, actorRef)

		// wait for a while for replication to take effect
		// otherwise the subsequent test will return actor not found
		pause.For(time.Second)

		// the actor should now exist
		exists, err := newActorSystem.ActorExists(ctx, actorName)
		require.NoError(t, err)
		require.True(t, exists)

		// get the actor
		pid, err := newActorSystem.ActorOf(ctx, actorName)
		require.NoError(t, err)
		require.NotNil(t, pid)

		remoting := remoteclient.NewClient()
		from := address.NoSender()
		reply, err := remoting.RemoteAsk(ctx, from, pathToAddress(pid.Path()), new(testpb.TestReply), 20*time.Second)
		require.NoError(t, err)
		require.NotNil(t, reply)

		// assert actor not found
		actorName = "some-actor"
		exists, err = newActorSystem.ActorExists(ctx, actorName)
		require.NoError(t, err)
		require.False(t, exists)

		pid, err = newActorSystem.ActorOf(ctx, actorName)
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrActorNotFound)
		require.Nil(t, pid)

		// stop the actor after some time
		pause.For(time.Second)

		remoting.Close()
		err = newActorSystem.Stop(ctx)
		assert.NoError(t, err)
		provider.AssertExpectations(t)
	})
	t.Run("With remoting enabled", func(t *testing.T) {
		ctx := context.TODO()
		remotingPort := dynaport.Get(1)[0]

		logger := log.DiscardLogger
		host := "127.0.0.1"

		newActorSystem, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		require.NoError(t, err)

		// start the actor system
		err = newActorSystem.Start(ctx)
		require.NoError(t, err)

		// wait for the cluster to fully start
		pause.For(time.Second)

		// create an actor
		actorName := uuid.NewString()

		pid, err := newActorSystem.ActorOf(ctx, actorName)
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrMethodCallNotAllowed)
		require.Nil(t, pid)

		err = newActorSystem.Stop(ctx)
		require.NoError(t, err)
	})
	t.Run("With same-named children under different parents across nodes", func(t *testing.T) {
		ctx := context.TODO()
		srv := startNatsServer(t)

		owner, ownerProvider := startNATsSystem(t, srv.Addr().String())
		require.NotNil(t, ownerProvider)
		observer, observerProvider := startNATsSystem(t, srv.Addr().String())
		require.NotNil(t, observerProvider)

		p1, err := owner.Spawn(ctx, "p1", NewMockSupervisor(), WithRelocationDisabled())
		require.NoError(t, err)
		p2, err := owner.Spawn(ctx, "p2", NewMockSupervisor(), WithRelocationDisabled())
		require.NoError(t, err)

		firstKid, err := p1.SpawnChild(ctx, "kid", NewMockSupervised())
		require.NoError(t, err)
		secondKid, err := p2.SpawnChild(ctx, "kid", NewMockSupervised())
		require.NoError(t, err)

		// each child has its own registry record, keyed by its qualified name
		actual, err := observer.ActorOf(ctx, "p1/kid")
		require.NoError(t, err)
		require.True(t, actual.IsRemote())
		require.Equal(t, firstKid.ID(), actual.ID())

		actual, err = observer.ActorOf(ctx, "p2/kid")
		require.NoError(t, err)
		require.True(t, actual.IsRemote())
		require.Equal(t, secondKid.ID(), actual.ID())

		// a child is not registered under its bare name
		_, err = observer.ActorOf(ctx, "kid")
		require.ErrorIs(t, err, gerrors.ErrActorNotFound)

		// restarting a child from the other node restarts that child only
		respawned, err := observer.ReSpawn(ctx, "p1/kid")
		require.NoError(t, err)
		require.Equal(t, firstKid.ID(), respawned.ID())
		require.EqualValues(t, 1, firstKid.RestartCount())
		require.Zero(t, secondKid.RestartCount())

		// stopping one child from the other node removes only its own record
		require.NoError(t, observer.Kill(ctx, "p2/kid"))

		require.Eventually(t, func() bool {
			exists, err := observer.ActorExists(ctx, "p2/kid")
			return err == nil && !exists
		}, 5*time.Second, 100*time.Millisecond)

		require.True(t, firstKid.IsRunning())

		exists, err := observer.ActorExists(ctx, "p1/kid")
		require.NoError(t, err)
		require.True(t, exists)

		require.NoError(t, observer.Stop(ctx))
		require.NoError(t, owner.Stop(ctx))
		srv.Shutdown()
	})
	t.Run("With ActorOf:remoting not enabled", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := sys.Start(ctx)
		assert.NoError(t, err)

		actorName := "actorQA"
		actor := NewMockActor()
		actorRef, err := sys.Spawn(ctx, actorName, actor)
		assert.NoError(t, err)
		assert.NotNil(t, actorRef)

		pid, err := sys.ActorOf(ctx, actorName)
		require.NoError(t, err)
		require.NotNil(t, pid)

		// stop the actor after some time
		pause.For(time.Second)

		err = sys.Stop(ctx)
		assert.NoError(t, err)
	})
	t.Run("With ActorOf: not found", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := sys.Start(ctx)
		assert.NoError(t, err)

		actorName := "notFound"

		exists, err := sys.ActorExists(ctx, actorName)
		require.NoError(t, err)
		require.False(t, exists)

		pid, err := sys.ActorOf(ctx, actorName)
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrActorNotFound)
		require.Nil(t, pid)

		// stop the actor after some time
		pause.For(time.Second)

		t.Cleanup(
			func() {
				err = sys.Stop(ctx)
				assert.NoError(t, err)
			},
		)
	})

	t.Run("ActorOf returns error when cluster lookup fails", func(t *testing.T) {
		ctx := context.TODO()
		actorName := uuid.NewString()

		clusterMock := new(mockscluster.Cluster)
		system := newReplicationSystem(clusterMock)

		system.locker.Lock()
		system.actors = newTree()
		system.locker.Unlock()

		clusterMock.EXPECT().GetActor(mock.Anything, actorName).Return(nil, assert.AnError)
		t.Cleanup(func() { clusterMock.AssertExpectations(t) })

		pid, err := system.ActorOf(ctx, actorName)
		require.Error(t, err)
		assert.ErrorIs(t, err, assert.AnError)
		assert.ErrorContains(t, err, "failed to fetch remote actor")
		require.Nil(t, pid)
	})
	t.Run("With ActorOf actor system started", func(t *testing.T) {
		ctx := context.TODO()
		remotingPort := dynaport.Get(1)[0]

		logger := log.DiscardLogger
		host := "127.0.0.1"

		newActorSystem, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		require.NoError(t, err)

		// create an actor
		actorName := uuid.NewString()

		pid, err := newActorSystem.ActorOf(ctx, actorName)
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrActorSystemNotStarted)
		require.Nil(t, pid)
	})
	t.Run("ActorOf returns error when actor is stopping", func(t *testing.T) {
		ctx := context.TODO()
		actorSystem, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := actorSystem.Start(ctx)
		assert.NoError(t, err)

		actorName := "actorQA"
		actor := NewMockActor()
		actorRef, err := actorSystem.Spawn(ctx, actorName, actor)
		assert.NoError(t, err)
		assert.NotNil(t, actorRef)

		// initiate stopping of the actor
		actorRef.setState(stoppingState, true)

		pid, err := actorSystem.ActorOf(ctx, actorName)
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrActorNotFound)
		require.Nil(t, pid)

		// reset the stopping flag for cleanup
		actorRef.setState(stoppingState, false)

		// stop the actor after some time
		pause.For(time.Second)

		err = actorSystem.Stop(ctx)
		assert.NoError(t, err)
	})

	t.Run("With an actor that left the tree after its node was found", func(t *testing.T) {
		ctx := context.TODO()
		sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))
		t.Cleanup(func() { assert.NoError(t, sys.Stop(ctx)) })

		impl := sys.(*actorSystem)
		actorName := "leaving"
		actorRef, err := sys.Spawn(ctx, actorName, NewMockActor())
		require.NoError(t, err)

		found, err := sys.ActorOf(ctx, actorName)
		require.NoError(t, err)
		require.True(t, found.Equals(actorRef))

		clearPIDSlot(t, impl, actorRef)

		pid, err := sys.ActorOf(ctx, actorName)
		require.ErrorIs(t, err, gerrors.ErrActorNotFound)
		require.Nil(t, pid)

		exists, err := sys.ActorExists(ctx, actorName)
		require.NoError(t, err)
		require.False(t, exists)

		require.ErrorIs(t, sys.Kill(ctx, actorName), gerrors.ErrActorNotFound)

		pid, err = sys.ReSpawn(ctx, actorName)
		require.ErrorIs(t, err, gerrors.ErrActorNotFound)
		require.Nil(t, pid)
	})

	t.Run("With ReSpawn", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := sys.Start(ctx)
		assert.NoError(t, err)

		consumer, err := sys.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, consumer)

		actorName := "exchanger"
		actorRef, err := sys.Spawn(ctx, actorName, &MockExchanger{})
		assert.NoError(t, err)
		assert.NotNil(t, actorRef)

		pause.For(500 * time.Millisecond)

		// send a message to the actor
		actual, err := Ask(ctx, actorRef, new(testpb.TestReply), replyTimeout)
		require.NoError(t, err)
		require.NotNil(t, actual)
		expected := new(testpb.Reply)
		reply, ok := actual.(*testpb.Reply)
		require.True(t, ok)
		require.True(t, proto.Equal(expected, reply))
		require.True(t, actorRef.IsRunning())

		pause.For(500 * time.Millisecond)

		// restart the actor
		_, err = sys.ReSpawn(ctx, actorName)
		require.NoError(t, err)

		// wait for the actor to complete start
		// TODO we can add a callback for complete start
		pause.For(time.Second)
		require.True(t, actorRef.IsRunning())

		var items []*ActorRestarted
		for message := range consumer.Iterator() {
			payload := message.Payload()
			restarted, ok := payload.(*ActorRestarted)
			if ok {
				items = append(items, restarted)
			}
		}

		require.Len(t, items, 1)

		// send a message to the actor
		actual, err = Ask(ctx, actorRef, new(testpb.TestReply), replyTimeout)
		require.NoError(t, err)
		require.NotNil(t, actual)

		t.Cleanup(
			func() {
				err = sys.Stop(ctx)
				assert.NoError(t, err)
			},
		)
	})
	t.Run("With ReSpawn with PreStart failure", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem(
			"testSys",
			WithLogger(log.DiscardLogger),
		)

		// start the actor system
		err := sys.Start(ctx)
		assert.NoError(t, err)

		actorName := "actor"
		actorRef, err := sys.Spawn(ctx, actorName, NewMockRestartFailingActor(),
			WithPassivationStrategy(passivation.NewTimeBasedStrategy(time.Minute)))
		assert.NoError(t, err)
		assert.NotNil(t, actorRef)

		require.True(t, actorRef.IsRunning())

		// wait for a while for the system to stop
		pause.For(time.Second)
		// restart the actor
		pid, err := sys.ReSpawn(ctx, actorName)
		require.Error(t, err)
		require.Nil(t, pid)

		require.False(t, actorRef.IsRunning())

		t.Cleanup(
			func() {
				err = sys.Stop(ctx)
				assert.NoError(t, err)
			},
		)
	})
	t.Run("With ReSpawn: actor not found", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := sys.Start(ctx)
		assert.NoError(t, err)

		actorName := "exchanger"
		actorRef, err := sys.Spawn(ctx, actorName, &MockExchanger{})
		assert.NoError(t, err)
		assert.NotNil(t, actorRef)

		// send a message to the actor
		actual, err := Ask(ctx, actorRef, new(testpb.TestReply), replyTimeout)
		require.NoError(t, err)
		require.NotNil(t, actual)
		reply, ok := actual.(*testpb.Reply)
		require.True(t, ok)
		expected := new(testpb.Reply)
		require.True(t, proto.Equal(expected, reply))
		require.True(t, actorRef.IsRunning())
		// stop the actor after some time
		pause.For(time.Second)

		err = sys.Kill(ctx, actorName)
		require.NoError(t, err)

		// wait for a while for the system to stop
		pause.For(time.Second)
		// restart the actor
		_, err = sys.ReSpawn(ctx, actorName)
		require.Error(t, err)

		t.Cleanup(
			func() {
				err = sys.Stop(ctx)
				assert.NoError(t, err)
			},
		)
	})
	t.Run("With ReSpawn an actor when not System started", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		_, err := sys.ReSpawn(ctx, "some-actor")
		assert.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrActorSystemNotStarted)
	})
	t.Run("With ReSpawn: remote actor in cluster - success", func(t *testing.T) {
		ctx := context.TODO()
		actorName := "remoteActor"
		remoteHost := "10.0.0.1"
		remotePort := 9090

		clusterMock, remotingMock, system := newReSpawnClusterSystem(t)

		addr := address.New(actorName, "test-replication", remoteHost, remotePort)
		clusterMock.EXPECT().GetActor(mock.Anything, actorName).Return(internalpb.Actor_builder{
			Address: addr.String(),
		}.Build(), nil)
		// the record is non-relocatable, so the lookup confirms its node is a member
		clusterMock.EXPECT().Members(mock.Anything).Return([]*cluster.Peer{{Host: remoteHost, RemotingPort: remotePort}}, nil)
		remotingMock.EXPECT().RemoteReSpawn(mock.Anything, remoteHost, remotePort, actorName).Return(nil, nil)

		pid, err := system.ReSpawn(ctx, actorName)
		require.NoError(t, err)
		require.NotNil(t, pid)
		assert.True(t, pid.IsRemote())
		assert.Equal(t, actorName, pid.Name())
	})
	t.Run("With ReSpawn: remote actor - ActorOf fails", func(t *testing.T) {
		ctx := context.TODO()
		actorName := "remoteActor"

		clusterMock, _, system := newReSpawnClusterSystem(t)

		clusterMock.EXPECT().GetActor(mock.Anything, actorName).Return(nil, cluster.ErrActorNotFound)

		pid, err := system.ReSpawn(ctx, actorName)
		require.Error(t, err)
		require.Nil(t, pid)
		assert.ErrorContains(t, err, "failed to fetch remote actor")
		assert.ErrorIs(t, err, gerrors.ErrActorNotFound)
	})
	t.Run("With ReSpawn: remote actor - RemoteReSpawn fails", func(t *testing.T) {
		ctx := context.TODO()
		actorName := "remoteActor"
		remoteHost := "10.0.0.1"
		remotePort := 9090

		clusterMock, remotingMock, system := newReSpawnClusterSystem(t)

		addr := address.New(actorName, "test-replication", remoteHost, remotePort)
		clusterMock.EXPECT().GetActor(mock.Anything, actorName).Return(internalpb.Actor_builder{
			Address: addr.String(),
		}.Build(), nil)
		// the record is non-relocatable, so the lookup confirms its node is a member
		clusterMock.EXPECT().Members(mock.Anything).Return([]*cluster.Peer{{Host: remoteHost, RemotingPort: remotePort}}, nil)
		remotingMock.EXPECT().RemoteReSpawn(mock.Anything, remoteHost, remotePort, actorName).
			Return(nil, assert.AnError)

		pid, err := system.ReSpawn(ctx, actorName)
		require.Error(t, err)
		require.Nil(t, pid)
		assert.ErrorContains(t, err, "failed to re-spawn remote actor")
		assert.ErrorIs(t, err, assert.AnError)
	})
	t.Run("ReSpawn with remoting enabled", func(t *testing.T) {
		ctx := context.TODO()
		remotingPort := dynaport.Get(1)[0]

		logger := log.DiscardLogger
		host := "127.0.0.1"

		newActorSystem, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		require.NoError(t, err)

		// start the actor system
		err = newActorSystem.Start(ctx)
		require.NoError(t, err)

		actorName := "exchanger"
		actorRef, err := newActorSystem.Spawn(ctx, actorName, &MockExchanger{})
		assert.NoError(t, err)
		assert.NotNil(t, actorRef)

		// send a message to the actor
		actual, err := Ask(ctx, actorRef, new(testpb.TestReply), replyTimeout)
		require.NoError(t, err)
		require.NotNil(t, actual)
		expected := new(testpb.Reply)
		reply, ok := actual.(*testpb.Reply)
		require.True(t, ok)
		require.True(t, proto.Equal(expected, reply))
		require.True(t, actorRef.IsRunning())
		// stop the actor after some time
		pause.For(time.Second)

		// restart the actor
		_, err = newActorSystem.ReSpawn(ctx, actorName)
		require.NoError(t, err)

		// wait for the actor to complete start
		// TODO we can add a callback for complete start
		pause.For(time.Second)
		require.True(t, actorRef.IsRunning())

		t.Cleanup(
			func() {
				err = newActorSystem.Stop(ctx)
				assert.NoError(t, err)
			},
		)
	})
	t.Run("With NumActors", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := sys.Start(ctx)
		assert.NoError(t, err)

		actorName := "exchanger"
		actorRef, err := sys.Spawn(ctx, actorName, &MockExchanger{})
		assert.NoError(t, err)
		assert.NotNil(t, actorRef)

		// wait for the start of the actor to be complete
		pause.For(time.Second)

		assert.EqualValues(t, 1, sys.NumActors())

		t.Cleanup(
			func() {
				err = sys.Stop(ctx)
				assert.NoError(t, err)
			},
		)
	})
	t.Run("With remoting enabled: Actor not found", func(t *testing.T) {
		ctx := context.TODO()
		remotingPort := dynaport.Get(1)[0]

		logger := log.DiscardLogger
		host := "127.0.0.1"

		newActorSystem, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		require.NoError(t, err)

		// start the actor system
		err = newActorSystem.Start(ctx)
		require.NoError(t, err)

		pause.For(time.Second)

		remoting := remoteclient.NewClient()
		actorName := "some-actor"
		addr, err := remoting.RemoteLookup(ctx, host, remotingPort, actorName)
		require.NoError(t, err)
		require.True(t, addr.Equals(address.NoSender()))

		// attempt to send a message will fail
		addr = address.New(actorName, "", host, remotingPort)
		from := address.NoSender()
		reply, err := remoting.RemoteAsk(ctx, from, addr, new(testpb.TestReply), 20*time.Second)
		require.Error(t, err)
		require.Nil(t, reply)

		// stop the actor after some time
		pause.For(time.Second)

		remoting.Close()
		t.Cleanup(
			func() {
				err = newActorSystem.Stop(ctx)
				assert.NoError(t, err)
			},
		)
	})
	t.Run("With Stop failure when system not started", func(t *testing.T) {
		ctx := context.TODO()
		remotingPort := dynaport.Get(1)[0]

		logger := log.DiscardLogger
		host := "127.0.0.1"

		newActorSystem, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		require.NoError(t, err)

		err = newActorSystem.Stop(ctx)
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrActorSystemNotStarted)
	})
	t.Run("With ActorOf failure when cluster lookup fails", func(t *testing.T) {
		ctx := context.TODO()
		actorName := uuid.NewString()

		clusterMock := new(mockscluster.Cluster)
		system := newReplicationSystem(clusterMock)

		clusterMock.EXPECT().GetActor(mock.Anything, actorName).Return(nil, assert.AnError)
		t.Cleanup(func() { clusterMock.AssertExpectations(t) })

		pid, err := system.ActorOf(ctx, actorName)
		require.Error(t, err)
		assert.ErrorIs(t, err, assert.AnError)
		assert.ErrorContains(t, err, "failed to fetch remote actor")
		require.Nil(t, pid)
	})
	t.Run("With ActorOf failure when cluster address is invalid", func(t *testing.T) {
		ctx := context.TODO()
		actorName := "remoteActor"

		clusterMock := new(mockscluster.Cluster)
		system := newReplicationSystem(clusterMock)

		system.locker.Lock()
		system.actors = newTree()
		system.locker.Unlock()

		clusterMock.EXPECT().GetActor(mock.Anything, actorName).Return(internalpb.Actor_builder{
			Address: "invalid-address",
		}.Build(), nil)
		t.Cleanup(func() { clusterMock.AssertExpectations(t) })

		pid, err := system.ActorOf(ctx, actorName)
		require.Error(t, err)
		assert.ErrorContains(t, err, "address format is invalid")
		require.Nil(t, pid)
	})
	t.Run("With ActorOf local", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := sys.Start(ctx)
		assert.NoError(t, err)

		// create an actor
		actorName := "exchanger"
		ref, err := sys.Spawn(ctx, actorName, &MockExchanger{})
		assert.NoError(t, err)
		require.NotNil(t, ref)

		// locate the actor
		local, err := sys.ActorOf(ctx, actorName)
		require.NoError(t, err)
		require.NotNil(t, local)

		require.Equal(t, ref.Path().String(), local.Path().String())

		// stop the actor after some time
		pause.For(time.Second)

		t.Cleanup(
			func() {
				err = sys.Stop(ctx)
				assert.NoError(t, err)
			},
		)
	})
	t.Run("With ActorOf: Actor not found", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := sys.Start(ctx)
		assert.NoError(t, err)

		// locate the actor
		ref, err := sys.ActorOf(ctx, "some-name")
		require.Error(t, err)
		require.Nil(t, ref)
		require.ErrorIs(t, err, gerrors.ErrActorNotFound)

		// stop the actor after some time
		pause.For(time.Second)

		t.Cleanup(
			func() {
				err = sys.Stop(ctx)
				assert.NoError(t, err)
			},
		)
	})
	t.Run("With ActorOf when system not started", func(t *testing.T) {
		ctx := context.Background()
		sys, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// create an actor
		actorName := "exchanger"

		// locate the actor
		local, err := sys.ActorOf(ctx, actorName)
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrActorSystemNotStarted)
		require.Nil(t, local)
	})
	t.Run("With Kill an actor when not System started", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		err := sys.Kill(ctx, "Test")
		assert.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrActorSystemNotStarted)
	})
	t.Run("With Kill an actor when actor not found", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := sys.Start(ctx)
		assert.NoError(t, err)
		err = sys.Kill(ctx, "Test")
		assert.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrActorNotFound)
		t.Cleanup(
			func() {
				err = sys.Stop(ctx)
				assert.NoError(t, err)
			},
		)
	})
	t.Run("With Kill: remote actor not found in cluster", func(t *testing.T) {
		ctx := context.TODO()
		actorName := "remoteActor"

		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)

		system.locker.Lock()
		system.actors = newTree()
		system.locker.Unlock()

		clusterMock.EXPECT().GetActor(mock.Anything, actorName).Return(nil, cluster.ErrActorNotFound)

		err := system.Kill(ctx, actorName)
		require.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrActorNotFound)
	})
	t.Run("With Kill: cluster lookup failure", func(t *testing.T) {
		ctx := context.TODO()
		actorName := "remoteActor"

		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)

		system.locker.Lock()
		system.actors = newTree()
		system.locker.Unlock()

		clusterMock.EXPECT().GetActor(mock.Anything, actorName).Return(nil, assert.AnError)

		err := system.Kill(ctx, actorName)
		require.Error(t, err)
		assert.ErrorIs(t, err, assert.AnError)
		assert.ErrorContains(t, err, "failed to fetch remote actor")
	})
	t.Run("With Kill: cluster returned invalid address", func(t *testing.T) {
		ctx := context.TODO()
		actorName := "remoteActor"

		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)

		system.locker.Lock()
		system.actors = newTree()
		system.locker.Unlock()

		clusterMock.EXPECT().GetActor(mock.Anything, actorName).Return(internalpb.Actor_builder{
			Address: "invalid-address",
		}.Build(), nil)

		err := system.Kill(ctx, actorName)
		require.Error(t, err)
		assert.ErrorContains(t, err, "failed to parse remote actor")
		assert.ErrorContains(t, err, "address format is invalid")
	})
	t.Run("With Kill: stop remote actor via remoting", func(t *testing.T) {
		ctx := context.TODO()
		actorName := "remoteActor"
		remoteHost := "10.0.0.1"
		remotePort := 9090

		clusterMock := mockscluster.NewCluster(t)
		remotingMock := mocksremote.NewClient(t)
		system := newReplicationSystem(clusterMock)

		system.locker.Lock()
		system.actors = newTree()
		system.remoting = remotingMock
		system.locker.Unlock()

		addr := address.New(actorName, "test-replication", remoteHost, remotePort)
		clusterMock.EXPECT().GetActor(mock.Anything, actorName).Return(internalpb.Actor_builder{
			Address: addr.String(),
		}.Build(), nil)
		// the record is non-relocatable, so the lookup confirms its node is a member
		clusterMock.EXPECT().Members(mock.Anything).Return([]*cluster.Peer{{Host: remoteHost, RemotingPort: remotePort}}, nil)
		remotingMock.EXPECT().RemoteStop(mock.Anything, remoteHost, remotePort, actorName).Return(nil)

		err := system.Kill(ctx, actorName)
		require.NoError(t, err)
	})
	t.Run("With Kill: remote actor on a departed node is not found", func(t *testing.T) {
		ctx := context.TODO()
		actorName := "remoteActor"

		clusterMock := mockscluster.NewCluster(t)
		remotingMock := mocksremote.NewClient(t)
		system := newReplicationSystem(clusterMock)

		system.locker.Lock()
		system.actors = newTree()
		system.remoting = remotingMock
		system.locker.Unlock()

		addr := address.New(actorName, "test-replication", "10.0.0.1", 9090)
		clusterMock.EXPECT().GetActor(mock.Anything, actorName).Return(internalpb.Actor_builder{
			Address: addr.String(),
		}.Build(), nil)
		// the node is no longer a member: nothing is sent to it
		clusterMock.EXPECT().Members(mock.Anything).Return(nil, nil)

		err := system.Kill(ctx, actorName)
		require.ErrorIs(t, err, gerrors.ErrActorNotFound)
	})
	t.Run("With kill: stop remote actor", func(t *testing.T) {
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

		// let us create 4 actors on each node
		for j := 1; j <= 4; j++ {
			actorName := fmt.Sprintf("Actor1-%d", j)
			pid, err := node1.Spawn(ctx, actorName, NewMockActor(), WithRelocationDisabled())
			require.NoError(t, err)
			require.NotNil(t, pid)
		}

		pause.For(time.Second)

		for j := 1; j <= 4; j++ {
			actorName := fmt.Sprintf("Actor2-%d", j)
			pid, err := node2.Spawn(ctx, actorName, NewMockActor(), WithRelocationDisabled())
			require.NoError(t, err)
			require.NotNil(t, pid)
		}

		pause.For(time.Second)

		for j := 1; j <= 4; j++ {
			actorName := fmt.Sprintf("Actor3-%d", j)
			pid, err := node3.Spawn(ctx, actorName, NewMockActor(), WithRelocationDisabled())
			require.NoError(t, err)
			require.NotNil(t, pid)
		}

		pause.For(time.Second)

		sender, err := node1.ActorOf(ctx, "Actor1-1")
		require.NoError(t, err)
		require.NotNil(t, sender)

		// let us access some of the node2 actors from node 1 and  node 3
		actorName := "Actor2-1"
		err = node1.Kill(ctx, actorName)
		require.NoError(t, err)

		pause.For(time.Second)

		err = node3.Kill(ctx, actorName)
		require.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrActorNotFound)

		err = node2.Kill(ctx, actorName)
		require.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrActorNotFound)

		assert.NoError(t, node1.Stop(ctx))
		assert.NoError(t, node2.Stop(ctx))
		assert.NoError(t, node3.Stop(ctx))
		assert.NoError(t, sd1.Close())
		assert.NoError(t, sd2.Close())
		assert.NoError(t, sd3.Close())
		srv.Shutdown()
	})
	t.Run("With housekeeping", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem(
			"housekeeperSys",
			WithLogger(log.DiscardLogger),
		)

		// start the actor system
		err := sys.Start(ctx)
		assert.NoError(t, err)

		// wait for the system to properly start
		pause.For(time.Second)

		actorName := "HousekeeperActor"
		actorHandler := NewMockActor()
		actorRef, err := sys.Spawn(ctx, actorName, actorHandler,
			WithPassivationStrategy(passivation.NewTimeBasedStrategy(passivateAfter)),
		)
		require.NoError(t, err)
		require.NotNil(t, actorRef)

		// wait for the actor to properly start
		pause.For(time.Second)

		// locate the actor
		ref, err := sys.ActorOf(ctx, actorName)
		require.Error(t, err)
		require.Nil(t, ref)
		require.ErrorIs(t, err, gerrors.ErrActorNotFound)

		// stop the actor after some time
		pause.For(time.Second)

		t.Cleanup(
			func() {
				err = sys.Stop(ctx)
				assert.NoError(t, err)
			},
		)
	})
	t.Run("With PeersPort and DiscoveryPort returning zero in non cluster env", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem(
			"test",
			WithLogger(log.DiscardLogger),
		)

		// start the actor system
		err := sys.Start(ctx)
		assert.NoError(t, err)

		// wait for the system to properly start
		pause.For(time.Second)

		port := sys.PeersPort()
		assert.Zero(t, port)
		port = sys.DiscoveryPort()
		assert.Zero(t, port)

		err = sys.Stop(ctx)
		assert.NoError(t, err)
	})
	t.Run("With Partition when the actor system is not started or not clustered", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem(
			"test",
			WithLogger(log.DiscardLogger),
		)

		partition, err := sys.Partition(ctx, "some-actor")
		require.ErrorIs(t, err, gerrors.ErrActorSystemNotStarted)
		require.Zero(t, partition)

		require.NoError(t, sys.Start(ctx))

		partition, err = sys.Partition(ctx, "some-actor")
		require.ErrorIs(t, err, gerrors.ErrClusterDisabled)
		require.Zero(t, partition)

		require.NoError(t, sys.Stop(ctx))
	})
	t.Run("With Partition when cluster mode is enabled", func(t *testing.T) {
		ctx := context.TODO()
		srv := startNatsServer(t)
		nodes, providers := startNATsSystems(t, srv.Addr().String(), 3)

		// every node spawns a top-level actor, and the first one a child as well
		parent, err := nodes[0].Spawn(ctx, "actor11", NewMockActor())
		require.NoError(t, err)

		_, err = parent.SpawnChild(ctx, "child", NewMockActor())
		require.NoError(t, err)

		_, err = nodes[1].Spawn(ctx, "actor21", NewMockActor())
		require.NoError(t, err)

		_, err = nodes[2].Spawn(ctx, "actor31", NewMockActor())
		require.NoError(t, err)

		// every node reads the same partition for every registered actor
		for _, name := range []string{"actor11", "actor11/child", "actor21", "actor31"} {
			expected, err := nodes[0].Partition(ctx, name)
			require.NoErrorf(t, err, "node 1 has no partition for %s", name)

			for i, node := range nodes[1:] {
				partition, err := node.Partition(ctx, name)
				require.NoErrorf(t, err, "node %d has no partition for %s", i+2, name)
				require.Equalf(t, expected, partition, "node %d reads another partition for %s", i+2, name)
			}
		}

		// a name without a registry record has no partition on any node
		for _, node := range nodes {
			partition, err := node.Partition(ctx, "never-spawned")
			require.ErrorIs(t, err, gerrors.ErrActorNotFound)
			require.Zero(t, partition)
		}

		// a stopped node reports it is not running
		require.NoError(t, nodes[2].Stop(ctx))

		partition, err := nodes[2].Partition(ctx, "actor11")
		require.ErrorIs(t, err, gerrors.ErrActorSystemNotStarted)
		require.Zero(t, partition)

		require.NoError(t, nodes[1].Stop(ctx))
		require.NoError(t, nodes[0].Stop(ctx))

		for _, provider := range providers {
			require.NoError(t, provider.Close())
		}

		srv.Shutdown()
	})

	t.Run("With Partition returning the registry read error", func(t *testing.T) {
		ctx := context.TODO()
		clusterMock := new(mockscluster.Cluster)
		system := newReplicationSystem(clusterMock)

		clusterMock.EXPECT().GetPartition(mock.Anything, "worker").Return(0, assert.AnError).Once()
		clusterMock.EXPECT().GetPartition(mock.Anything, "missing").Return(0, cluster.ErrActorNotFound).Once()
		t.Cleanup(func() { clusterMock.AssertExpectations(t) })

		// a read failure is returned as it is
		partition, err := system.Partition(ctx, "worker")
		require.ErrorIs(t, err, assert.AnError)
		require.Zero(t, partition)

		// a missing record is the public ErrActorNotFound
		partition, err = system.Partition(ctx, "missing")
		require.ErrorIs(t, err, gerrors.ErrActorNotFound)
		require.Zero(t, partition)
	})
	t.Run("With actor PostStop error", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := sys.Start(ctx)
		assert.NoError(t, err)

		actor := &MockPostStopFailingActor{}
		actorRef, err := sys.Spawn(ctx, "Test", actor)
		assert.NoError(t, err)
		assert.NotNil(t, actorRef)

		// stop the actor after some time
		pause.For(time.Second)

		t.Cleanup(
			func() {
				assert.Error(t, sys.Stop(ctx))
			},
		)
	})
	t.Run("With deadletter subscription ", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := sys.Start(ctx)
		assert.NoError(t, err)

		// wait for complete start
		pause.For(time.Second)

		// create a deadletter subscriber
		consumer, err := sys.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, consumer)

		// create the black hole actor
		actor := &MockUnhandledActor{}
		actorRef, err := sys.Spawn(ctx, "unhandledQA", actor)
		assert.NoError(t, err)
		assert.NotNil(t, actorRef)

		// wait a while
		pause.For(time.Second)

		// every message sent to the actor will result in deadletter
		for range 5 {
			require.NoError(t, Tell(ctx, actorRef, new(testpb.TestSend)))
		}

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

		require.Len(t, items, 5)
		item := items[0]
		require.Equal(t, actorRef.ID(), item.Receiver().String())
		msg := item.Message()
		require.NotNil(t, msg)
		require.IsType(t, &testpb.TestSend{}, msg)
		require.NotZero(t, item.SendTime())

		// unsubscribe the consumer
		err = sys.Unsubscribe(consumer)
		require.NoError(t, err)

		metric := sys.Metric(ctx)
		require.NotNil(t, metric)
		require.EqualValues(t, 1, metric.ActorsCount())
		require.EqualValues(t, 5, metric.DeadlettersCount())
		require.NotZero(t, metric.Uptime())

		err = sys.Stop(ctx)
		assert.NoError(t, err)
	})
	t.Run("With deadletter subscription when not started", func(t *testing.T) {
		sys, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// create a deadletter subscriber
		consumer, err := sys.Subscribe()
		require.Error(t, err)
		require.Nil(t, consumer)
	})
	t.Run("With deadletter unsubscription when not started", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := sys.Start(ctx)
		assert.NoError(t, err)

		consumer, err := sys.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, consumer)

		// stop the actor system
		assert.NoError(t, sys.Stop(ctx))

		pause.For(time.Second)

		// create a deadletter subscriber
		err = sys.Unsubscribe(consumer)
		require.Error(t, err)
	})
	t.Run("With Passivation with clustering enabled", func(t *testing.T) {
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
		provider := new(mocksdiscovery.Provider)
		provider.EXPECT().ID().Return("testDisco")
		provider.EXPECT().Initialize().Return(nil)
		provider.EXPECT().Register().Return(nil)
		provider.EXPECT().Deregister().Return(nil)
		provider.EXPECT().DiscoverPeers().Return(addrs, nil)
		provider.EXPECT().Close().Return(nil)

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

		// start the actor system
		err = newActorSystem.Start(ctx)
		require.NoError(t, err)

		// wait for the cluster to start
		pause.For(time.Second)

		require.True(t, newActorSystem.Running())

		// create an actor
		actorName := uuid.NewString()
		actor := NewMockActor()
		actorRef, err := newActorSystem.Spawn(ctx, actorName, actor,
			WithPassivationStrategy(passivation.NewTimeBasedStrategy(passivateAfter)))
		assert.NoError(t, err)
		assert.NotNil(t, actorRef)

		// wait for a while for replication to take effect
		// otherwise the subsequent test will return actor not found
		pause.For(time.Second)

		// get the actor
		pid, err := newActorSystem.ActorOf(ctx, actorName)
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrActorNotFound)
		require.Nil(t, pid)

		// stop the actor after some time
		pause.For(time.Second)
		err = newActorSystem.Stop(ctx)
		assert.NoError(t, err)
		provider.AssertExpectations(t)
	})
	t.Run("With cluster events subscription", func(t *testing.T) {
		// create a context
		ctx := context.TODO()
		// start the NATS server
		srv := startNatsServer(t)

		// create and start system cluster
		cl1, sd1 := startNATsSystem(t, srv.Addr().String())
		peerAddress1 := cl1.PeersAddress()
		require.NotEmpty(t, peerAddress1)

		// create a subscriber to node 1
		subscriber1, err := cl1.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, subscriber1)

		// create and start system cluster
		cl2, sd2 := startNATsSystem(t, srv.Addr().String())
		peerAddress2 := cl2.PeersAddress()
		require.NotEmpty(t, peerAddress2)

		// create a subscriber to node 2
		subscriber2, err := cl2.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, subscriber2)

		// wait for some time
		pause.For(time.Second)

		// capture the joins
		var joins []*NodeJoined
		for event := range subscriber1.Iterator() {
			// get the event payload
			payload := event.Payload()
			// only listening to cluster event
			if nodeJoined, ok := payload.(*NodeJoined); ok {
				joins = append(joins, nodeJoined)
			}
		}

		// assert the joins list
		require.NotEmpty(t, joins)
		require.Len(t, joins, 1)
		require.Equal(t, peerAddress2, joins[0].Address())
		require.NotZero(t, joins[0].Timestamp())

		// wait for some time
		pause.For(time.Second)

		// stop the node
		require.NoError(t, cl1.Unsubscribe(subscriber1))
		require.NoError(t, cl1.Stop(ctx))
		require.NoError(t, sd1.Close())

		// wait for some time
		pause.For(time.Second)

		var lefts []*NodeLeft
		for event := range subscriber2.Iterator() {
			payload := event.Payload()

			// only listening to cluster event
			nodeLeft, ok := payload.(*NodeLeft)
			if ok {
				lefts = append(lefts, nodeLeft)
			}
		}

		require.NotEmpty(t, lefts)
		require.Len(t, lefts, 1)
		require.Equal(t, peerAddress1, lefts[0].Address())
		require.NotZero(t, lefts[0].Timestamp())

		require.NoError(t, cl2.Unsubscribe(subscriber2))

		assert.NoError(t, cl2.Stop(ctx))
		// stop the discovery engines
		assert.NoError(t, sd2.Close())
		// shutdown the nats server gracefully
		srv.Shutdown()
	})
	t.Run("With LeaderChanged event on coordinator transition", func(t *testing.T) {
		ctx := context.TODO()
		srv := startNatsServer(t)

		// cl1 starts first and is therefore the sole coordinator
		cl1, sd1 := startNATsSystem(t, srv.Addr().String())
		peerAddress1 := cl1.PeersAddress()
		require.NotEmpty(t, peerAddress1)

		subscriber1, err := cl1.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, subscriber1)

		// cl2 joins an already-formed cluster; it must not become coordinator
		cl2, sd2 := startNATsSystem(t, srv.Addr().String())
		peerAddress2 := cl2.PeersAddress()
		require.NotEmpty(t, peerAddress2)

		subscriber2, err := cl2.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, subscriber2)

		pause.For(time.Second)

		isLeader1, err := cl1.IsLeader(ctx)
		require.NoError(t, err)
		require.True(t, isLeader1)

		isLeader2, err := cl2.IsLeader(ctx)
		require.NoError(t, err)
		require.False(t, isLeader2)

		// joining an existing cluster does not change who the coordinator is,
		// so no LeaderChanged event should have been published on either side
		for event := range subscriber1.Iterator() {
			_, ok := event.Payload().(*LeaderChanged)
			require.False(t, ok, "unexpected LeaderChanged event on cl1 after cl2 joined")
		}
		for event := range subscriber2.Iterator() {
			_, ok := event.Payload().(*LeaderChanged)
			require.False(t, ok, "unexpected LeaderChanged event on cl2 after joining")
		}

		// the coordinator leaves the cluster
		require.NoError(t, cl1.Unsubscribe(subscriber1))
		require.NoError(t, cl1.Stop(ctx))
		require.NoError(t, sd1.Close())

		// cl2 is promoted to coordinator once cl1 departs, publishing exactly one
		// LeaderChanged that carries the new leader's address. Leadership handover
		// is eventual, so drain the subscriber until the event surfaces.
		var leaderChanges []*LeaderChanged
		require.Eventually(t, func() bool {
			for event := range subscriber2.Iterator() {
				if leaderChanged, ok := event.Payload().(*LeaderChanged); ok {
					leaderChanges = append(leaderChanges, leaderChanged)
				}
			}
			return len(leaderChanges) >= 1
		}, 10*time.Second, 200*time.Millisecond)

		require.Len(t, leaderChanges, 1)
		require.Equal(t, peerAddress2, leaderChanges[0].Address())
		require.NotZero(t, leaderChanges[0].Timestamp())

		isLeader2, err = cl2.IsLeader(ctx)
		require.NoError(t, err)
		require.True(t, isLeader2)

		require.NoError(t, cl2.Unsubscribe(subscriber2))
		assert.NoError(t, cl2.Stop(ctx))
		assert.NoError(t, sd2.Close())
		srv.Shutdown()
	})
	t.Run("With cluster events subscription (selfmanaged)", func(t *testing.T) {
		ctx := context.TODO()
		broadcastPort := dynaport.Get(1)[0]

		// create and start system cluster (mirrors "With cluster events subscription" but uses selfmanaged discovery)
		cl1, sd1 := startSelfManagedSystem(t, broadcastPort)
		peerAddress1 := cl1.PeersAddress()
		require.NotEmpty(t, peerAddress1)

		subscriber1, err := cl1.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, subscriber1)

		cl2, sd2 := startSelfManagedSystem(t, broadcastPort)
		peerAddress2 := cl2.PeersAddress()
		require.NotEmpty(t, peerAddress2)

		subscriber2, err := cl2.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, subscriber2)

		cl3, sd3 := startSelfManagedSystem(t, broadcastPort)
		peerAddress3 := cl3.PeersAddress()
		require.NotEmpty(t, peerAddress3)

		subscriber3, err := cl3.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, subscriber3)

		// wait for discovery and cluster formation (UDP broadcast on loopback)
		pause.For(6 * time.Second)

		// skip if cluster did not form (e.g. SO_REUSEPORT on loopback may not deliver cross-node)
		peers1, _ := cl1.Peers(ctx, time.Second)
		if len(peers1) < 2 {
			t.Skip("selfmanaged discovery did not form cluster on loopback (expected on some systems)")
		}

		// capture the joins (cl1 should see cl2 and cl3)
		var joins []*NodeJoined
		for event := range subscriber1.Iterator() {
			payload := event.Payload()
			if nodeJoined, ok := payload.(*NodeJoined); ok {
				joins = append(joins, nodeJoined)
			}
		}

		require.NotEmpty(t, joins)
		require.GreaterOrEqual(t, len(joins), 2)
		joinedAddrs := make(map[string]bool)
		for _, j := range joins {
			joinedAddrs[j.Address()] = true
			require.NotZero(t, j.Timestamp())
		}
		require.True(t, joinedAddrs[peerAddress2], "cl1 should see cl2 join")
		require.True(t, joinedAddrs[peerAddress3], "cl1 should see cl3 join")

		pause.For(time.Second)

		require.NoError(t, cl1.Unsubscribe(subscriber1))
		require.NoError(t, cl1.Stop(ctx))
		require.NoError(t, sd1.Close())

		pause.For(time.Second)

		var lefts []*NodeLeft
		for event := range subscriber2.Iterator() {
			payload := event.Payload()
			nodeLeft, ok := payload.(*NodeLeft)
			if ok {
				lefts = append(lefts, nodeLeft)
			}
		}

		require.NotEmpty(t, lefts)
		require.GreaterOrEqual(t, len(lefts), 1)
		require.Equal(t, peerAddress1, lefts[0].Address())
		require.NotZero(t, lefts[0].Timestamp())

		require.NoError(t, cl2.Unsubscribe(subscriber2))
		require.NoError(t, cl3.Unsubscribe(subscriber3))
		assert.NoError(t, cl2.Stop(ctx))
		assert.NoError(t, cl3.Stop(ctx))
		assert.NoError(t, sd2.Close())
		assert.NoError(t, sd3.Close())
	})
	t.Run("With PeerAddress empty when cluster not enabled", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := sys.Start(ctx)
		assert.NoError(t, err)
		require.Empty(t, sys.PeersAddress())

		require.NoError(t, sys.Stop(ctx))
	})
	t.Run("With PeerAddress empty when cluster enabled but node not initialized", func(t *testing.T) {
		sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)

		// clusterEnabled is set at construction time while clusterNode is only
		// assigned during Start; PeersAddress must not panic in between.
		system := sys.(*actorSystem)
		system.clusterEnabled.Store(true)

		require.NotPanics(t, func() {
			require.Empty(t, sys.PeersAddress())
		})
	})

	t.Run("With happy path Register", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// register the actor
		err = sys.Register(ctx, &MockExchanger{})
		require.NoError(t, err)

		err = sys.Stop(ctx)
		require.NoError(t, err)
	})
	t.Run("With Register when actor system not started", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
		)
		// assert there are no error
		require.NoError(t, err)

		// register the actor
		err = sys.Register(ctx, &MockExchanger{})
		require.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrActorSystemNotStarted)

		err = sys.Stop(ctx)
		require.Error(t, err)
	})
	t.Run("With happy path Deregister", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// register the actor
		err = sys.Register(ctx, &MockExchanger{})
		require.NoError(t, err)

		err = sys.Deregister(ctx, &MockExchanger{})
		require.NoError(t, err)

		t.Cleanup(
			func() {
				err = sys.Stop(ctx)
				assert.NoError(t, err)
			},
		)
	})
	t.Run("With Deregister when actor system not started", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
		)
		// assert there are no error
		require.NoError(t, err)

		err = sys.Deregister(ctx, &MockExchanger{})
		require.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrActorSystemNotStarted)

		t.Cleanup(
			func() {
				err = sys.Stop(ctx)
				assert.Error(t, err)
			},
		)
	})
	t.Run("With RemoteSpawn with clustering enabled", func(t *testing.T) {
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
		provider := new(mocksdiscovery.Provider)
		newActorSystem, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
			WithCluster(
				NewClusterConfig().
					WithKinds(new(MockExchanger)).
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

		remoting := remoteclient.NewClient()
		// create an actor
		actorName := "actorID"
		// fetching the address of the that actor should return nil address
		addr, err := remoting.RemoteLookup(ctx, host, remotingPort, actorName)
		require.NoError(t, err)
		require.True(t, addr.Equals(address.NoSender()))

		// spawn the remote actor
		request := &remote.SpawnRequest{
			Name:        actorName,
			Kind:        "actor.mockexchanger",
			Singleton:   nil,
			Relocatable: true,
		}
		_, err = remoting.RemoteSpawn(ctx, host, remotingPort, request)
		require.NoError(t, err)

		// re-fetching the address of the actor should return not nil address after start
		addr, err = remoting.RemoteLookup(ctx, host, remotingPort, actorName)
		require.NoError(t, err)
		require.NotNil(t, addr)

		// send the message to exchanger actor one using remote messaging
		from := address.NoSender()
		actual, err := remoting.RemoteAsk(ctx, from, addr, new(testpb.TestReply), 20*time.Second)

		require.NoError(t, err)
		require.NotNil(t, actual)
		reply, ok := actual.(*testpb.Reply)
		require.True(t, ok)
		expected := new(testpb.Reply)
		assert.True(t, proto.Equal(expected, reply))

		t.Cleanup(
			func() {
				err = newActorSystem.Stop(ctx)
				assert.NoError(t, err)
			},
		)
	})

	t.Run("With CoordinatedShutdown with ShouldFail strategy", func(t *testing.T) {
		ctx := context.TODO()
		executionCount := atomic.NewInt32(0)
		// don't do this in production code, this is just for testing
		strategy := -1

		sys, _ := NewActorSystem("testSys",
			WithCoordinatedShutdown(
				&MockShutdownHook{executionCount: executionCount, strategy: ShouldFail},
				&MockShutdownHook{executionCount: executionCount, strategy: RecoveryStrategy(strategy)},
			),
			WithLogger(log.DiscardLogger))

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
		require.Error(t, err)
		require.EqualValues(t, 1, executionCount.Load())
	})
	t.Run("With CoordinatedShutdown with ShouldSkip strategy", func(t *testing.T) {
		ctx := context.TODO()
		executionCount := atomic.NewInt32(0)
		// don't do this in production code, this is just for testing
		strategy := -1

		sys, _ := NewActorSystem("testSys",
			WithCoordinatedShutdown(
				&MockShutdownHook{executionCount: executionCount, strategy: ShouldSkip},
				&MockShutdownHook{executionCount: executionCount, strategy: RecoveryStrategy(strategy)},
			),
			WithLogger(log.DiscardLogger))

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
		require.Error(t, err)
		require.EqualValues(t, 2, executionCount.Load())
	})
	t.Run("With CoordinatedShutdown with ShouldRetryAndFail strategy", func(t *testing.T) {
		ctx := context.TODO()
		executionCount := atomic.NewInt32(0)
		// don't do this in production code, this is just for testing
		strategy := -1

		sys, _ := NewActorSystem("testSys",
			WithCoordinatedShutdown(
				&MockShutdownHook{executionCount: executionCount, strategy: ShouldRetryAndFail, maxRetries: 2},
				&MockShutdownHook{executionCount: executionCount, strategy: RecoveryStrategy(strategy)},
			),
			WithLogger(log.DiscardLogger))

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
		require.Error(t, err)
		require.EqualValues(t, 3, executionCount.Load())
	})
	t.Run("With CoordinatedShutdown with ShouldRetryAndSkip strategy", func(t *testing.T) {
		ctx := context.TODO()
		executionCount := atomic.NewInt32(0)
		// don't do this in production code, this is just for testing
		strategy := -1

		sys, _ := NewActorSystem("testSys",
			WithCoordinatedShutdown(
				&MockShutdownHook{executionCount: executionCount, strategy: ShouldRetryAndSkip, maxRetries: 2},
				&MockShutdownHook{executionCount: executionCount, strategy: RecoveryStrategy(strategy)},
			),
			WithLogger(log.DiscardLogger))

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
		require.Error(t, err)
		require.EqualValues(t, 4, executionCount.Load())
	})
	t.Run("With CoordinatedShutdown with panic handling", func(t *testing.T) {
		ctx := context.TODO()
		executionCount := atomic.NewInt32(0)
		// don't do this in production code, this is just for testing
		strategy := -1

		sys, _ := NewActorSystem("testSys",
			WithCoordinatedShutdown(
				&MockPanickingShutdownHook{executionCount: executionCount},
				&MockShutdownHook{executionCount: executionCount, strategy: RecoveryStrategy(strategy)},
			),
			WithLogger(log.DiscardLogger))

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
		require.Error(t, err)
		require.EqualValues(t, 1, executionCount.Load())
	})
	t.Run("With CoordinatedShutdown with panic handling: case 1", func(t *testing.T) {
		ctx := context.TODO()
		executionCount := atomic.NewInt32(0)
		// don't do this in production code, this is just for testing
		strategy := -1

		sys, _ := NewActorSystem("testSys",
			WithCoordinatedShutdown(
				&MockPanickingShutdownHook{executionCount: executionCount, testCase: "case1"},
				&MockShutdownHook{executionCount: executionCount, strategy: RecoveryStrategy(strategy)},
			),
			WithLogger(log.DiscardLogger))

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
		require.Error(t, err)
		require.ErrorContains(t, err, "case1 panic error")
		require.EqualValues(t, 1, executionCount.Load())
	})
	t.Run("With CoordinatedShutdown with panic handling: case 2", func(t *testing.T) {
		ctx := context.TODO()
		executionCount := atomic.NewInt32(0)
		// don't do this in production code, this is just for testing
		strategy := -1

		sys, _ := NewActorSystem("testSys",
			WithCoordinatedShutdown(
				&MockPanickingShutdownHook{executionCount: executionCount, testCase: "case2"},
				&MockShutdownHook{executionCount: executionCount, strategy: RecoveryStrategy(strategy)},
			),
			WithLogger(log.DiscardLogger))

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
		require.Error(t, err)
		require.ErrorContains(t, err, "case2 panic error")
		require.EqualValues(t, 1, executionCount.Load())
	})
	t.Run("With CoordinatedShutdown failure without recovery", func(t *testing.T) {
		ctx := context.TODO()
		executionCount := atomic.NewInt32(0)
		// don't do this in production code, this is just for testing
		strategy := -1

		sys, _ := NewActorSystem("testSys",
			WithCoordinatedShutdown(
				&MockShutdownHookWithoutRecovery{executionCount: executionCount},
				&MockShutdownHook{executionCount: executionCount, strategy: RecoveryStrategy(strategy)},
			),
			WithLogger(log.DiscardLogger))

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
		require.Error(t, err)
		require.ErrorContains(t, err, "mock shutdown hook without recovery")
		require.EqualValues(t, 1, executionCount.Load())
	})
	t.Run("With CoordinatedShutdown", func(t *testing.T) {
		ctx := context.TODO()
		counter := atomic.NewInt32(0)

		// don't do this in production code, this is just for testing
		strategy := -1
		sys, _ := NewActorSystem("testSys",
			WithCoordinatedShutdown(
				&MockShutdownHook{executionCount: counter, strategy: RecoveryStrategy(strategy)},
				&MockShutdownHook{executionCount: counter, strategy: RecoveryStrategy(strategy)}),
			WithLogger(log.DiscardLogger))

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
		require.NoError(t, err)

		pause.For(time.Second)

		assert.Zero(t, sys.Uptime())
		require.EqualValues(t, 2, counter.Load())
	})
	t.Run("With Actors", func(t *testing.T) {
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

		// create and start system cluster
		node3, sd3 := startNATsSystem(t, srv.Addr().String())
		require.NotNil(t, node3)
		require.NotNil(t, sd3)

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

		actors, err := node3.Actors(ctx, time.Second)
		require.NoError(t, err)
		require.Len(t, actors, 1)

		actors, err = node1.Actors(ctx, time.Second)
		require.NoError(t, err)
		require.Len(t, actors, 1)

		// free resource
		require.NoError(t, node2.Stop(ctx))
		require.NoError(t, node1.Stop(ctx))
		require.NoError(t, node3.Stop(ctx))
		require.NoError(t, sd1.Close())
		require.NoError(t, sd2.Close())
		require.NoError(t, sd3.Close())
		// shutdown the nats server gracefully
		srv.Shutdown()
	})
	t.Run("Actors returns error when cluster scan fails", func(t *testing.T) {
		ctx := context.TODO()
		clusterMock := new(mockscluster.Cluster)
		system := newReplicationSystem(clusterMock)

		system.locker.Lock()
		system.actors = newTree()
		system.locker.Unlock()

		clusterMock.EXPECT().Actors(mock.Anything, mock.Anything).Return(nil, assert.AnError)
		t.Cleanup(func() { clusterMock.AssertExpectations(t) })

		pids, err := system.Actors(ctx, time.Second)
		require.Error(t, err)
		assert.ErrorIs(t, err, assert.AnError)
		require.Nil(t, pids)
	})
	t.Run("With invalid remote config address", func(t *testing.T) {
		remotingPort := dynaport.Get(1)[0]

		logger := log.DiscardLogger
		host := "256.256.256.256"

		newActorSystem, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort, remote.WithWriteTimeout(-1))),
		)
		require.Error(t, err)
		require.Nil(t, newActorSystem)
	})
	t.Run("With invalid cluster config", func(t *testing.T) {
		logger := log.DiscardLogger
		host := "127.0.0.1"

		// mock the discovery provider
		provider := new(mocksdiscovery.Provider)
		newActorSystem, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, 2222)),
			WithCluster(
				NewClusterConfig().
					WithKinds(new(MockActor)).
					WithPartitionCount(0).
					WithReplicaCount(1).
					WithPeersPort(-1).
					WithMinimumPeersQuorum(1).
					WithDiscoveryPort(-1).
					WithDiscovery(provider)),
		)
		require.Error(t, err)
		require.Nil(t, newActorSystem)
	})
	t.Run("With invalid TLS config", func(t *testing.T) {
		logger := log.DiscardLogger
		host := "127.0.0.1"

		newActorSystem, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, 2222, remote.WithTLS(&gtls.Info{
				ClientConfig: &tls.Config{InsecureSkipVerify: true}, // nolint
				ServerConfig: nil,
			}))),
		)
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrInvalidTLSConfiguration)
		require.Nil(t, newActorSystem)
	})
	t.Run("With invalid TLS config set with the deprecated option", func(t *testing.T) {
		logger := log.DiscardLogger
		host := "127.0.0.1"

		newActorSystem, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, 2222)),
			WithTLS(&gtls.Info{ //nolint:staticcheck
				ClientConfig: &tls.Config{InsecureSkipVerify: true}, // nolint
				ServerConfig: nil,
			}),
		)
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrInvalidTLSConfiguration)
		require.Nil(t, newActorSystem)
	})
	t.Run("With TLS config ignored when remoting is disabled", func(t *testing.T) {
		logger := log.DiscardLogger

		newActorSystem, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithTLS(&gtls.Info{ //nolint:staticcheck
				ClientConfig: &tls.Config{InsecureSkipVerify: true}, // nolint
				ServerConfig: nil,
			}),
		)
		require.NoError(t, err)
		require.NotNil(t, newActorSystem)
	})
	t.Run("With cluster config partition hasher taking precedence over the deprecated option", func(t *testing.T) {
		logger := log.DiscardLogger
		host := "127.0.0.1"

		provider := new(mocksdiscovery.Provider)
		clusterHasher := hash.DefaultHasher()
		deprecatedHasher := hash.DefaultHasher()

		newActorSystem, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, 2222)),
			WithCluster(
				NewClusterConfig().
					WithKinds(new(MockActor)).
					WithPartitionHasher(clusterHasher).
					WithDiscoveryPort(3220).
					WithPeersPort(3222).
					WithDiscovery(provider)),
			WithPartitionHasher(deprecatedHasher), //nolint:staticcheck
		)
		require.NoError(t, err)
		require.NotNil(t, newActorSystem)
		require.Same(t, clusterHasher, newActorSystem.(*actorSystem).partitionHasher)
	})
	t.Run("With deprecated partition hasher option winning over the cluster config default", func(t *testing.T) {
		logger := log.DiscardLogger
		host := "127.0.0.1"

		provider := new(mocksdiscovery.Provider)
		deprecatedHasher := hash.DefaultHasher()

		newActorSystem, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, 2222)),
			WithCluster(
				NewClusterConfig().
					WithKinds(new(MockActor)).
					WithDiscoveryPort(3220).
					WithPeersPort(3222).
					WithDiscovery(provider)),
			WithPartitionHasher(deprecatedHasher), //nolint:staticcheck
		)
		require.NoError(t, err)
		require.NotNil(t, newActorSystem)
		require.Same(t, deprecatedHasher, newActorSystem.(*actorSystem).partitionHasher)
	})
	t.Run("With remote config TLS taking precedence over the deprecated option", func(t *testing.T) {
		logger := log.DiscardLogger
		host := "127.0.0.1"

		remoteInfo := &gtls.Info{
			ClientConfig: &tls.Config{InsecureSkipVerify: true}, // nolint
			ServerConfig: &tls.Config{MinVersion: tls.VersionTLS13},
		}

		deprecatedInfo := &gtls.Info{
			ClientConfig: &tls.Config{InsecureSkipVerify: true}, // nolint
			ServerConfig: &tls.Config{MinVersion: tls.VersionTLS13},
		}

		newActorSystem, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, 2222, remote.WithTLS(remoteInfo))),
			WithTLS(deprecatedInfo), //nolint:staticcheck
		)
		require.NoError(t, err)
		require.NotNil(t, newActorSystem)
		require.Same(t, remoteInfo, newActorSystem.(*actorSystem).tlsInfo)
	})
	t.Run("With Metric", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := sys.Start(ctx)
		assert.NoError(t, err)

		// wait for complete start
		pause.For(time.Second)

		// create a deadletter subscriber
		consumer, err := sys.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, consumer)

		// create the black hole actor
		actor := &MockUnhandledActor{}
		actorRef, err := sys.Spawn(ctx, "unhandledQA", actor)
		assert.NoError(t, err)
		assert.NotNil(t, actorRef)

		// wait a while
		pause.For(time.Second)

		// every message sent to the actor will result in deadletter
		for range 5 {
			require.NoError(t, Tell(ctx, actorRef, new(testpb.TestSend)))
		}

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

		require.Len(t, items, 5)

		// unsubscribe the consumer
		err = sys.Unsubscribe(consumer)
		require.NoError(t, err)

		metric := sys.Metric(ctx)
		require.NotNil(t, metric)
		require.EqualValues(t, 1, metric.ActorsCount())
		require.EqualValues(t, 5, metric.DeadlettersCount())
		require.NotZero(t, metric.Uptime())
		require.NotZero(t, metric.MemorySize())
		require.NotZero(t, metric.MemoryUsed())
		require.NotZero(t, metric.MemoryAvailable())

		err = sys.Stop(ctx)
		assert.NoError(t, err)
	})

	t.Run("With Extension", func(t *testing.T) {
		ext := new(MockExtension)
		actorSystem, err := NewActorSystem("testSys", WithExtensions(ext))
		require.NoError(t, err)
		require.NotNil(t, actorSystem)
		extensions := actorSystem.Extensions()
		require.NotNil(t, extensions)
		require.Len(t, extensions, 1)
		extension := actorSystem.Extension(ext.ID())
		require.NotNil(t, extension)
		require.True(t, reflect.DeepEqual(extension, ext))
	})
	t.Run("With invalid Extension ID length", func(t *testing.T) {
		ext := mocksextension.NewExtension(t)
		ext.EXPECT().ID().Return(strings.Repeat("a", 300))
		actorSystem, err := NewActorSystem("testSys", WithExtensions(ext))
		require.Error(t, err)
		require.Nil(t, actorSystem)
	})
	t.Run("With invalid Extension ID", func(t *testing.T) {
		ext := mocksextension.NewExtension(t)
		ext.EXPECT().ID().Return("$omeN@me")
		actorSystem, err := NewActorSystem("testSys", WithExtensions(ext))
		require.Error(t, err)
		require.Nil(t, actorSystem)
	})
	t.Run("With Inject when actor system not started", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
		)
		// assert there are no error
		require.NoError(t, err)

		// register the actor
		err = sys.Inject(mocksextension.NewDependency(t))
		require.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrActorSystemNotStarted)

		err = sys.Stop(ctx)
		require.Error(t, err)
	})
	t.Run("With happy path Inject", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// register the actor
		err = sys.Inject(mocksextension.NewDependency(t))
		require.NoError(t, err)

		err = sys.Stop(ctx)
		require.NoError(t, err)
	})
	t.Run("With ActorOf failure when it is a reserved name", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		name := "GoAktXYZ"
		pid, err := sys.ActorOf(ctx, name)
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrActorNotFound)
		require.Nil(t, pid)

		err = sys.Stop(ctx)
		require.NoError(t, err)
	})
	t.Run("With Kill failure when it is a reserved name", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		name := "GoAktXYZ"
		err = sys.Kill(ctx, name)
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrActorNotFound)

		err = sys.Stop(ctx)
		require.NoError(t, err)
	})
	t.Run("With ReSpawn failure when it is a reserved name", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		name := "GoAktXYZ"
		pid, err := sys.ReSpawn(ctx, name)
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrActorNotFound)
		require.Nil(t, pid)

		err = sys.Stop(ctx)
		require.NoError(t, err)
	})
	t.Run("With ActorOf failure when it is a reserved name", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		name := "GoAktXYZ"
		pid, err := sys.ActorOf(ctx, name)
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrActorNotFound)
		require.Nil(t, pid)

		err = sys.Stop(ctx)
		require.NoError(t, err)
	})
	t.Run("With LRU eviction policy with threshold kept rather than percentage", func(t *testing.T) {
		ctx := context.TODO()
		strategy, _ := NewEvictionStrategy(7, LRU, 10)
		actorSystem, _ := NewActorSystem("testSys",
			WithLogger(log.DiscardLogger),
			WithEvictionStrategy(strategy, time.Second))

		require.NoError(t, actorSystem.Start(ctx))

		// this is to make sure the actor system is started properly in the test
		pause.For(time.Second)

		// let us create some actors
		for i := range 10 {
			actorName := fmt.Sprintf("actor-%d", i)
			_, err := actorSystem.Spawn(ctx, actorName, NewMockActor(), WithLongLived())
			require.NoError(t, err)
		}

		// let us send a message to the last actor
		actorName := "actor-3"
		pid, err := actorSystem.ActorOf(ctx, actorName)
		require.NoError(t, err)
		require.NotNil(t, pid)
		err = Tell(ctx, pid, new(testpb.TestSend))
		require.NoError(t, err)

		// the eviction loop ticks every second and shuts the evicted actors down
		// one by one, so wait for the count instead of racing the tick
		require.Eventually(t, func() bool { return actorSystem.NumActors() == 7 }, 5*time.Second, 50*time.Millisecond)
		require.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With LRU eviction policy with percentage based eviction", func(t *testing.T) {
		ctx := context.TODO()
		strategy, _ := NewEvictionStrategy(7, LRU, 50)
		actorSystem, _ := NewActorSystem("testSys",
			WithLogger(log.DiscardLogger),
			WithEvictionStrategy(strategy, time.Second))

		require.NoError(t, actorSystem.Start(ctx))

		// this is to make sure the actor system is started properly in the test
		pause.For(time.Second)

		// let us create some actors
		for i := range 10 {
			actorName := fmt.Sprintf("actor-%d", i)
			_, err := actorSystem.Spawn(ctx, actorName, NewMockActor(), WithLongLived())
			require.NoError(t, err)
		}

		// let us send a message to the last actor
		actorName := "actor-3"
		pid, err := actorSystem.ActorOf(ctx, actorName)
		require.NoError(t, err)
		require.NotNil(t, pid)
		err = Tell(ctx, pid, new(testpb.TestSend))
		require.NoError(t, err)

		// the eviction loop ticks every second and shuts the evicted actors down
		// one by one, so wait for the count instead of racing the tick
		require.Eventually(t, func() bool { return actorSystem.NumActors() == 5 }, 5*time.Second, 50*time.Millisecond)
		require.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With LFU eviction policy with threshold met", func(t *testing.T) {
		ctx := context.TODO()
		strategy, _ := NewEvictionStrategy(7, LFU, 10)
		actorSystem, _ := NewActorSystem("testSys",
			WithLogger(log.DiscardLogger),
			WithEvictionStrategy(strategy, time.Second))

		require.NoError(t, actorSystem.Start(ctx))

		// this is to make sure the actor system is started properly in the test
		pause.For(time.Second)

		// let us create some actors
		for i := range 10 {
			actorName := fmt.Sprintf("actor-%d", i)
			_, err := actorSystem.Spawn(ctx, actorName, NewMockActor(), WithLongLived())
			require.NoError(t, err)
		}

		// let us send a message to the last actor
		actorName := "actor-3"
		pid, err := actorSystem.ActorOf(ctx, actorName)
		require.NoError(t, err)
		require.NotNil(t, pid)
		err = Tell(ctx, pid, new(testpb.TestSend))
		require.NoError(t, err)

		// the eviction loop ticks every second and shuts the evicted actors down
		// one by one, so wait for the count instead of racing the tick
		require.Eventually(t, func() bool { return actorSystem.NumActors() == 7 }, 5*time.Second, 50*time.Millisecond)

		require.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With LFU eviction policy with percentage-based eviction", func(t *testing.T) {
		ctx := context.TODO()
		strategy, _ := NewEvictionStrategy(7, LFU, 50)
		actorSystem, _ := NewActorSystem("testSys",
			WithLogger(log.DiscardLogger),
			WithEvictionStrategy(strategy, time.Second))

		require.NoError(t, actorSystem.Start(ctx))

		// this is to make sure the actor system is started properly in the test
		pause.For(time.Second)

		// let us create some actors
		for i := range 10 {
			actorName := fmt.Sprintf("actor-%d", i)
			_, err := actorSystem.Spawn(ctx, actorName, NewMockActor(), WithLongLived())
			require.NoError(t, err)
		}

		// let us send a message to the last actor
		actorName := "actor-3"
		pid, err := actorSystem.ActorOf(ctx, actorName)
		require.NoError(t, err)
		require.NotNil(t, pid)
		err = Tell(ctx, pid, new(testpb.TestSend))
		require.NoError(t, err)

		// the eviction loop ticks every second and shuts the evicted actors down
		// one by one, so wait for the count instead of racing the tick
		require.Eventually(t, func() bool { return actorSystem.NumActors() == 5 }, 5*time.Second, 50*time.Millisecond)

		require.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With MRU eviction policy with percentage-based eviction", func(t *testing.T) {
		ctx := context.TODO()
		strategy, _ := NewEvictionStrategy(7, MRU, 50)
		actorSystem, _ := NewActorSystem("testSys",
			WithLogger(log.DiscardLogger),
			WithEvictionStrategy(strategy, time.Second))

		require.NoError(t, actorSystem.Start(ctx))

		// this is to make sure the actor system is started properly in the test
		pause.For(2 * time.Second)

		// let us create some actors
		for i := range 10 {
			actorName := fmt.Sprintf("actor-%d", i)
			_, err := actorSystem.Spawn(ctx, actorName, NewMockActor(), WithLongLived())
			require.NoError(t, err)
		}

		// let us send a message to the last actor
		actorName := "actor-3"
		pid, err := actorSystem.ActorOf(ctx, actorName)
		require.NoError(t, err)
		require.NotNil(t, pid)
		err = Tell(ctx, pid, new(testpb.TestSend))
		require.NoError(t, err)

		// the eviction loop ticks every second and shuts the evicted actors down
		// one by one, so wait for the count instead of racing the tick
		require.Eventually(t, func() bool { return actorSystem.NumActors() == 5 }, 5*time.Second, 50*time.Millisecond)

		require.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With ActorExists when system not started", func(t *testing.T) {
		ctx := context.TODO()
		sys, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		exists, err := sys.ActorExists(ctx, "")
		require.Error(t, err)
		require.ErrorIs(t, err, gerrors.ErrActorSystemNotStarted)
		require.False(t, exists)
	})
	t.Run("With ActorExists when actor is stopping", func(t *testing.T) {
		ctx := context.TODO()
		actorSystem, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		err = actorSystem.Start(ctx)
		require.NoError(t, err)

		// pause for some time. This is an abitrary wait to ensure the actor system is started
		pause.For(300 * time.Millisecond)
		actorName := "test"
		actor := NewMockActor()
		pid, err := actorSystem.Spawn(ctx, actorName, actor, WithLongLived())
		require.NoError(t, err)
		require.NotNil(t, pid)

		exists, err := actorSystem.ActorExists(ctx, actorName)
		require.NoError(t, err)
		require.True(t, exists)

		// let us fake the actor stopping
		pid.setState(stoppingState, true)

		exists, err = actorSystem.ActorExists(ctx, actorName)
		require.NoError(t, err)
		require.False(t, exists)

		// reset the stopping flag
		pid.setState(stoppingState, false)

		require.NoError(t, actorSystem.Stop(ctx))
	})
}

func TestRemoteContextPropagation(t *testing.T) {
	t.Run("RemoteAsk extracts context values", func(t *testing.T) {
		ctxKey := remoteTestCtxKey{}
		headerKey := "x-goakt-propagated"
		headerVal := "inbound-ask"
		ctx := context.Background()

		sys, err := NewActorSystem(
			"ctx-extract-ask",
			WithLogger(log.DiscardLogger),
			WithRemote(remote.NewConfig("127.0.0.1", dynaport.Get(1)[0],
				remote.WithContextPropagator(&MockHeaderPropagator{headerKey: headerKey, ctxKey: ctxKey}))),
		)
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))
		pause.For(200 * time.Millisecond)
		t.Cleanup(func() { assert.NoError(t, sys.Stop(ctx)) })

		actor := &MockContextEchoActor{key: ctxKey}
		actorName := "context-ask"
		pid, err := sys.Spawn(ctx, actorName, actor)
		require.NoError(t, err)
		require.NotNil(t, pid)

		rem := remoteclient.NewClient(remoteclient.WithClientContextPropagator(&MockHeaderPropagator{headerKey: headerKey, ctxKey: ctxKey}))
		t.Cleanup(rem.Close)

		addr, err := rem.RemoteLookup(ctx, sys.Host(), int(sys.Port()), actorName)
		require.NoError(t, err)

		requestCtx := context.WithValue(context.Background(), ctxKey, headerVal)
		actual, err := rem.RemoteAsk(requestCtx, address.NoSender(), addr, new(testpb.TestReply), time.Second)
		require.NoError(t, err)
		require.NotNil(t, actual)
		reply, ok := actual.(*testpb.Reply)
		require.True(t, ok)

		require.Equal(t, headerVal, reply.GetContent())
		require.Equal(t, headerVal, actor.Seen())
	})

	t.Run("RemoteTell extracts context values", func(t *testing.T) {
		ctxKey := remoteTestCtxKey{}
		headerKey := "x-goakt-propagated"
		headerVal := "inbound-tell"
		ctx := context.Background()

		sys, err := NewActorSystem(
			"ctx-extract-tell",
			WithLogger(log.DiscardLogger),
			WithRemote(remote.NewConfig("127.0.0.1", dynaport.Get(1)[0],
				remote.WithContextPropagator(&MockHeaderPropagator{headerKey: headerKey, ctxKey: ctxKey}))),
		)
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))
		pause.For(200 * time.Millisecond)
		t.Cleanup(func() { assert.NoError(t, sys.Stop(ctx)) })

		actor := &MockContextEchoActor{key: ctxKey}
		actorName := "context-tell"
		pid, err := sys.Spawn(ctx, actorName, actor)
		require.NoError(t, err)
		require.NotNil(t, pid)

		rem := remoteclient.NewClient(remoteclient.WithClientContextPropagator(&MockHeaderPropagator{headerKey: headerKey, ctxKey: ctxKey}))
		t.Cleanup(rem.Close)

		addr, err := rem.RemoteLookup(ctx, sys.Host(), int(sys.Port()), actorName)
		require.NoError(t, err)

		tellCtx := context.WithValue(context.Background(), ctxKey, headerVal)
		require.NoError(t, rem.RemoteTell(tellCtx, address.NoSender(), addr, new(testpb.TestSend)))

		require.Eventually(t, func() bool {
			return actor.Seen() == headerVal
		}, time.Second, 10*time.Millisecond)
	})

	t.Run("RemoteTell coalesced path propagates per-call context", func(t *testing.T) {
		// Uses the coalesced send path to prove per-message propagation
		// survives batching: a single ctx value is set before each send, the
		// value differs per send, and the receiver must observe the correct
		// value for each message.
		ctxKey := remoteTestCtxKey{}
		headerKey := "x-goakt-propagated"
		ctx := context.Background()

		sys, err := NewActorSystem(
			"ctx-extract-tell-coalesced",
			WithLogger(log.DiscardLogger),
			WithRemote(remote.NewConfig("127.0.0.1", dynaport.Get(1)[0],
				remote.WithContextPropagator(&MockHeaderPropagator{headerKey: headerKey, ctxKey: ctxKey}))),
		)
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))
		pause.For(200 * time.Millisecond)
		t.Cleanup(func() { assert.NoError(t, sys.Stop(ctx)) })

		recorder := &MockContextRecordingActor{key: ctxKey}
		actorName := "context-tell-coalesced"
		pid, err := sys.Spawn(ctx, actorName, recorder)
		require.NoError(t, err)
		require.NotNil(t, pid)

		rem := remoteclient.NewClient(
			remoteclient.WithClientContextPropagator(&MockHeaderPropagator{headerKey: headerKey, ctxKey: ctxKey}),
			// Large batch + long flush so every send enters the same batch.
			remoteclient.WithSendCoalescing(64),
		)
		t.Cleanup(rem.Close)

		addr, err := rem.RemoteLookup(ctx, sys.Host(), int(sys.Port()), actorName)
		require.NoError(t, err)

		expected := []string{"alpha", "beta", "gamma", "delta", "epsilon"}
		for _, v := range expected {
			callCtx := context.WithValue(context.Background(), ctxKey, v)
			require.NoError(t, rem.RemoteTell(callCtx, address.NoSender(), addr, new(testpb.TestSend)))
		}

		require.Eventually(t, func() bool { return recorder.Count() == len(expected) }, 2*time.Second, 10*time.Millisecond)
		got := recorder.Seen()
		assert.ElementsMatch(t, expected, got,
			"every coalesced message must carry the context value present at its enqueue time")
	})
}

func TestRemotingRecover(t *testing.T) {
	t.Run("With remoting panic recovery returns an error", func(t *testing.T) {
		ctx := context.Background()
		host := "127.0.0.1"
		remotingPort := dynaport.Get(1)[0]

		sys, err := NewActorSystem(
			"remoting-recover",
			WithLogger(log.DiscardLogger),
			WithRemote(remote.NewConfig(host, remotingPort, remote.WithContextPropagator(&MockPanickingContextPropagator{}))),
		)
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))
		pause.For(200 * time.Millisecond)
		t.Cleanup(func() { assert.NoError(t, sys.Stop(ctx)) })

		remoting := remoteclient.NewClient()
		t.Cleanup(remoting.Close)

		// A context deadline forces propagation metadata onto the wire; a
		// bare context would skip metadata entirely and the server would
		// never invoke the panicking propagator.
		callCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()

		to := address.New("receiver", "remote-sys", host, remotingPort)
		// Use Ask: duplex fire-and-forget Tell returns after enqueue and cannot
		// surface a later handler panic. Ask receives the request-scoped ERROR.
		_, err = remoting.RemoteAsk(callCtx, address.NoSender(), to, new(testpb.TestReply), time.Second)
		require.Error(t, err)
	})
}

func TestRemotingLookup(t *testing.T) {
	t.Run("When remoting is not enabled", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "0.0.0.0"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		// let us disable remoting
		actorsSystem := sys.(*actorSystem)
		actorsSystem.remotingEnabled.Store(false)
		remoting := remoteclient.NewClient()
		// create a test actor
		actorName := "test"
		// get the address of the actor
		addr, err := remoting.RemoteLookup(ctx, sys.Host(), int(sys.Port()), actorName)
		require.Error(t, err)
		require.Nil(t, addr)

		t.Cleanup(
			func() {
				assert.NoError(t, sys.Stop(ctx))
			},
		)
	})
	t.Run("With mismatched remote address", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "127.0.0.1"

		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		require.NoError(t, err)

		require.NoError(t, sys.Start(ctx))
		pause.For(time.Second)

		// Put the mismatch in the request body; do not mutate remoteHostPort
		// while remoting workers may read it.
		as := sys.(*actorSystem)
		resp, err := as.remoteLookupHandler(ctx, nullConn, internalpb.RemoteLookupRequest_builder{
			Host: "10.0.0.1",
			Port: int32(as.Port()),
			Name: "test",
		}.Build())
		require.NoError(t, err)
		requireProtoError(t, resp, internalpb.Code_CODE_INVALID_ARGUMENT)
		assert.Contains(t, resp.(*internalpb.Error).GetMessage(), gerrors.ErrInvalidHost.Error())

		t.Cleanup(func() { assert.NoError(t, sys.Stop(ctx)) })
	})
	t.Run("When TLS enabled", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// load the TLS test fixtures
		info, err := tlstest.Load("../test/data/certs")
		require.NoError(t, err)

		serverConfig := info.ServerConfig
		clientConfig := info.ClientConfig
		serverConfig.NextProtos = []string{"h2", "http/1.1"}
		clientConfig.NextProtos = []string{"h2", "http/1.1"}

		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "127.0.0.1"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort, remote.WithTLS(&gtls.Info{
				ClientConfig: clientConfig,
				ServerConfig: serverConfig,
			}))),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		// let us disable remoting
		actorsSystem := sys.(*actorSystem)
		actorsSystem.remotingEnabled.Store(false)
		remoting := remoteclient.NewClient(remoteclient.WithClientTLS(clientConfig))
		// create a test actor
		actorName := "test"
		// get the address of the actor
		addr, err := remoting.RemoteLookup(ctx, sys.Host(), int(sys.Port()), actorName)
		require.Error(t, err)
		require.Nil(t, addr)

		t.Cleanup(
			func() {
				assert.NoError(t, sys.Stop(ctx))
			},
		)
	})
}

func TestRemotingReSpawn(t *testing.T) {
	t.Run("When remoting is not enabled", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "0.0.0.0"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		// let us disable remoting
		actorsSystem := sys.(*actorSystem)
		actorsSystem.remotingEnabled.Store(false)
		remoting := remoteclient.NewClient()
		// create a test actor
		actorName := "test"
		// get the address of the actor
		_, err = remoting.RemoteReSpawn(ctx, sys.Host(), int(sys.Port()), actorName)
		require.Error(t, err)

		remoting.Close()
		t.Cleanup(
			func() {
				assert.NoError(t, sys.Stop(ctx))
			},
		)
	})
	t.Run("With mismatched remote address", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "127.0.0.1"

		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		require.NoError(t, err)

		require.NoError(t, sys.Start(ctx))
		pause.For(time.Second)

		// Put the mismatch in the request body; do not mutate remoteHostPort
		// while remoting workers may read it.
		as := sys.(*actorSystem)
		resp, err := as.remoteReSpawnHandler(ctx, nullConn, internalpb.RemoteReSpawnRequest_builder{
			Host: "10.0.0.1",
			Port: int32(as.Port()),
			Name: "test",
		}.Build())
		require.NoError(t, err)
		requireProtoError(t, resp, internalpb.Code_CODE_INVALID_ARGUMENT)
		assert.Contains(t, resp.(*internalpb.Error).GetMessage(), gerrors.ErrInvalidHost.Error())

		t.Cleanup(func() { assert.NoError(t, sys.Stop(ctx)) })
	})
	t.Run("When remoting is enabled", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "0.0.0.0"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		// create a test actor
		actorName := "test"
		actor := NewMockActor()
		actorRef, err := sys.Spawn(ctx, actorName, actor)
		require.NoError(t, err)
		assert.NotNil(t, actorRef)

		// assert the actor restart count
		pid := actorRef
		assert.Zero(t, pid.restartCount.Load())
		remoting := remoteclient.NewClient()
		// get the address of the actor
		_, err = remoting.RemoteReSpawn(ctx, sys.Host(), int(sys.Port()), actorName)
		require.NoError(t, err)

		assert.EqualValues(t, 1, pid.restartCount.Load())

		// stop the actor after some time
		pause.For(time.Second)

		remoting.Close()
		err = sys.Stop(ctx)
		assert.NoError(t, err)
	})
	t.Run("When restart fails", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger
		ports := dynaport.Get(1)
		remotingPort := ports[0]
		host := "127.0.0.1"

		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		require.NoError(t, err)

		require.NoError(t, sys.Start(ctx))
		pause.For(time.Second)

		actorName := uuid.NewString()
		actorRef, err := sys.Spawn(ctx, actorName, NewMockRestartFailingActor())
		require.NoError(t, err)
		require.NotNil(t, actorRef)

		remoting := remoteclient.NewClient()
		t.Cleanup(remoting.Close)

		_, err = remoting.RemoteReSpawn(ctx, sys.Host(), int(sys.Port()), actorName)
		require.Error(t, err)
		assert.ErrorContains(t, err, "failed to restart actor")
		assert.Zero(t, actorRef.RestartCount())

		pause.For(time.Second)

		t.Cleanup(func() { assert.NoError(t, sys.Stop(ctx)) })
	})
	t.Run("When TLS enabled", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// load the TLS test fixtures
		info, err := tlstest.Load("../test/data/certs")
		require.NoError(t, err)

		serverConfig := info.ServerConfig
		clientConfig := info.ClientConfig
		serverConfig.NextProtos = []string{"h2", "http/1.1"}
		clientConfig.NextProtos = []string{"h2", "http/1.1"}

		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "127.0.0.1"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort, remote.WithTLS(&gtls.Info{
				ClientConfig: clientConfig,
				ServerConfig: serverConfig,
			}))),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		// let us disable remoting
		actorsSystem := sys.(*actorSystem)
		actorsSystem.remotingEnabled.Store(false)
		remoting := remoteclient.NewClient(remoteclient.WithClientTLS(clientConfig))
		// create a test actor
		actorName := "test"
		// get the address of the actor
		_, err = remoting.RemoteReSpawn(ctx, sys.Host(), int(sys.Port()), actorName)
		require.Error(t, err)

		remoting.Close()
		t.Cleanup(
			func() {
				assert.NoError(t, sys.Stop(ctx))
			},
		)
	})
	t.Run("When actor name is reserved", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "0.0.0.0"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		// create a test actor
		actorName := "GoAktXYZ"
		remoting := remoteclient.NewClient()
		// get the address of the actor
		_, err = remoting.RemoteReSpawn(ctx, sys.Host(), int(sys.Port()), actorName)
		require.Error(t, err)

		remoting.Close()
		err = sys.Stop(ctx)
		assert.NoError(t, err)
	})
	t.Run("When actor is not found returns no error", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "0.0.0.0"

		// create the actor system
		actorSystem, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = actorSystem.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		// RemoteReSpawn for a non-existent actor: server returns NOT_FOUND, client treats as no-op
		actorName := "actorName"
		remoting := remoteclient.NewClient()
		addr, err := remoting.RemoteReSpawn(ctx, actorSystem.Host(), int(actorSystem.Port()), actorName)
		require.NoError(t, err)
		require.Nil(t, addr) // no address when actor doesn't exist

		remoting.Close()
		err = actorSystem.Stop(ctx)
		assert.NoError(t, err)
	})
	t.Run("When Brotli compression", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "0.0.0.0"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort,
				remote.WithCompression(remote.BrotliCompression))),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		// create a test actor
		actorName := "test"
		actor := NewMockActor()
		actorRef, err := sys.Spawn(ctx, actorName, actor)
		require.NoError(t, err)
		assert.NotNil(t, actorRef)

		// assert the actor restart count
		pid := actorRef
		assert.Zero(t, pid.restartCount.Load())
		remoting := remoteclient.NewClient(remoteclient.WithClientCompression(remote.BrotliCompression))
		// get the address of the actor
		_, err = remoting.RemoteReSpawn(ctx, sys.Host(), int(sys.Port()), actorName)
		require.NoError(t, err)

		assert.EqualValues(t, 1, pid.restartCount.Load())

		// stop the actor after some time
		pause.For(time.Second)

		remoting.Close()
		err = sys.Stop(ctx)
		assert.NoError(t, err)
	})
	t.Run("When Zstandard compression", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "0.0.0.0"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort,
				remote.WithCompression(remote.ZstdCompression))),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		// create a test actor
		actorName := "test"
		actor := NewMockActor()
		actorRef, err := sys.Spawn(ctx, actorName, actor)
		require.NoError(t, err)
		assert.NotNil(t, actorRef)

		// assert the actor restart count
		pid := actorRef
		assert.Zero(t, pid.restartCount.Load())
		remoting := remoteclient.NewClient(remoteclient.WithClientCompression(remote.ZstdCompression))
		// get the address of the actor
		_, err = remoting.RemoteReSpawn(ctx, sys.Host(), int(sys.Port()), actorName)
		require.NoError(t, err)

		assert.EqualValues(t, 1, pid.restartCount.Load())

		// stop the actor after some time
		pause.For(time.Second)

		remoting.Close()
		err = sys.Stop(ctx)
		assert.NoError(t, err)
	})
	t.Run("When Gzip compression", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "0.0.0.0"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort,
				remote.WithCompression(remote.GzipCompression))),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		// create a test actor
		actorName := "test"
		actor := NewMockActor()
		actorRef, err := sys.Spawn(ctx, actorName, actor)
		require.NoError(t, err)
		assert.NotNil(t, actorRef)

		// assert the actor restart count
		pid := actorRef
		assert.Zero(t, pid.restartCount.Load())
		remoting := remoteclient.NewClient(remoteclient.WithClientCompression(remote.GzipCompression))
		// get the address of the actor
		_, err = remoting.RemoteReSpawn(ctx, sys.Host(), int(sys.Port()), actorName)
		require.NoError(t, err)

		assert.EqualValues(t, 1, pid.restartCount.Load())

		// stop the actor after some time
		pause.For(time.Second)

		remoting.Close()
		err = sys.Stop(ctx)
		assert.NoError(t, err)
	})
}

func TestRemotingStop(t *testing.T) {
	t.Run("When remoting is not enabled", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "0.0.0.0"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		// let us disable remoting
		actorsSystem := sys.(*actorSystem)
		actorsSystem.remotingEnabled.Store(false)

		remoting := remoteclient.NewClient()
		// create a test actor
		actorName := "test"
		// get the address of the actor
		err = remoting.RemoteStop(ctx, sys.Host(), int(sys.Port()), actorName)
		require.Error(t, err)

		remoting.Close()
		t.Cleanup(
			func() {
				assert.NoError(t, sys.Stop(ctx))
			},
		)
	})
	t.Run("With mismatched remote address", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "127.0.0.1"

		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		require.NoError(t, err)

		require.NoError(t, sys.Start(ctx))
		pause.For(time.Second)

		// Put the mismatch in the request body; do not mutate remoteHostPort
		// while remoting workers may read it.
		as := sys.(*actorSystem)
		resp, err := as.remoteStopHandler(ctx, nullConn, internalpb.RemoteStopRequest_builder{
			Host: "10.0.0.1",
			Port: int32(as.Port()),
			Name: "test",
		}.Build())
		require.NoError(t, err)
		requireProtoError(t, resp, internalpb.Code_CODE_INVALID_ARGUMENT)
		assert.Contains(t, resp.(*internalpb.Error).GetMessage(), gerrors.ErrInvalidHost.Error())

		t.Cleanup(func() { assert.NoError(t, sys.Stop(ctx)) })
	})
	t.Run("When remoting is enabled", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "0.0.0.0"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		// create a test actor
		actorName := "test"
		actor := NewMockActor()
		actorRef, err := sys.Spawn(ctx, actorName, actor)
		require.NoError(t, err)
		assert.NotNil(t, actorRef)

		// assert the actor restart count
		pid := actorRef
		assert.Zero(t, pid.restartCount.Load())

		remoting := remoteclient.NewClient()

		// get the address of the actor
		err = remoting.RemoteStop(ctx, sys.Host(), int(sys.Port()), actorName)
		require.NoError(t, err)

		pause.For(time.Second)

		pids, err := sys.Actors(ctx, time.Second)
		require.NoError(t, err)
		assert.Empty(t, pids)

		// stop the actor after some time
		pause.For(time.Second)

		remoting.Close()
		err = sys.Stop(ctx)
		assert.NoError(t, err)
	})
	t.Run("When shutdown fails", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "127.0.0.1"

		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		require.NoError(t, err)

		require.NoError(t, sys.Start(ctx))
		pause.For(time.Second)

		actorName := uuid.NewString()
		actorRef, err := sys.Spawn(ctx, actorName, &MockPostStopFailingActor{})
		require.NoError(t, err)
		require.NotNil(t, actorRef)

		remoting := remoteclient.NewClient()
		t.Cleanup(remoting.Close)

		err = remoting.RemoteStop(ctx, sys.Host(), int(sys.Port()), actorName)
		require.Error(t, err)
		assert.ErrorContains(t, err, "failed to stop actor")
		assert.ErrorContains(t, err, "failed")

		pause.For(time.Second)

		t.Cleanup(func() { assert.NoError(t, sys.Stop(ctx)) })
	})
	t.Run("When TLS enabled", func(t *testing.T) {
		// create the context
		ctx := context.TODO()

		// load the TLS test fixtures
		info, err := tlstest.Load("../test/data/certs")
		require.NoError(t, err)

		serverConfig := info.ServerConfig
		clientConfig := info.ClientConfig
		serverConfig.NextProtos = []string{"h2", "http/1.1"}
		clientConfig.NextProtos = []string{"h2", "http/1.1"}

		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "127.0.0.1"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort, remote.WithTLS(&gtls.Info{
				ClientConfig: clientConfig,
				ServerConfig: serverConfig,
			}))),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		// let us disable remoting
		actorsSystem := sys.(*actorSystem)
		actorsSystem.remotingEnabled.Store(false)

		remoting := remoteclient.NewClient(remoteclient.WithClientTLS(clientConfig))
		// create a test actor
		actorName := "test"
		// get the address of the actor
		err = remoting.RemoteStop(ctx, sys.Host(), int(sys.Port()), actorName)
		require.Error(t, err)

		remoting.Close()
		t.Cleanup(
			func() {
				assert.NoError(t, sys.Stop(ctx))
			},
		)
	})
	t.Run("When actor name is reserved", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "0.0.0.0"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		// create a test actor
		actorName := "GoAktXYZ"
		remoting := remoteclient.NewClient()

		// get the address of the actor
		err = remoting.RemoteStop(ctx, sys.Host(), int(sys.Port()), actorName)
		require.Error(t, err)

		pause.For(time.Second)
		remoting.Close()
		err = sys.Stop(ctx)
		assert.NoError(t, err)
	})
	t.Run("When actor is not found returns no error", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "0.0.0.0"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		// create a test actor
		actorName := "actorName"
		remoting := remoteclient.NewClient()

		// get the address of the actor
		err = remoting.RemoteStop(ctx, sys.Host(), int(sys.Port()), actorName)
		require.NoError(t, err)

		pause.For(time.Second)
		remoting.Close()
		err = sys.Stop(ctx)
		assert.NoError(t, err)
	})
	t.Run("When Brotli Compression", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "0.0.0.0"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort,
				remote.WithCompression(remote.BrotliCompression))),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		// create a test actor
		actorName := "test"
		actor := NewMockActor()
		actorRef, err := sys.Spawn(ctx, actorName, actor)
		require.NoError(t, err)
		assert.NotNil(t, actorRef)

		// assert the actor restart count
		pid := actorRef
		assert.Zero(t, pid.restartCount.Load())

		remoting := remoteclient.NewClient(remoteclient.WithClientCompression(remote.BrotliCompression))

		// get the address of the actor
		err = remoting.RemoteStop(ctx, sys.Host(), int(sys.Port()), actorName)
		require.NoError(t, err)

		pause.For(time.Second)

		pids, err := sys.Actors(ctx, time.Second)
		require.NoError(t, err)
		assert.Empty(t, pids)

		// stop the actor after some time
		pause.For(time.Second)

		remoting.Close()
		err = sys.Stop(ctx)
		assert.NoError(t, err)
	})
	t.Run("When Zstandard Compression", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "0.0.0.0"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort,
				remote.WithCompression(remote.ZstdCompression))),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		// create a test actor
		actorName := "test"
		actor := NewMockActor()
		actorRef, err := sys.Spawn(ctx, actorName, actor)
		require.NoError(t, err)
		assert.NotNil(t, actorRef)

		// assert the actor restart count
		pid := actorRef
		assert.Zero(t, pid.restartCount.Load())

		remoting := remoteclient.NewClient(remoteclient.WithClientCompression(remote.ZstdCompression))

		// get the address of the actor
		err = remoting.RemoteStop(ctx, sys.Host(), int(sys.Port()), actorName)
		require.NoError(t, err)

		pause.For(time.Second)

		pids, err := sys.Actors(ctx, time.Second)
		require.NoError(t, err)
		assert.Empty(t, pids)

		// stop the actor after some time
		pause.For(time.Second)

		remoting.Close()
		err = sys.Stop(ctx)
		assert.NoError(t, err)
	})
	t.Run("When Gzip Compression", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "0.0.0.0"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort,
				remote.WithCompression(remote.GzipCompression))),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		// create a test actor
		actorName := "test"
		actor := NewMockActor()
		actorRef, err := sys.Spawn(ctx, actorName, actor)
		require.NoError(t, err)
		assert.NotNil(t, actorRef)

		// assert the actor restart count
		pid := actorRef
		assert.Zero(t, pid.restartCount.Load())

		remoting := remoteclient.NewClient(remoteclient.WithClientCompression(remote.GzipCompression))

		// get the address of the actor
		err = remoting.RemoteStop(ctx, sys.Host(), int(sys.Port()), actorName)
		require.NoError(t, err)

		pause.For(time.Second)

		pids, err := sys.Actors(ctx, time.Second)
		require.NoError(t, err)
		assert.Empty(t, pids)

		// stop the actor after some time
		pause.For(time.Second)

		remoting.Close()
		err = sys.Stop(ctx)
		assert.NoError(t, err)
	})
}

func TestActorSystemStartClusterErrors(t *testing.T) {
	t.Run("startClustering returns error when cluster start fails", func(t *testing.T) {
		ctx := context.TODO()
		sys, err := NewActorSystem(
			"test",
			WithLogger(log.DiscardLogger),
			WithRemote(remote.NewConfig("127.0.0.1", 30003)),
		)
		require.NoError(t, err)

		actorSys := sys.(*actorSystem)
		clusterMock := new(mockscluster.Cluster)
		clusterMock.EXPECT().Start(mock.Anything).Return(assert.AnError)

		actorSys.clusterEnabled.Store(true)
		actorSys.cluster = clusterMock

		err = actorSys.startCluster(ctx)
		require.Error(t, err)
		assert.ErrorIs(t, err, assert.AnError)

		clusterMock.AssertExpectations(t)
	})

	t.Run("returns error when clustering enabled without remoting", func(t *testing.T) {
		ctx := context.TODO()

		provider := mocksdiscovery.NewProvider(t)

		clusterConfig := NewClusterConfig().
			WithDiscovery(provider).
			WithDiscoveryPort(30001).
			WithPeersPort(30002).
			WithKinds(NewMockActor())

		sys, err := NewActorSystem(
			"test",
			WithLogger(log.DiscardLogger),
			WithCluster(clusterConfig),
		)
		require.NoError(t, err)

		err = sys.Start(ctx)
		require.Error(t, err)
		assert.ErrorContains(t, err, "clustering needs remoting to be enabled")
		assert.False(t, sys.Running())
	})
}

func TestSetupClusterWarnsOnSingleReplica(t *testing.T) {
	buffer := new(bytes.Buffer)
	logger := log.NewZap(log.WarningLevel, buffer)

	nodePorts := dynaport.Get(3)
	provider := new(mocksdiscovery.Provider)

	clusterConfig := NewClusterConfig().
		WithKinds(new(MockActor)).
		WithReplicaCount(1).
		WithPeersPort(nodePorts[1]).
		WithDiscoveryPort(nodePorts[0]).
		WithDiscovery(provider)

	sys, err := NewActorSystem(
		"test",
		WithLogger(logger),
		WithRemote(remote.NewConfig("127.0.0.1", nodePorts[2])),
		WithCluster(clusterConfig),
	)
	require.NoError(t, err)

	x := sys.(*actorSystem)
	require.NoError(t, x.setupCluster())

	t.Cleanup(func() {
		if x.clusterStore != nil {
			require.NoError(t, x.clusterStore.Close())
		}
	})

	assert.Contains(t, buffer.String(), "cluster replica count is 1")
}

func TestClusterSingleNodeStartsWithDefaultReplication(t *testing.T) {
	// a developer using the default cluster configuration (replicaCount=2) must
	// be able to start the first node of a cluster alone: rolling updates and
	// ordered statefulsets never bring all nodes up at the same instant. The
	// lone node completes its initial partition sync through the
	// empty-partition escape (half the bootstrap timeout)
	ctx := context.TODO()
	nodePorts := dynaport.Get(3)
	gossipPort := nodePorts[0]
	clusterPort := nodePorts[1]
	remotingPort := nodePorts[2]
	host := "127.0.0.1"

	addrs := []string{
		net.JoinHostPort(host, strconv.Itoa(gossipPort)),
	}

	provider := new(mocksdiscovery.Provider)
	provider.EXPECT().ID().Return("testDisco")
	provider.EXPECT().Initialize().Return(nil)
	provider.EXPECT().Register().Return(nil)
	provider.EXPECT().Deregister().Return(nil)
	provider.EXPECT().DiscoverPeers().Return(addrs, nil)
	provider.EXPECT().Close().Return(nil)

	sys, err := NewActorSystem(
		"test",
		WithLogger(log.DiscardLogger),
		WithRemote(remote.NewConfig(host, remotingPort)),
		WithCluster(
			NewClusterConfig().
				WithKinds(new(MockActor)).
				WithPeersPort(clusterPort).
				WithDiscoveryPort(gossipPort).
				WithDiscovery(provider)),
	)
	require.NoError(t, err)

	// the lone node bootstraps on its own
	require.NoError(t, sys.Start(ctx))

	// the cluster is functional: spawning writes to the registry
	pid, err := sys.Spawn(ctx, "Exchange1", &MockExchanger{})
	require.NoError(t, err)
	require.NotNil(t, pid)

	exists, err := sys.ActorExists(ctx, "Exchange1")
	require.NoError(t, err)
	require.True(t, exists)

	require.NoError(t, sys.Stop(ctx))
}

func TestGateCrashRecoveryOwnsPortCachePruning(t *testing.T) {
	// handleNodeLeftEvent hands the departed node's remoting-port cache entry
	// to the recovery goroutine: the entry must still be resolvable when the
	// quiescence gate opens, and must be pruned once recovery completes
	clusterMock := mockscluster.NewCluster(t)
	system := newReplicationSystem(clusterMock)
	system.eventsStream = eventstream.New()

	peer := "127.0.0.1:3320"
	system.peerRemotingPorts.Set(peer, 9090)

	clusterMock.EXPECT().LastRebalanceEvent().Return(time.Time{}).Maybe()
	// the node is still gone when recovery is over: the membership read that
	// guards the pruning of its cache entry lists no peer
	clusterMock.EXPECT().Peers(mock.Anything).Return(nil, nil).Once()
	// the departed node stays gone
	clusterMock.EXPECT().IsMember(mock.Anything, peer).Return(false, nil).Maybe()
	clusterMock.EXPECT().ActorsByHost(mock.Anything, "127.0.0.1", 9090, mock.Anything).Return(nil, nil).Once()
	clusterMock.EXPECT().GrainsByHost(mock.Anything, "127.0.0.1", 9090, mock.Anything).Return(nil, nil).Once()

	system.gateCrashRecovery(peer)

	_, cached := system.peerRemotingPort(peer)
	require.False(t, cached, "recovery owns the cache entry and must prune it on completion")
}

func TestGateCrashRecoveryAbandonsStoppedSystem(t *testing.T) {
	// shutdown clears the shutting-down flag once it is done, so a recovery
	// that reaches a checkpoint after the stop sees a system that is not
	// stopping: it must still recognize the stopped system and never read its
	// cluster. The mock carries no expectation, so any cluster call fails the
	// test.
	clusterMock := mockscluster.NewCluster(t)
	system := newReplicationSystem(clusterMock)
	system.eventsStream = eventstream.New()
	system.started.Store(false)
	system.shuttingDown.Store(false)

	peer := "127.0.0.1:3320"
	system.peerRemotingPorts.Set(peer, 9090)

	system.gateCrashRecovery(peer)

	_, cached := system.peerRemotingPort(peer)
	require.False(t, cached, "recovery still prunes the cache entry it owns")
}

func TestGateCrashRecoveryRunsOnStartingSystem(t *testing.T) {
	// the cluster events loop runs before a starting system is marked
	// started: a departure handled in that window must be recovered, not
	// mistaken for one that outlived a stop
	clusterMock := mockscluster.NewCluster(t)
	system := newReplicationSystem(clusterMock)
	system.eventsStream = eventstream.New()
	system.started.Store(false)
	system.starting.Store(true)

	consumer := system.eventsStream.AddSubscriber()
	system.eventsStream.Subscribe(consumer, eventsTopic)

	peer := "127.0.0.1:3320"
	system.peerRemotingPorts.Set(peer, 9090)

	clusterMock.EXPECT().LastRebalanceEvent().Return(time.Time{}).Maybe()
	clusterMock.EXPECT().IsMember(mock.Anything, peer).Return(false, nil).Maybe()
	clusterMock.EXPECT().ActorsByHost(mock.Anything, "127.0.0.1", 9090, mock.Anything).Return(nil, nil).Once()
	clusterMock.EXPECT().GrainsByHost(mock.Anything, "127.0.0.1", 9090, mock.Anything).Return(nil, nil).Once()
	clusterMock.EXPECT().Peers(mock.Anything).Return(nil, nil).Once()

	system.gateCrashRecovery(peer)

	var derived []*RelocationStarted

	for event := range consumer.Iterator() {
		if msg, ok := event.Payload().(*RelocationStarted); ok {
			derived = append(derived, msg)
		}
	}

	require.Len(t, derived, 1, "recovery must run on a system that is still starting")
}

func TestGateCrashRecoveryAbandonsSystemStoppedDuringFailedAttempt(t *testing.T) {
	// an attempt can fail because the system stopped under it: the recovery
	// must return at once instead of sleeping through a backoff first
	clusterMock := mockscluster.NewCluster(t)
	system := newReplicationSystem(clusterMock)
	system.eventsStream = eventstream.New()

	peer := "127.0.0.1:3320"
	system.peerRemotingPorts.Set(peer, 9090)

	clusterMock.EXPECT().LastRebalanceEvent().Return(time.Time{}).Once()
	clusterMock.EXPECT().IsMember(mock.Anything, peer).Return(false, nil).Once()
	clusterMock.EXPECT().ActorsByHost(mock.Anything, "127.0.0.1", 9090, mock.Anything).RunAndReturn(func(context.Context, string, int, time.Duration) ([]*internalpb.Actor, error) {
		system.started.Store(false)
		return nil, assert.AnError
	}).Once()

	started := time.Now()
	system.gateCrashRecovery(peer)

	require.Less(t, time.Since(started), relocationDeriveRetryBackoff, "recovery must not wait for a backoff on a stopped system")

	_, cached := system.peerRemotingPort(peer)
	require.False(t, cached, "recovery still prunes the cache entry it owns")
}

func TestGateCrashRecoveryAbandonsSystemStoppedDuringBackoff(t *testing.T) {
	// the retry backoff can outlast a whole shutdown: a recovery that wakes
	// up on a stopped system must not start another attempt
	clusterMock := mockscluster.NewCluster(t)
	system := newReplicationSystem(clusterMock)
	system.eventsStream = eventstream.New()

	peer := "127.0.0.1:3320"
	system.peerRemotingPorts.Set(peer, 9090)

	clusterMock.EXPECT().LastRebalanceEvent().Return(time.Time{}).Once()
	clusterMock.EXPECT().IsMember(mock.Anything, peer).Return(false, nil).Once()
	// the first scan fails on a running system, which stops, start to finish,
	// while the recovery sleeps; a second attempt would be an unexpected call
	clusterMock.EXPECT().ActorsByHost(mock.Anything, "127.0.0.1", 9090, mock.Anything).RunAndReturn(func(context.Context, string, int, time.Duration) ([]*internalpb.Actor, error) {
		time.AfterFunc(relocationDeriveRetryBackoff/2, func() { system.started.Store(false) })
		return nil, assert.AnError
	}).Once()

	system.gateCrashRecovery(peer)

	_, cached := system.peerRemotingPort(peer)
	require.False(t, cached, "recovery still prunes the cache entry it owns")
}

func TestGateCrashRecoveryAbandonsSystemStoppedDuringDerivation(t *testing.T) {
	// the registry scan can take a while: a system that stopped meanwhile
	// must not have the derived set published or dispatched
	clusterMock := mockscluster.NewCluster(t)
	system := newReplicationSystem(clusterMock)
	system.eventsStream = eventstream.New()

	consumer := system.eventsStream.AddSubscriber()
	system.eventsStream.Subscribe(consumer, eventsTopic)

	peer := "127.0.0.1:3320"
	system.peerRemotingPorts.Set(peer, 9090)

	clusterMock.EXPECT().LastRebalanceEvent().Return(time.Time{}).Once()
	// a second membership read, made before a dispatch, would be an
	// unexpected call
	clusterMock.EXPECT().IsMember(mock.Anything, peer).Return(false, nil).Once()
	clusterMock.EXPECT().ActorsByHost(mock.Anything, "127.0.0.1", 9090, mock.Anything).Return(nil, nil).Once()
	clusterMock.EXPECT().GrainsByHost(mock.Anything, "127.0.0.1", 9090, mock.Anything).RunAndReturn(func(context.Context, string, int, time.Duration) ([]*internalpb.Grain, error) {
		system.started.Store(false)
		return nil, nil
	}).Once()

	system.gateCrashRecovery(peer)

	for event := range consumer.Iterator() {
		_, started := event.Payload().(*RelocationStarted)
		require.False(t, started, "no relocation must start on a stopped system")
	}
}

func TestGateCrashRecoveryRetriesDerivation(t *testing.T) {
	// the derivation's registry scan can transiently fail on an unreachable
	// member while the cluster churns: the quiesce-then-derive cycle must be
	// retried instead of permanently skipping the crashed node's rebalance
	clusterMock := mockscluster.NewCluster(t)
	system := newReplicationSystem(clusterMock)
	system.eventsStream = eventstream.New()

	consumer := system.eventsStream.AddSubscriber()
	system.eventsStream.Subscribe(consumer, eventsTopic)

	peer := "127.0.0.1:3320"
	system.peerRemotingPorts.Set(peer, 9090)

	clusterMock.EXPECT().LastRebalanceEvent().Return(time.Time{}).Maybe()
	// the node is still gone when recovery is over: the membership read that
	// guards the pruning of its cache entry lists no peer
	clusterMock.EXPECT().Peers(mock.Anything).Return(nil, nil).Once()
	// the departed node stays gone
	clusterMock.EXPECT().IsMember(mock.Anything, peer).Return(false, nil).Maybe()
	// the first scan fails transiently, the retry succeeds
	clusterMock.EXPECT().ActorsByHost(mock.Anything, "127.0.0.1", 9090, mock.Anything).Return(nil, assert.AnError).Once()
	clusterMock.EXPECT().ActorsByHost(mock.Anything, "127.0.0.1", 9090, mock.Anything).Return(nil, nil).Once()
	clusterMock.EXPECT().GrainsByHost(mock.Anything, "127.0.0.1", 9090, mock.Anything).Return(nil, nil).Once()

	system.gateCrashRecovery(peer)

	var derived []*RelocationStarted

	for event := range consumer.Iterator() {
		if msg, ok := event.Payload().(*RelocationStarted); ok {
			derived = append(derived, msg)
		}
	}

	require.Len(t, derived, 1, "derivation must succeed on retry and publish RelocationStarted")

	_, cached := system.peerRemotingPort(peer)
	require.False(t, cached, "recovery must prune the cache entry once done")
}

func TestGateCrashRecoveryGivesUpAfterMaxAttempts(t *testing.T) {
	clusterMock := mockscluster.NewCluster(t)
	system := newReplicationSystem(clusterMock)
	system.eventsStream = eventstream.New()

	peer := "127.0.0.1:3320"
	system.peerRemotingPorts.Set(peer, 9090)

	clusterMock.EXPECT().LastRebalanceEvent().Return(time.Time{}).Maybe()
	// the node is still gone when recovery is over: the membership read that
	// guards the pruning of its cache entry lists no peer
	clusterMock.EXPECT().Peers(mock.Anything).Return(nil, nil).Once()
	// the departed node stays gone
	clusterMock.EXPECT().IsMember(mock.Anything, peer).Return(false, nil).Maybe()
	clusterMock.EXPECT().ActorsByHost(mock.Anything, "127.0.0.1", 9090, mock.Anything).Return(nil, assert.AnError).Times(relocationDeriveMaxAttempts)

	system.gateCrashRecovery(peer)

	_, cached := system.peerRemotingPort(peer)
	require.False(t, cached, "the cache entry is pruned even when recovery gives up")
}

func TestGateCrashRecoverySkipsRejoinedNode(t *testing.T) {
	// a departure can be transient (a bootstrap attempt retried, a brief cut):
	// once the node is a member again its actors and grains are still hosted
	// there, so the registry must not be scanned and nothing dispatched
	clusterMock := mockscluster.NewCluster(t)
	system := newReplicationSystem(clusterMock)
	system.eventsStream = eventstream.New()

	consumer := system.eventsStream.AddSubscriber()
	system.eventsStream.Subscribe(consumer, eventsTopic)

	peer := "127.0.0.1:3320"
	system.peerRemotingPorts.Set(peer, 9090)

	clusterMock.EXPECT().LastRebalanceEvent().Return(time.Time{}).Maybe()
	// the departed address is a member again; no ActorsByHost or GrainsByHost
	// expectation is set, so a scan fails the test as an unexpected call
	clusterMock.EXPECT().IsMember(mock.Anything, peer).Return(true, nil).Once()

	system.gateCrashRecovery(peer)

	for event := range consumer.Iterator() {
		_, started := event.Payload().(*RelocationStarted)
		require.False(t, started, "no relocation must start for a node that rejoined")
	}

	// the node's join refreshed the entry, which now describes the live node:
	// pruning it would leave the node's next crash unrecoverable
	_, cached := system.peerRemotingPort(peer)
	require.True(t, cached, "recovery must keep the cache entry of a node that rejoined")
}

func TestGateCrashRecoverySkipsNodeRejoinedDuringDerivation(t *testing.T) {
	// the registry scan can take a while: a node that rejoins while its
	// relocation set is being derived must not have that set dispatched
	clusterMock := mockscluster.NewCluster(t)
	system := newReplicationSystem(clusterMock)
	system.eventsStream = eventstream.New()

	consumer := system.eventsStream.AddSubscriber()
	system.eventsStream.Subscribe(consumer, eventsTopic)

	peer := "127.0.0.1:3320"
	system.peerRemotingPorts.Set(peer, 9090)

	clusterMock.EXPECT().LastRebalanceEvent().Return(time.Time{}).Maybe()
	// gone before the scan, back before the dispatch
	clusterMock.EXPECT().IsMember(mock.Anything, peer).Return(false, nil).Once()
	clusterMock.EXPECT().ActorsByHost(mock.Anything, "127.0.0.1", 9090, mock.Anything).Return(nil, nil).Once()
	clusterMock.EXPECT().GrainsByHost(mock.Anything, "127.0.0.1", 9090, mock.Anything).Return(nil, nil).Once()
	clusterMock.EXPECT().IsMember(mock.Anything, peer).Return(true, nil).Once()

	system.gateCrashRecovery(peer)

	for event := range consumer.Iterator() {
		_, started := event.Payload().(*RelocationStarted)
		require.False(t, started, "no relocation must start for a node that rejoined during derivation")
	}

	// the node's join refreshed the entry, which now describes the live node:
	// pruning it would leave the node's next crash unrecoverable
	_, cached := system.peerRemotingPort(peer)
	require.True(t, cached, "recovery must keep the cache entry of a node that rejoined")
}

func TestGateCrashRecoveryKeepsCacheEntryOfNodeRejoinedAfterLastCheck(t *testing.T) {
	// recovery runs off the cluster events loop: a node can rejoin after the
	// last membership check, while its relocation set is dispatched, and its
	// join then refreshes the cache entry. Pruning that entry would leave the
	// node's next crash unrecoverable.
	clusterMock := mockscluster.NewCluster(t)
	system := newReplicationSystem(clusterMock)
	system.eventsStream = eventstream.New()

	peer := "127.0.0.1:3320"
	system.peerRemotingPorts.Set(peer, 9090)

	clusterMock.EXPECT().LastRebalanceEvent().Return(time.Time{}).Maybe()
	// gone at both membership checks
	clusterMock.EXPECT().IsMember(mock.Anything, peer).Return(false, nil).Times(2)
	clusterMock.EXPECT().ActorsByHost(mock.Anything, "127.0.0.1", 9090, mock.Anything).Return(nil, nil).Once()
	clusterMock.EXPECT().GrainsByHost(mock.Anything, "127.0.0.1", 9090, mock.Anything).Return(nil, nil).Once()
	// back by the time recovery is over, on another remoting port
	clusterMock.EXPECT().Peers(mock.Anything).Return([]*cluster.Peer{{Host: "127.0.0.1", PeersPort: 3320, RemotingPort: 9191}}, nil).Once()

	system.gateCrashRecovery(peer)

	port, cached := system.peerRemotingPort(peer)
	require.True(t, cached, "recovery must not prune the cache entry of a node that is a member again")
	require.Equal(t, 9191, port, "the entry must describe the node as it rejoined")
}

func TestGateCrashRecoveryKeepsCacheEntryWhenMembershipUnreadable(t *testing.T) {
	// when the membership cannot be read, recovery cannot tell a node that is
	// gone from one that rejoined: a stale cache entry is harmless, a missing
	// one loses the node's next recovery, so the entry is kept
	clusterMock := mockscluster.NewCluster(t)
	system := newReplicationSystem(clusterMock)
	system.eventsStream = eventstream.New()

	peer := "127.0.0.1:3320"
	system.peerRemotingPorts.Set(peer, 9090)

	clusterMock.EXPECT().LastRebalanceEvent().Return(time.Time{}).Maybe()
	clusterMock.EXPECT().IsMember(mock.Anything, peer).Return(false, nil).Times(2)
	clusterMock.EXPECT().ActorsByHost(mock.Anything, "127.0.0.1", 9090, mock.Anything).Return(nil, nil).Once()
	clusterMock.EXPECT().GrainsByHost(mock.Anything, "127.0.0.1", 9090, mock.Anything).Return(nil, nil).Once()
	clusterMock.EXPECT().Peers(mock.Anything).Return(nil, assert.AnError).Once()

	system.gateCrashRecovery(peer)

	port, cached := system.peerRemotingPort(peer)
	require.True(t, cached, "recovery must keep the cache entry when the membership cannot be read")
	require.Equal(t, 9090, port)
}

func TestGateCrashRecoveryReleasesStaleClaims(t *testing.T) {
	// the claims left by a crashed node's non-relocatable actors are released
	// once the node is confirmed gone, even when there is nothing to relocate,
	// and the recovery still publishes its (empty) relocation set
	clusterMock := mockscluster.NewCluster(t)
	system := newReplicationSystem(clusterMock)
	system.eventsStream = eventstream.New()

	consumer := system.eventsStream.AddSubscriber()
	system.eventsStream.Subscribe(consumer, eventsTopic)

	peer := "127.0.0.1:3320"
	system.peerRemotingPorts.Set(peer, 9090)
	pinned := internalpb.Actor_builder{Address: address.New("pinned", system.name, "127.0.0.1", 9090).String(), Relocatable: false, IncarnationId: "dead"}.Build()

	clusterMock.EXPECT().LastRebalanceEvent().Return(time.Time{}).Maybe()
	// the node is still gone when recovery is over: the membership read that
	// guards the pruning of its cache entry lists no peer
	clusterMock.EXPECT().Peers(mock.Anything).Return(nil, nil).Once()
	// the departed node stays gone
	clusterMock.EXPECT().IsMember(mock.Anything, peer).Return(false, nil).Maybe()
	clusterMock.EXPECT().ActorsByHost(mock.Anything, "127.0.0.1", 9090, mock.Anything).Return([]*internalpb.Actor{pinned}, nil).Once()
	clusterMock.EXPECT().GrainsByHost(mock.Anything, "127.0.0.1", 9090, mock.Anything).Return(nil, nil).Once()
	clusterMock.EXPECT().RemoveActor(mock.Anything, "pinned", "dead").Return(nil, nil).Once()

	system.gateCrashRecovery(peer)

	var started []*RelocationStarted

	for event := range consumer.Iterator() {
		if msg, ok := event.Payload().(*RelocationStarted); ok {
			started = append(started, msg)
		}
	}

	require.Len(t, started, 1)
	assert.Empty(t, started[0].Actors(), "a released claim is not a relocated actor")

	_, cached := system.peerRemotingPort(peer)
	require.False(t, cached, "recovery must prune the cache entry once done")
}

func TestGateCrashRecoveryKeepsClaimsOfRejoinedNode(t *testing.T) {
	// a node that rejoins while its records are being derived still hosts its
	// non-relocatable actors: their claims must not be released
	clusterMock := mockscluster.NewCluster(t)
	system := newReplicationSystem(clusterMock)
	system.eventsStream = eventstream.New()

	peer := "127.0.0.1:3320"
	system.peerRemotingPorts.Set(peer, 9090)
	pinned := internalpb.Actor_builder{Address: address.New("pinned", system.name, "127.0.0.1", 9090).String(), Relocatable: false, IncarnationId: "alive"}.Build()

	clusterMock.EXPECT().LastRebalanceEvent().Return(time.Time{}).Maybe()
	// gone before the scan, back before the release; RemoveActor is not
	// expected, so a release fails the test as an unexpected call
	clusterMock.EXPECT().IsMember(mock.Anything, peer).Return(false, nil).Once()
	clusterMock.EXPECT().ActorsByHost(mock.Anything, "127.0.0.1", 9090, mock.Anything).Return([]*internalpb.Actor{pinned}, nil).Once()
	clusterMock.EXPECT().GrainsByHost(mock.Anything, "127.0.0.1", 9090, mock.Anything).Return(nil, nil).Once()
	clusterMock.EXPECT().IsMember(mock.Anything, peer).Return(true, nil).Once()

	system.gateCrashRecovery(peer)
}

func TestReleaseStaleClaims(t *testing.T) {
	ctx := context.Background()
	const peer = "127.0.0.1:3320"

	t.Run("no claims touch the registry", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)

		system.releaseStaleClaims(ctx, peer, nil)
	})

	t.Run("a name re-taken by another incarnation is left to it", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		clusterMock.EXPECT().RemoveActor(mock.Anything, "pinned", "dead").Return(departedWireActor("pinned", "newer"), nil).Once()

		system.releaseStaleClaims(ctx, peer, []staleClaim{{qualifiedName: "pinned", incarnationID: "dead"}})
	})

	t.Run("a failed removal is skipped and the others still released", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		clusterMock.EXPECT().RemoveActor(mock.Anything, "broken", "dead").Return(nil, assert.AnError).Once()
		clusterMock.EXPECT().RemoveActor(mock.Anything, "pinned", "dead").Return(nil, nil).Once()

		system.releaseStaleClaims(ctx, peer, []staleClaim{
			{qualifiedName: "broken", incarnationID: "dead"},
			{qualifiedName: "pinned", incarnationID: "dead"},
		})
	})
}

func TestGateCrashRecoveryProceedsWhenMembershipReadFails(t *testing.T) {
	// a failed membership read must not silence recovery: the node is treated
	// as gone, exactly as before the membership check existed
	clusterMock := mockscluster.NewCluster(t)
	system := newReplicationSystem(clusterMock)
	system.eventsStream = eventstream.New()

	consumer := system.eventsStream.AddSubscriber()
	system.eventsStream.Subscribe(consumer, eventsTopic)

	peer := "127.0.0.1:3320"
	system.peerRemotingPorts.Set(peer, 9090)

	clusterMock.EXPECT().LastRebalanceEvent().Return(time.Time{}).Maybe()
	// the node is still gone when recovery is over: the membership read that
	// guards the pruning of its cache entry lists no peer
	clusterMock.EXPECT().Peers(mock.Anything).Return(nil, nil).Once()
	clusterMock.EXPECT().IsMember(mock.Anything, peer).Return(false, assert.AnError).Times(2)
	clusterMock.EXPECT().ActorsByHost(mock.Anything, "127.0.0.1", 9090, mock.Anything).Return(nil, nil).Once()
	clusterMock.EXPECT().GrainsByHost(mock.Anything, "127.0.0.1", 9090, mock.Anything).Return(nil, nil).Once()

	system.gateCrashRecovery(peer)

	var started []*RelocationStarted

	for event := range consumer.Iterator() {
		if msg, ok := event.Payload().(*RelocationStarted); ok {
			started = append(started, msg)
		}
	}

	require.Len(t, started, 1, "recovery must proceed when the membership cannot be read")
}

func TestPublishRelocationStarted(t *testing.T) {
	ctx := t.Context()
	ports := dynaport.Get(1)

	sys, err := NewActorSystem("testSys",
		WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
		WithLogger(log.DiscardLogger))
	require.NoError(t, err)

	require.NoError(t, sys.Start(ctx))

	consumer, err := sys.Subscribe()
	require.NoError(t, err)

	peerAddress := "127.0.0.1:3322"
	peerState := internalpb.PeerState_builder{
		Host:         "127.0.0.1",
		PeersPort:    3322,
		RemotingPort: 3323,
		Actors: map[string]*internalpb.Actor{
			"actor1": {},
			"actor2": {},
		},
		Grains: map[string]*internalpb.Grain{
			"grainKind/grain1": {},
		},
	}.Build()

	sys.(*actorSystem).publishRelocationStarted(peerAddress, peerState, true)

	var derived []*RelocationStarted

	for event := range consumer.Iterator() {
		if msg, ok := event.Payload().(*RelocationStarted); ok {
			derived = append(derived, msg)
		}
	}

	require.Len(t, derived, 1)
	assert.Equal(t, peerAddress, derived[0].Address())
	assert.NotZero(t, derived[0].Timestamp())
	assert.ElementsMatch(t, []string{"actor1", "actor2"}, derived[0].Actors())
	assert.ElementsMatch(t, []string{"grainKind/grain1"}, derived[0].Grains())
	assert.True(t, derived[0].BestEffort())

	// the graceful-shutdown snapshot path publishes a complete set
	consumerGraceful, err := sys.Subscribe()
	require.NoError(t, err)

	sys.(*actorSystem).publishRelocationStarted(peerAddress, peerState, false)

	derived = nil

	for event := range consumerGraceful.Iterator() {
		if msg, ok := event.Payload().(*RelocationStarted); ok {
			derived = append(derived, msg)
		}
	}

	require.Len(t, derived, 1)
	assert.False(t, derived[0].BestEffort())

	// an empty derived set still publishes: on a crash it signals suspected loss
	consumer2, err := sys.Subscribe()
	require.NoError(t, err)

	sys.(*actorSystem).publishRelocationStarted(peerAddress, &internalpb.PeerState{}, true)

	derived = nil

	for event := range consumer2.Iterator() {
		if msg, ok := event.Payload().(*RelocationStarted); ok {
			derived = append(derived, msg)
		}
	}

	require.Len(t, derived, 1)
	assert.Empty(t, derived[0].Actors())
	assert.Empty(t, derived[0].Grains())

	assert.NoError(t, sys.Stop(ctx))
}

func TestStartupCleanup(t *testing.T) {
	t.Run("startupCleanup stops cluster and remoting", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)
		host := "127.0.0.1"

		sys, err := NewActorSystem(
			"test",
			WithLogger(log.DiscardLogger),
			WithRemote(remote.NewConfig(host, ports[0])),
		)
		require.NoError(t, err)

		actorSys := sys.(*actorSystem)

		// simulate partial startup: remoting set up, cluster injected
		require.NoError(t, actorSys.setupRemoting())
		require.NotNil(t, actorSys.remoting)
		actorSys.remotingEnabled.Store(true)

		clusterMock := mockscluster.NewCluster(t)
		clusterMock.EXPECT().Stop(mock.Anything).Return(nil)
		actorSys.clusterEnabled.Store(true)
		actorSys.cluster = clusterMock

		actorSys.startupCleanup(ctx)

		assert.False(t, actorSys.started.Load())
		assert.False(t, actorSys.starting.Load())
		assert.False(t, actorSys.clusterEnabled.Load())
		clusterMock.AssertExpectations(t)
	})
	t.Run("startupCleanup frees remote server port", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)
		host := "127.0.0.1"

		sys, err := NewActorSystem(
			"test",
			WithLogger(log.DiscardLogger),
			WithRemote(remote.NewConfig(host, ports[0])),
		)
		require.NoError(t, err)

		actorSys := sys.(*actorSystem)

		// simulate partial startup: remoting and remote server started
		require.NoError(t, actorSys.setupRemoting())
		actorSys.remotingEnabled.Store(true)
		require.NoError(t, actorSys.startRemoteServer(ctx))
		require.NotNil(t, actorSys.remoteServer)

		actorSys.startupCleanup(ctx)

		assert.Nil(t, actorSys.remoteServer)

		// verify the port is freed by listening on it again
		listener, listenErr := net.Listen("tcp", fmt.Sprintf("%s:%d", host, ports[0]))
		require.NoError(t, listenErr, "port should be freed after startup cleanup")
		require.NoError(t, listener.Close())
	})
	t.Run("startupCleanup handles nil components gracefully", func(t *testing.T) {
		ctx := context.TODO()

		sys, err := NewActorSystem(
			"test",
			WithLogger(log.DiscardLogger),
		)
		require.NoError(t, err)

		actorSys := sys.(*actorSystem)
		actorSys.starting.Store(true)

		// should not panic with nothing initialized
		actorSys.startupCleanup(ctx)

		assert.False(t, actorSys.started.Load())
		assert.False(t, actorSys.starting.Load())
		assert.False(t, actorSys.shuttingDown.Load())
	})
	t.Run("chain failure with port conflict cleans up", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)
		host := "127.0.0.1"

		// occupy the port so startRemoteServer fails
		listener, listenErr := net.Listen("tcp", fmt.Sprintf("%s:%d", host, ports[0]))
		require.NoError(t, listenErr)

		sys, err := NewActorSystem(
			"test",
			WithLogger(log.DiscardLogger),
			WithRemote(remote.NewConfig(host, ports[0])),
		)
		require.NoError(t, err)

		err = sys.Start(ctx)
		require.Error(t, err)

		actorSys := sys.(*actorSystem)
		assert.False(t, actorSys.started.Load())
		assert.False(t, actorSys.starting.Load())

		// release the port
		require.NoError(t, listener.Close())
	})
	t.Run("system can restart after startup failure", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)
		host := "127.0.0.1"

		sys, err := NewActorSystem(
			"test",
			WithLogger(log.DiscardLogger),
			WithRemote(remote.NewConfig(host, ports[0])),
		)
		require.NoError(t, err)

		// first attempt: occupy the port to cause startup failure
		listener, listenErr := net.Listen("tcp", fmt.Sprintf("%s:%d", host, ports[0]))
		require.NoError(t, listenErr)

		err = sys.Start(ctx)
		require.Error(t, err)
		assert.False(t, sys.Running())

		// release the port
		require.NoError(t, listener.Close())

		// second attempt: should succeed now
		err = sys.Start(ctx)
		require.NoError(t, err)
		assert.True(t, sys.Running())

		// the failed attempt stopped its dispatcher: the second run must process messages
		pid, err := sys.Spawn(ctx, "restarted", NewMockActor())
		require.NoError(t, err)

		reply, err := Ask(ctx, pid, new(testpb.TestReply), time.Second)
		require.NoError(t, err)
		require.NotNil(t, reply)

		require.NoError(t, sys.Stop(ctx))
	})
	t.Run("startup cleanup resets all state flags", func(t *testing.T) {
		ctx := context.TODO()

		provider := mocksdiscovery.NewProvider(t)

		clusterConfig := NewClusterConfig().
			WithDiscovery(provider).
			WithDiscoveryPort(30001).
			WithPeersPort(30002).
			WithKinds(NewMockActor())

		sys, err := NewActorSystem(
			"test",
			WithLogger(log.DiscardLogger),
			WithCluster(clusterConfig),
		)
		require.NoError(t, err)

		// this will fail in setupCluster because remoting is not enabled
		err = sys.Start(ctx)
		require.Error(t, err)

		actorSys := sys.(*actorSystem)
		assert.False(t, actorSys.started.Load())
		assert.False(t, actorSys.starting.Load())
		assert.False(t, actorSys.shuttingDown.Load())
	})
}

func TestRemotingSpawn(t *testing.T) {
	t.Run("When remoting is enabled", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		ports := dynaport.Get(1)
		remotingPort := ports[0]
		host := "127.0.0.1"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// register dependencies
		dependency := NewMockDependency("test", "test", "test")
		err = sys.Inject(dependency)
		require.NoError(t, err)

		// create an actor implementation and register it
		actor := &MockExchanger{}
		actorName := uuid.NewString()

		remoting := remoteclient.NewClient()
		// fetching the address of the that actor should return nil address
		addr, err := remoting.RemoteLookup(ctx, sys.Host(), int(sys.Port()), actorName)
		require.NoError(t, err)
		require.True(t, addr.Equals(address.NoSender()))

		// register the actor
		err = sys.Register(ctx, actor)
		require.NoError(t, err)

		// spawn the remote actor
		request := &remote.SpawnRequest{
			Name:           actorName,
			Kind:           "actor.mockexchanger",
			Singleton:      nil,
			Relocatable:    false,
			EnableStashing: false,
			Dependencies:   []extension.Dependency{dependency},
		}
		_, err = remoting.RemoteSpawn(ctx, host, remotingPort, request)
		require.NoError(t, err)

		// re-fetching the address of the actor should return not nil address after start
		addr, err = remoting.RemoteLookup(ctx, host, remotingPort, actorName)
		require.NoError(t, err)
		require.NotNil(t, addr)

		from := address.NoSender()
		// send the message to exchanger actor one using remote messaging
		actual, err := remoting.RemoteAsk(ctx, from, addr, new(testpb.TestReply), time.Minute)

		require.NoError(t, err)
		require.NotNil(t, actual)
		reply, ok := actual.(*testpb.Reply)
		require.True(t, ok)

		expected := new(testpb.Reply)
		assert.True(t, proto.Equal(expected, reply))

		remoting.Close()
		t.Cleanup(
			func() {
				err = sys.Stop(ctx)
				assert.NoError(t, err)
			},
		)
	})
	t.Run("With mismatched remote address", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger
		ports := dynaport.Get(1)
		remotingPort := ports[0]
		host := "127.0.0.1"

		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		require.NoError(t, err)

		require.NoError(t, sys.Start(ctx))
		pause.For(time.Second)

		// Put the mismatch in the request body; do not mutate remoteHostPort
		// while remoting workers may read it.
		as := sys.(*actorSystem)
		resp, err := as.remoteSpawnHandler(ctx, nullConn, internalpb.RemoteSpawnRequest_builder{
			Host:      "10.0.0.1",
			Port:      int32(as.Port()),
			ActorName: uuid.NewString(),
			ActorType: "actor.mockexchanger",
		}.Build())
		require.NoError(t, err)
		requireProtoError(t, resp, internalpb.Code_CODE_INVALID_ARGUMENT)
		assert.Contains(t, resp.(*internalpb.Error).GetMessage(), gerrors.ErrInvalidHost.Error())

		t.Cleanup(func() { assert.NoError(t, sys.Stop(ctx)) })
	})
	t.Run("When Spawn failed", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		ports := dynaport.Get(1)
		remotingPort := ports[0]
		host := "127.0.0.1"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// register dependencies
		dependency := NewMockDependency("test", "test", "test")
		err = sys.Inject(dependency)
		require.NoError(t, err)

		// create an actor implementation and register it
		actor := &MockPreStartFailingActor{}
		actorName := uuid.NewString()

		remoting := remoteclient.NewClient()
		// fetching the address of the that actor should return nil address
		addr, err := remoting.RemoteLookup(ctx, sys.Host(), sys.Port(), actorName)
		require.NoError(t, err)
		require.True(t, addr.Equals(address.NoSender()))

		// register the actor
		err = sys.Register(ctx, actor)
		require.NoError(t, err)

		// spawn the remote actor
		request := &remote.SpawnRequest{
			Name:           actorName,
			Kind:           types.Name(actor),
			Singleton:      nil,
			Relocatable:    false,
			EnableStashing: true,
			Dependencies:   []extension.Dependency{dependency},
		}
		_, err = remoting.RemoteSpawn(ctx, host, remotingPort, request)
		require.Error(t, err)

		remoting.Close()
		t.Cleanup(
			func() {
				err = sys.Stop(ctx)
				assert.NoError(t, err)
			},
		)
	})
	t.Run("With unregistered dependency", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		ports := dynaport.Get(1)
		remotingPort := ports[0]
		host := "127.0.0.1"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// register dependencies
		dependency := NewMockDependency("test", "test", "test")
		err = sys.Inject(dependency)
		require.NoError(t, err)

		// create an actor implementation and register it
		actor := &MockExchanger{}
		actorName := uuid.NewString()

		remoting := remoteclient.NewClient()
		// fetching the address of the that actor should return nil address
		addr, err := remoting.RemoteLookup(ctx, sys.Host(), int(sys.Port()), actorName)
		require.NoError(t, err)
		require.True(t, addr.Equals(address.NoSender()))

		// register the actor
		err = sys.Register(ctx, actor)
		require.NoError(t, err)

		// spawn the remote actor
		request := &remote.SpawnRequest{
			Name:           actorName,
			Kind:           "actor.mockexchanger",
			Singleton:      nil,
			Relocatable:    false,
			EnableStashing: false,
			Dependencies:   []extension.Dependency{new(MockDependency)},
		}
		_, err = remoting.RemoteSpawn(ctx, host, remotingPort, request)
		require.Error(t, err)

		remoting.Close()
		err = sys.Stop(ctx)
		require.NoError(t, err)
	})
	t.Run("When actor not registered", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		ports := dynaport.Get(1)
		remotingPort := ports[0]
		host := "127.0.0.1"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// create an actor implementation and register it
		actorName := uuid.NewString()

		remoting := remoteclient.NewClient()
		// fetching the address of the that actor should return nil address
		addr, err := remoting.RemoteLookup(ctx, sys.Host(), int(sys.Port()), actorName)
		require.NoError(t, err)
		require.True(t, addr.Equals(address.NoSender()))

		// spawn the remote actor
		request := &remote.SpawnRequest{
			Name:        actorName,
			Kind:        "actor.mockexchanger",
			Singleton:   nil,
			Relocatable: false,
		}
		_, err = remoting.RemoteSpawn(ctx, sys.Host(), int(sys.Port()), request)
		require.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrTypeNotRegistered)

		t.Cleanup(
			func() {
				err = sys.Stop(ctx)
				assert.NoError(t, err)
			},
		)
	})
	t.Run("When registered type is not an actor", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger
		ports := dynaport.Get(1)
		remotingPort := ports[0]
		host := "127.0.0.1"

		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		require.NoError(t, err)

		require.NoError(t, sys.Start(ctx))

		actual := sys.(*actorSystem)
		actual.locker.Lock()
		actual.registry.Register(new(MockUnimplementedActor))
		actual.locker.Unlock()

		remoting := remoteclient.NewClient()
		t.Cleanup(remoting.Close)

		request := &remote.SpawnRequest{
			Name: uuid.NewString(),
			Kind: types.Name(new(MockUnimplementedActor)),
		}

		_, err = remoting.RemoteSpawn(ctx, host, remotingPort, request)
		require.Error(t, err)
		assert.ErrorContains(t, err, gerrors.ErrInstanceNotAnActor.Error())

		t.Cleanup(func() { assert.NoError(t, sys.Stop(ctx)) })
	})
	t.Run("With dependencies marshaling failure", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger
		ports := dynaport.Get(1)
		remotingPort := ports[0]
		host := "127.0.0.1"

		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		require.NoError(t, err)

		require.NoError(t, sys.Start(ctx))

		actual := sys.(*actorSystem)
		actual.locker.Lock()
		actual.registry.Register(new(MockActor))
		actual.locker.Unlock()

		remoting := remoteclient.NewClient()
		t.Cleanup(remoting.Close)

		mockedErr := errors.New("failed to marshal dependency")
		dependency := &MockFailingDependency{
			err: mockedErr,
		}

		request := &remote.SpawnRequest{
			Name: uuid.NewString(),
			Kind: types.Name(new(MockActor)),
			Dependencies: []extension.Dependency{
				dependency,
			},
		}

		_, err = remoting.RemoteSpawn(ctx, host, remotingPort, request)
		require.Error(t, err)
		assert.ErrorIs(t, err, mockedErr)

		t.Cleanup(func() { assert.NoError(t, sys.Stop(ctx)) })
	})
	t.Run("With dependency reflection failure", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger
		ports := dynaport.Get(1)
		remotingPort := ports[0]
		host := "127.0.0.1"

		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		require.NoError(t, err)

		require.NoError(t, sys.Start(ctx))
		t.Cleanup(func() { assert.NoError(t, sys.Stop(ctx)) })

		require.NoError(t, sys.Register(ctx, &MockExchanger{}))

		remoting := remoteclient.NewClient()
		t.Cleanup(remoting.Close)
		role := "role"

		request := &remote.SpawnRequest{
			Name: "actorName",
			Kind: "actor.mockexchanger",
			Role: &role,
			Dependencies: []extension.Dependency{
				NewMockDependency("dep-id", "test", "test"),
			},
		}

		_, err = remoting.RemoteSpawn(ctx, host, remotingPort, request)
		require.Error(t, err)
		assert.ErrorContains(t, err, gerrors.ErrDependencyTypeNotRegistered.Error())
	})
	t.Run("When remoting is not available", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		ports := dynaport.Get(1)
		remotingPort := ports[0]
		host := "127.0.0.1"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// create an actor implementation and register it
		actorName := uuid.NewString()
		remoting := remoteclient.NewClient()
		// spawn the remote actor
		request := &remote.SpawnRequest{
			Name:        actorName,
			Kind:        "actor.mockexchanger",
			Singleton:   nil,
			Relocatable: false,
		}
		_, err = remoting.RemoteSpawn(ctx, host, remotingPort, request)
		require.Error(t, err)

		t.Cleanup(
			func() {
				err = sys.Stop(ctx)
				assert.NoError(t, err)
			},
		)
	})
	t.Run("When remoting is not enabled", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		ports := dynaport.Get(1)
		remotingPort := ports[0]
		host := "127.0.0.1"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// let us disable remoting
		actorsSystem := sys.(*actorSystem)
		actorsSystem.remotingEnabled.Store(false)

		// create an actor implementation and register it
		actorName := uuid.NewString()
		remoting := remoteclient.NewClient()
		// spawn the remote actor
		request := &remote.SpawnRequest{
			Name:        actorName,
			Kind:        "actor.mockexchanger",
			Singleton:   nil,
			Relocatable: false,
		}
		_, err = remoting.RemoteSpawn(ctx, host, remotingPort, request)
		require.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrRemotingDisabled)

		t.Cleanup(
			func() {
				err = sys.Stop(ctx)
				assert.NoError(t, err)
			},
		)
	})
	t.Run("When TLS enabled", func(t *testing.T) {
		// create the context
		ctx := context.TODO()

		// load the TLS test fixtures
		info, err := tlstest.Load("../test/data/certs")
		require.NoError(t, err)
		// the remoting client sets no server name on the connection, which
		// certificate verification requires
		info.ClientConfig.InsecureSkipVerify = true

		serverConfig := info.ServerConfig
		clientConfig := info.ClientConfig
		serverConfig.NextProtos = []string{"h2", "http/1.1"}
		clientConfig.NextProtos = []string{"h2", "http/1.1"}

		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		ports := dynaport.Get(1)
		remotingPort := ports[0]
		host := "127.0.0.1"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort, remote.WithTLS(&gtls.Info{
				ClientConfig: clientConfig,
				ServerConfig: serverConfig,
			}))),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// create an actor implementation and register it
		actor := &MockExchanger{}
		actorName := uuid.NewString()

		remoting := remoteclient.NewClient(remoteclient.WithClientTLS(clientConfig))
		// fetching the address of the that actor should return nil address
		addr, err := remoting.RemoteLookup(ctx, sys.Host(), int(sys.Port()), actorName)
		require.NoError(t, err)
		require.NotNil(t, addr)
		require.True(t, addr.Equals(address.NoSender()))

		// register the actor
		err = sys.Register(ctx, actor)
		require.NoError(t, err)

		// spawn the remote actor
		request := &remote.SpawnRequest{
			Name:        actorName,
			Kind:        "actor.mockexchanger",
			Singleton:   nil,
			Relocatable: false,
		}
		_, err = remoting.RemoteSpawn(ctx, host, remotingPort, request)
		require.NoError(t, err)

		// re-fetching the address of the actor should return not nil address after start
		addr, err = remoting.RemoteLookup(ctx, host, remotingPort, actorName)
		require.NoError(t, err)
		require.NotNil(t, addr)

		from := address.NoSender()
		// send the message to exchanger actor one using remote messaging
		actual, err := remoting.RemoteAsk(ctx, from, addr, new(testpb.TestReply), time.Minute)

		require.NoError(t, err)
		require.NotNil(t, actual)
		reply, ok := actual.(*testpb.Reply)
		require.True(t, ok)

		expected := new(testpb.Reply)
		assert.True(t, proto.Equal(expected, reply))

		remoting.Close()
		t.Cleanup(
			func() {
				err = sys.Stop(ctx)
				assert.NoError(t, err)
			},
		)
	})
	t.Run("When request is invalid", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		ports := dynaport.Get(1)
		remotingPort := ports[0]
		host := "127.0.0.1"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// create an actor implementation and register it
		actor := &MockExchanger{}
		actorName := uuid.NewString()

		remoting := remoteclient.NewClient()
		// fetching the address of the that actor should return nil address
		addr, err := remoting.RemoteLookup(ctx, sys.Host(), int(sys.Port()), actorName)
		require.NoError(t, err)
		require.True(t, addr.Equals(address.NoSender()))

		// register the actor
		err = sys.Register(ctx, actor)
		require.NoError(t, err)

		// spawn the remote actor
		request := &remote.SpawnRequest{
			Name:        "",
			Kind:        "actor.mockexchanger",
			Singleton:   nil,
			Relocatable: false,
		}
		_, err = remoting.RemoteSpawn(ctx, host, remotingPort, request)
		require.Error(t, err)

		remoting.Close()
		err = sys.Stop(ctx)
		assert.NoError(t, err)
	})
	t.Run("When actor name is reserved", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		ports := dynaport.Get(1)
		remotingPort := ports[0]
		host := "127.0.0.1"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// register dependencies
		dependency := NewMockDependency("test", "test", "test")
		err = sys.Inject(dependency)
		require.NoError(t, err)

		actorName := "GoAktXYZ"

		remoting := remoteclient.NewClient()
		// spawn the remote actor
		request := &remote.SpawnRequest{
			Name:           actorName,
			Kind:           "actor.mockexchanger",
			Singleton:      nil,
			Relocatable:    false,
			EnableStashing: false,
			Dependencies:   []extension.Dependency{dependency},
		}
		_, err = remoting.RemoteSpawn(ctx, host, remotingPort, request)
		require.Error(t, err)

		remoting.Close()
		err = sys.Stop(ctx)
		require.NoError(t, err)
	})
	t.Run("With Brotli compression", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		ports := dynaport.Get(1)
		remotingPort := ports[0]
		host := "127.0.0.1"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort,
				remote.WithCompression(remote.BrotliCompression))),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// register dependencies
		dependency := NewMockDependency("test", "test", "test")
		err = sys.Inject(dependency)
		require.NoError(t, err)

		// create an actor implementation and register it
		actor := &MockExchanger{}
		actorName := uuid.NewString()

		remoting := remoteclient.NewClient(remoteclient.WithClientCompression(remote.BrotliCompression))
		// fetching the address of the that actor should return nil address
		addr, err := remoting.RemoteLookup(ctx, sys.Host(), int(sys.Port()), actorName)
		require.NoError(t, err)
		require.True(t, addr.Equals(address.NoSender()))

		// register the actor
		err = sys.Register(ctx, actor)
		require.NoError(t, err)

		// spawn the remote actor
		request := &remote.SpawnRequest{
			Name:           actorName,
			Kind:           "actor.mockexchanger",
			Singleton:      nil,
			Relocatable:    false,
			EnableStashing: false,
			Dependencies:   []extension.Dependency{dependency},
		}
		_, err = remoting.RemoteSpawn(ctx, host, remotingPort, request)
		require.NoError(t, err)

		// re-fetching the address of the actor should return not nil address after start
		addr, err = remoting.RemoteLookup(ctx, host, remotingPort, actorName)
		require.NoError(t, err)
		require.NotNil(t, addr)

		from := address.NoSender()
		// send the message to exchanger actor one using remote messaging
		reply, err := remoting.RemoteAsk(ctx, from, addr, new(testpb.TestReply), time.Minute)

		require.NoError(t, err)
		require.NotNil(t, reply)
		actual, ok := reply.(*testpb.Reply)
		require.True(t, ok)

		expected := new(testpb.Reply)
		assert.True(t, proto.Equal(expected, actual))

		remoting.Close()
		t.Cleanup(
			func() {
				err = sys.Stop(ctx)
				assert.NoError(t, err)
			},
		)
	})
	t.Run("With Zstandard compression", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		ports := dynaport.Get(1)
		remotingPort := ports[0]
		host := "127.0.0.1"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort,
				remote.WithCompression(remote.ZstdCompression))),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// register dependencies
		dependency := NewMockDependency("test", "test", "test")
		err = sys.Inject(dependency)
		require.NoError(t, err)

		// create an actor implementation and register it
		actor := &MockExchanger{}
		actorName := uuid.NewString()

		remoting := remoteclient.NewClient(remoteclient.WithClientCompression(remote.ZstdCompression))
		// fetching the address of the that actor should return nil address
		addr, err := remoting.RemoteLookup(ctx, sys.Host(), int(sys.Port()), actorName)
		require.NoError(t, err)
		require.True(t, addr.Equals(address.NoSender()))

		// register the actor
		err = sys.Register(ctx, actor)
		require.NoError(t, err)

		// spawn the remote actor
		request := &remote.SpawnRequest{
			Name:           actorName,
			Kind:           "actor.mockexchanger",
			Singleton:      nil,
			Relocatable:    false,
			EnableStashing: false,
			Dependencies:   []extension.Dependency{dependency},
		}
		_, err = remoting.RemoteSpawn(ctx, host, remotingPort, request)
		require.NoError(t, err)

		// re-fetching the address of the actor should return not nil address after start
		addr, err = remoting.RemoteLookup(ctx, host, remotingPort, actorName)
		require.NoError(t, err)
		require.NotNil(t, addr)

		from := address.NoSender()
		// send the message to exchanger actor one using remote messaging
		reply, err := remoting.RemoteAsk(ctx, from, addr, new(testpb.TestReply), time.Minute)

		require.NoError(t, err)
		require.NotNil(t, reply)
		actual, ok := reply.(*testpb.Reply)
		require.True(t, ok)

		expected := new(testpb.Reply)
		assert.True(t, proto.Equal(expected, actual))

		remoting.Close()
		t.Cleanup(
			func() {
				err = sys.Stop(ctx)
				assert.NoError(t, err)
			},
		)
	})
	t.Run("With Gzip compression", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		ports := dynaport.Get(1)
		remotingPort := ports[0]
		host := "127.0.0.1"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort,
				remote.WithCompression(remote.GzipCompression))),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// register dependencies
		dependency := NewMockDependency("test", "test", "test")
		err = sys.Inject(dependency)
		require.NoError(t, err)

		// create an actor implementation and register it
		actor := &MockExchanger{}
		actorName := uuid.NewString()

		remoting := remoteclient.NewClient(remoteclient.WithClientCompression(remote.GzipCompression))
		// fetching the address of the that actor should return nil address
		addr, err := remoting.RemoteLookup(ctx, sys.Host(), int(sys.Port()), actorName)
		require.NoError(t, err)
		require.True(t, addr.Equals(address.NoSender()))

		// register the actor
		err = sys.Register(ctx, actor)
		require.NoError(t, err)

		// spawn the remote actor
		request := &remote.SpawnRequest{
			Name:           actorName,
			Kind:           "actor.mockexchanger",
			Singleton:      nil,
			Relocatable:    false,
			EnableStashing: false,
			Dependencies:   []extension.Dependency{dependency},
		}
		_, err = remoting.RemoteSpawn(ctx, host, remotingPort, request)
		require.NoError(t, err)

		// re-fetching the address of the actor should return not nil address after start
		addr, err = remoting.RemoteLookup(ctx, host, remotingPort, actorName)
		require.NoError(t, err)
		require.NotNil(t, addr)

		from := address.NoSender()
		// send the message to exchanger actor one using remote messaging
		reply, err := remoting.RemoteAsk(ctx, from, addr, new(testpb.TestReply), time.Minute)

		require.NoError(t, err)
		require.NotNil(t, reply)
		actual, ok := reply.(*testpb.Reply)
		require.True(t, ok)

		expected := new(testpb.Reply)
		assert.True(t, proto.Equal(expected, actual))

		remoting.Close()
		t.Cleanup(
			func() {
				err = sys.Stop(ctx)
				assert.NoError(t, err)
			},
		)
	})
}

func TestRemotingReinstate(t *testing.T) {
	t.Run("When remoting is not enabled", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "0.0.0.0"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		// let us disable remoting
		actorsSystem := sys.(*actorSystem)
		actorsSystem.remotingEnabled.Store(false)

		remoting := remoteclient.NewClient()
		// create a test actor
		actorName := "test"

		err = remoting.RemoteReinstate(ctx, sys.Host(), int(sys.Port()), actorName)
		require.Error(t, err)

		remoting.Close()
		require.NoError(t, sys.Stop(ctx))
	})
	t.Run("With mismatched remote address", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "127.0.0.1"

		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		require.NoError(t, err)

		require.NoError(t, sys.Start(ctx))
		pause.For(time.Second)

		// Put the mismatch in the request body; do not mutate remoteHostPort
		// while remoting workers may read it.
		as := sys.(*actorSystem)
		resp, err := as.remoteReinstateHandler(ctx, nullConn, internalpb.RemoteReinstateRequest_builder{
			Host: "10.0.0.1",
			Port: int32(as.Port()),
			Name: "test",
		}.Build())
		require.NoError(t, err)
		requireProtoError(t, resp, internalpb.Code_CODE_INVALID_ARGUMENT)
		assert.Contains(t, resp.(*internalpb.Error).GetMessage(), gerrors.ErrInvalidHost.Error())

		t.Cleanup(func() { assert.NoError(t, sys.Stop(ctx)) })
	})
	t.Run("When remoting is enabled", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "0.0.0.0"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		require.NoError(t, err)

		pause.For(time.Second)

		// create a test actor
		actorName := "test"
		actor := NewMockActor()
		pid, err := sys.Spawn(ctx, actorName, actor)
		require.NoError(t, err)
		require.NotNil(t, pid)

		pause.For(time.Second)

		// suspend the actor
		pid.suspend("test")

		require.False(t, pid.IsRunning())
		require.True(t, pid.IsSuspended())

		remoting := remoteclient.NewClient()

		err = remoting.RemoteReinstate(ctx, sys.Host(), int(sys.Port()), actorName)
		require.NoError(t, err)

		pause.For(time.Second)

		require.True(t, pid.IsRunning())
		require.False(t, pid.IsSuspended())

		remoting.Close()
		err = sys.Stop(ctx)
		require.NoError(t, err)
	})
	t.Run("When actor name is reserved", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "0.0.0.0"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		require.NoError(t, err)

		pause.For(time.Second)

		// create a test actor
		actorName := "GoAktXYZ"
		remoting := remoteclient.NewClient()

		err = remoting.RemoteReinstate(ctx, sys.Host(), int(sys.Port()), actorName)
		require.Error(t, err)

		remoting.Close()
		err = sys.Stop(ctx)
		require.NoError(t, err)
	})
	t.Run("When actor is not found returns no error", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "0.0.0.0"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		require.NoError(t, err)

		pause.For(time.Second)

		// create a test actor
		actorName := "actorName"
		remoting := remoteclient.NewClient()

		err = remoting.RemoteReinstate(ctx, sys.Host(), int(sys.Port()), actorName)
		require.NoError(t, err)

		remoting.Close()
		err = sys.Stop(ctx)
		require.NoError(t, err)
	})
	t.Run("With Brotli compression", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "0.0.0.0"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort,
				remote.WithCompression(remote.BrotliCompression))),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		// let us disable remoting
		actorsSystem := sys.(*actorSystem)
		actorsSystem.remotingEnabled.Store(false)

		remoting := remoteclient.NewClient(remoteclient.WithClientCompression(remote.BrotliCompression))
		// create a test actor
		actorName := "test"

		err = remoting.RemoteReinstate(ctx, sys.Host(), int(sys.Port()), actorName)
		require.Error(t, err)

		remoting.Close()
		require.NoError(t, sys.Stop(ctx))
	})
	t.Run("With Zstandard compression", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "0.0.0.0"

		// create the actor system
		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort,
				remote.WithCompression(remote.ZstdCompression))),
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		// let us disable remoting
		actorsSystem := sys.(*actorSystem)
		actorsSystem.remotingEnabled.Store(false)

		remoting := remoteclient.NewClient(remoteclient.WithClientCompression(remote.ZstdCompression))
		// create a test actor
		actorName := "test"

		err = remoting.RemoteReinstate(ctx, sys.Host(), int(sys.Port()), actorName)
		require.Error(t, err)

		remoting.Close()
		require.NoError(t, sys.Stop(ctx))
	})
}

func TestPutActorOnCluster(t *testing.T) {
	ctx := context.Background()

	newTestPID := func(system *actorSystem, name string) *PID {
		addr := address.New(name, system.name, "127.0.0.1", int(system.remoteConfig.BindPort()))
		pid := &PID{
			actor:        NewMockActor(),
			address:      addr,
			path:         newPath(addr),
			dependencies: xsync.NewMap[string, extension.Dependency](),
			actorSystem:  system,
		}
		pid.setState(runningState, true)
		return pid
	}

	t.Run("singleton publishes its registry record", func(t *testing.T) {
		clusterMock := new(mockscluster.Cluster)
		system := newReplicationSystem(clusterMock)

		pid := newTestPID(system, "singleton")
		pid.attachCompanion().singletonSpec = &singletonSpec{
			SpawnTimeout: time.Second,
			WaitInterval: 500 * time.Millisecond,
			MaxRetries:   int32(3),
		}
		pid.setState(singletonState, true)

		clusterMock.EXPECT().PutActor(mock.Anything, mock.Anything).Return(nil).Once()

		require.NoError(t, system.putActorOnCluster(ctx, pid))
		clusterMock.AssertExpectations(t)
	})

	t.Run("PutActor failure is returned", func(t *testing.T) {
		clusterMock := new(mockscluster.Cluster)
		system := newReplicationSystem(clusterMock)

		pid := newTestPID(system, "regular")
		clusterMock.EXPECT().PutActor(mock.Anything, mock.Anything).Return(assert.AnError).Once()

		err := system.putActorOnCluster(ctx, pid)
		require.Error(t, err)
		assert.ErrorIs(t, err, assert.AnError)
		clusterMock.AssertExpectations(t)
	})

	t.Run("name owned by another incarnation returns ErrActorAlreadyExists", func(t *testing.T) {
		clusterMock := new(mockscluster.Cluster)
		system := newReplicationSystem(clusterMock)

		pid := newTestPID(system, "claimed")
		clusterMock.EXPECT().PutActor(mock.Anything, mock.Anything).Return(cluster.ErrActorAlreadyExists).Once()
		// the holder is a live member, so the name stays taken
		clusterMock.EXPECT().GetActor(mock.Anything, "claimed").Return(departedWireActor("claimed", "live"), nil).Once()
		clusterMock.EXPECT().Members(mock.Anything).Return(liveHolderMembers(), nil).Once()

		err := system.putActorOnCluster(ctx, pid)
		require.ErrorIs(t, err, gerrors.ErrActorAlreadyExists)
		clusterMock.AssertExpectations(t)
		clusterMock.AssertNotCalled(t, "RemoveActor", mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("singleton with role publishes its registry record", func(t *testing.T) {
		clusterMock := new(mockscluster.Cluster)
		system := newReplicationSystem(clusterMock)

		pid := newTestPID(system, "role-singleton")
		pid.attachCompanion().singletonSpec = &singletonSpec{
			SpawnTimeout: time.Second,
			WaitInterval: 500 * time.Millisecond,
			MaxRetries:   int32(3),
		}
		pid.attachCompanion().role = new("worker")
		pid.setState(singletonState, true)

		clusterMock.EXPECT().PutActor(mock.Anything, mock.Anything).Return(nil).Once()

		require.NoError(t, system.putActorOnCluster(ctx, pid))
		clusterMock.AssertExpectations(t)
	})

	t.Run("system actors are never published", func(t *testing.T) {
		clusterMock := new(mockscluster.Cluster)
		system := newReplicationSystem(clusterMock)

		pid := newTestPID(system, reservedNames[deathWatchType])
		require.NoError(t, system.putActorOnCluster(ctx, pid))
		clusterMock.AssertNotCalled(t, "PutActor", mock.Anything, mock.Anything)
	})

	t.Run("no-op when clustering is disabled", func(t *testing.T) {
		clusterMock := new(mockscluster.Cluster)
		system := newReplicationSystem(clusterMock)
		system.clusterEnabled.Store(false)

		pid := newTestPID(system, "no-cluster")
		require.NoError(t, system.putActorOnCluster(ctx, pid))
		clusterMock.AssertNotCalled(t, "PutActor", mock.Anything, mock.Anything)
	})

	t.Run("name held by a departed node is written over", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)

		pid := newTestPID(system, "orphaned")
		clusterMock.EXPECT().PutActor(mock.Anything, mock.Anything).Return(cluster.ErrActorAlreadyExists).Once()
		clusterMock.EXPECT().GetActor(mock.Anything, "orphaned").Return(departedWireActor("orphaned", "dead"), nil).Once()
		clusterMock.EXPECT().Members(mock.Anything).Return(nil, nil).Once()
		clusterMock.EXPECT().ReplaceActor(mock.Anything, mock.Anything, "dead").Return(nil).Once()

		require.NoError(t, system.putActorOnCluster(ctx, pid))
	})

	t.Run("name freed since the conflict is claimed", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)

		pid := newTestPID(system, "freed")
		clusterMock.EXPECT().PutActor(mock.Anything, mock.Anything).Return(cluster.ErrActorAlreadyExists).Once()
		clusterMock.EXPECT().GetActor(mock.Anything, "freed").Return(nil, cluster.ErrActorNotFound).Once()
		clusterMock.EXPECT().PutActor(mock.Anything, mock.Anything).Return(nil).Once()

		require.NoError(t, system.putActorOnCluster(ctx, pid))
	})

	t.Run("name held by a live member keeps the conflict", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)

		pid := newTestPID(system, "held")
		clusterMock.EXPECT().PutActor(mock.Anything, mock.Anything).Return(cluster.ErrActorAlreadyExists).Once()
		clusterMock.EXPECT().GetActor(mock.Anything, "held").Return(departedWireActor("held", "live"), nil).Once()
		clusterMock.EXPECT().Members(mock.Anything).Return(liveHolderMembers(), nil).Once()

		err := system.putActorOnCluster(ctx, pid)
		require.ErrorIs(t, err, gerrors.ErrActorAlreadyExists)
	})

	t.Run("a claim that cannot be resolved keeps the conflict", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)

		pid := newTestPID(system, "unreadable")
		clusterMock.EXPECT().PutActor(mock.Anything, mock.Anything).Return(cluster.ErrActorAlreadyExists).Once()
		clusterMock.EXPECT().GetActor(mock.Anything, "unreadable").Return(nil, assert.AnError).Once()

		err := system.putActorOnCluster(ctx, pid)
		require.ErrorIs(t, err, gerrors.ErrActorAlreadyExists)
	})

	t.Run("a name taken by another incarnation in between is reported", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)

		pid := newTestPID(system, "contended")
		clusterMock.EXPECT().PutActor(mock.Anything, mock.Anything).Return(cluster.ErrActorAlreadyExists).Once()
		clusterMock.EXPECT().GetActor(mock.Anything, "contended").Return(departedWireActor("contended", "dead"), nil).Once()
		clusterMock.EXPECT().Members(mock.Anything).Return(nil, nil).Once()
		clusterMock.EXPECT().ReplaceActor(mock.Anything, mock.Anything, "dead").Return(cluster.ErrActorAlreadyExists).Once()

		err := system.putActorOnCluster(ctx, pid)
		require.ErrorIs(t, err, gerrors.ErrActorAlreadyExists)
	})

	t.Run("a write-over failure other than a conflict is returned as it is", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)

		pid := newTestPID(system, "unwritable")
		clusterMock.EXPECT().PutActor(mock.Anything, mock.Anything).Return(cluster.ErrActorAlreadyExists).Once()
		clusterMock.EXPECT().GetActor(mock.Anything, "unwritable").Return(departedWireActor("unwritable", "dead"), nil).Once()
		clusterMock.EXPECT().Members(mock.Anything).Return(nil, nil).Once()
		clusterMock.EXPECT().ReplaceActor(mock.Anything, mock.Anything, "dead").Return(assert.AnError).Once()

		err := system.putActorOnCluster(ctx, pid)
		require.ErrorIs(t, err, assert.AnError)
		require.NotErrorIs(t, err, gerrors.ErrActorAlreadyExists)
	})
}

// departedWireActor returns the registry record of a top-level actor hosted on
// the remoting endpoint 127.0.0.2:7000 of a node that newReplicationSystem
// does not run, under the given incarnation.
func departedWireActor(name, incarnation string) *internalpb.Actor {
	return internalpb.Actor_builder{
		Address:       address.New(name, "test-replication", "127.0.0.2", 7000).String(),
		IncarnationId: incarnation,
	}.Build()
}

// liveHolderMembers returns a membership in which the node hosting
// departedWireActor records is alive.
func liveHolderMembers() []*cluster.Peer {
	return []*cluster.Peer{{Host: "127.0.0.2", PeersPort: 9000, RemotingPort: 7000}}
}

func TestDepartedClaim(t *testing.T) {
	ctx := context.Background()
	const name = "worker"

	t.Run("a free name is reported free with no record", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		clusterMock.EXPECT().GetActor(mock.Anything, name).Return(nil, cluster.ErrActorNotFound).Once()

		stale, free, err := system.departedClaim(ctx, name)
		require.NoError(t, err)
		assert.True(t, free)
		assert.Nil(t, stale)
	})

	t.Run("a name held by a departed node is free with its record", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		record := departedWireActor(name, "dead")
		clusterMock.EXPECT().GetActor(mock.Anything, name).Return(record, nil).Once()
		clusterMock.EXPECT().Members(mock.Anything).Return(nil, nil).Once()

		stale, free, err := system.departedClaim(ctx, name)
		require.NoError(t, err)
		assert.True(t, free)
		assert.Same(t, record, stale)
	})

	t.Run("a name held by a live member is taken", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		clusterMock.EXPECT().GetActor(mock.Anything, name).Return(departedWireActor(name, "live"), nil).Once()
		clusterMock.EXPECT().Members(mock.Anything).Return(liveHolderMembers(), nil).Once()

		stale, free, err := system.departedClaim(ctx, name)
		require.NoError(t, err)
		assert.False(t, free)
		assert.Nil(t, stale)
	})

	t.Run("a singleton claim is never taken over", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		singleton := departedWireActor(name, "dead")
		singleton.SetSingleton(internalpb.SingletonSpec_builder{MaxRetries: 1}.Build())
		clusterMock.EXPECT().GetActor(mock.Anything, name).Return(singleton, nil).Once()

		stale, free, err := system.departedClaim(ctx, name)
		require.NoError(t, err)
		assert.False(t, free)
		assert.Nil(t, stale)
	})

	t.Run("a name held by this node is taken while a local actor holds it", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		addr := address.New(name, system.name, system.Host(), system.Port())
		local := &PID{address: addr, path: newPath(addr), actorSystem: system}
		require.NoError(t, system.actors.addRootNode(local))
		own := internalpb.Actor_builder{Address: addr.String(), IncarnationId: local.incarnationID()}.Build()
		clusterMock.EXPECT().GetActor(mock.Anything, name).Return(own, nil).Once()

		stale, free, err := system.departedClaim(ctx, name)
		require.NoError(t, err)
		assert.False(t, free)
		assert.Nil(t, stale)
	})

	t.Run("a name held by this node for another incarnation is free with its record", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		// the local actor is a new incarnation whose spawn is publishing over
		// the record a stopped one left
		addr := address.New(name, system.name, system.Host(), system.Port())
		require.NoError(t, system.actors.addRootNode(&PID{address: addr, path: newPath(addr), actorSystem: system}))
		own := internalpb.Actor_builder{Address: addr.String(), IncarnationId: "stopped"}.Build()
		clusterMock.EXPECT().GetActor(mock.Anything, name).Return(own, nil).Once()

		stale, free, err := system.departedClaim(ctx, name)
		require.NoError(t, err)
		assert.True(t, free)
		assert.Same(t, own, stale)
	})

	t.Run("a name held by this node with no local actor is free with its record", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		// a stopped incarnation whose record the death watch has not removed yet
		own := internalpb.Actor_builder{
			Address:       address.New(name, system.name, system.Host(), system.Port()).String(),
			IncarnationId: "stopped",
		}.Build()
		clusterMock.EXPECT().GetActor(mock.Anything, name).Return(own, nil).Once()

		stale, free, err := system.departedClaim(ctx, name)
		require.NoError(t, err)
		assert.True(t, free)
		assert.Same(t, own, stale)
	})

	t.Run("a failed membership read reports the name as taken", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		clusterMock.EXPECT().GetActor(mock.Anything, name).Return(departedWireActor(name, "dead"), nil).Once()
		clusterMock.EXPECT().Members(mock.Anything).Return(nil, assert.AnError).Once()

		stale, free, err := system.departedClaim(ctx, name)
		require.NoError(t, err)
		assert.False(t, free)
		assert.Nil(t, stale)
	})

	t.Run("a failed read is returned", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		clusterMock.EXPECT().GetActor(mock.Anything, name).Return(nil, assert.AnError).Once()

		stale, free, err := system.departedClaim(ctx, name)
		require.ErrorIs(t, err, assert.AnError)
		assert.False(t, free)
		assert.Nil(t, stale)
	})

	t.Run("a record with an unparseable address is an error", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		malformed := internalpb.Actor_builder{Address: "not-an-address", IncarnationId: "dead"}.Build()
		clusterMock.EXPECT().GetActor(mock.Anything, name).Return(malformed, nil).Once()

		stale, free, err := system.departedClaim(ctx, name)
		require.Error(t, err)
		assert.False(t, free)
		assert.Nil(t, stale)
	})
}

func TestCheckOrdinarySpawnPreconditions(t *testing.T) {
	ctx := context.Background()
	const name = "worker"

	t.Run("a free name passes without a record read", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		clusterMock.EXPECT().ActorExists(mock.Anything, name).Return(false, nil).Once()

		require.NoError(t, system.checkOrdinarySpawnPreconditions(ctx, name))
	})

	t.Run("a name held by a departed node passes without a registry write", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		clusterMock.EXPECT().ActorExists(mock.Anything, name).Return(true, nil).Once()
		clusterMock.EXPECT().GetActor(mock.Anything, name).Return(departedWireActor(name, "dead"), nil).Once()
		clusterMock.EXPECT().Members(mock.Anything).Return(nil, nil).Once()

		require.NoError(t, system.checkOrdinarySpawnPreconditions(ctx, name))
	})

	t.Run("a name held by a live member is rejected", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		clusterMock.EXPECT().ActorExists(mock.Anything, name).Return(true, nil).Once()
		clusterMock.EXPECT().GetActor(mock.Anything, name).Return(departedWireActor(name, "live"), nil).Once()
		clusterMock.EXPECT().Members(mock.Anything).Return(liveHolderMembers(), nil).Once()

		err := system.checkOrdinarySpawnPreconditions(ctx, name)
		require.ErrorIs(t, err, gerrors.ErrActorAlreadyExists)
	})

	t.Run("a lookup failure is returned", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		clusterMock.EXPECT().ActorExists(mock.Anything, name).Return(false, assert.AnError).Once()

		err := system.checkOrdinarySpawnPreconditions(ctx, name)
		require.ErrorIs(t, err, assert.AnError)
	})

	t.Run("a claim that cannot be resolved keeps the conflict", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		clusterMock.EXPECT().ActorExists(mock.Anything, name).Return(true, nil).Once()
		clusterMock.EXPECT().GetActor(mock.Anything, name).Return(nil, assert.AnError).Once()

		err := system.checkOrdinarySpawnPreconditions(ctx, name)
		require.ErrorIs(t, err, gerrors.ErrActorAlreadyExists)
	})

	t.Run("no-op when clustering is disabled", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.clusterEnabled.Store(false)

		require.NoError(t, system.checkOrdinarySpawnPreconditions(ctx, name))
	})
}

func TestGetActorRecord(t *testing.T) {
	ctx := context.Background()
	const name = "worker"

	// wireActor builds a record of name on the node departedWireActor uses,
	// with the given relocation and singleton flags.
	wireActor := func(relocatable, singleton bool) *internalpb.Actor {
		builder := internalpb.Actor_builder{
			Address:       address.New(name, "test-replication", "127.0.0.2", 7000).String(),
			IncarnationId: uuid.NewString(),
			Relocatable:   relocatable,
		}

		if singleton {
			builder.Singleton = &internalpb.SingletonSpec{}
		}

		return builder.Build()
	}

	t.Run("a non-relocatable record on a departed node is not found", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		clusterMock.EXPECT().GetActor(mock.Anything, name).Return(wireActor(false, false), nil).Twice()
		clusterMock.EXPECT().Members(mock.Anything).Return(nil, nil).Twice()

		pid, err := system.ActorOf(ctx, name)
		require.ErrorIs(t, err, gerrors.ErrActorNotFound)
		require.Nil(t, pid)

		exists, err := system.ActorExists(ctx, name)
		require.NoError(t, err)
		assert.False(t, exists)
	})

	t.Run("a non-relocatable record on a live member is returned", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		clusterMock.EXPECT().GetActor(mock.Anything, name).Return(wireActor(false, false), nil).Twice()
		clusterMock.EXPECT().Members(mock.Anything).Return(liveHolderMembers(), nil).Twice()

		pid, err := system.ActorOf(ctx, name)
		require.NoError(t, err)
		require.NotNil(t, pid)
		assert.True(t, pid.IsRemote())
		assert.Equal(t, "127.0.0.2", pid.getAddress().Host())
		assert.Equal(t, 7000, pid.getAddress().Port())

		exists, err := system.ActorExists(ctx, name)
		require.NoError(t, err)
		assert.True(t, exists)
	})

	t.Run("a member on the same host with another remoting port does not keep the record", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		clusterMock.EXPECT().GetActor(mock.Anything, name).Return(wireActor(false, false), nil).Once()
		clusterMock.EXPECT().Members(mock.Anything).Return([]*cluster.Peer{{Host: "127.0.0.2", PeersPort: 9000, RemotingPort: 7001}}, nil).Once()

		exists, err := system.ActorExists(ctx, name)
		require.NoError(t, err)
		assert.False(t, exists)
	})

	t.Run("a relocatable record on a departed node is returned without a membership read", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		clusterMock.EXPECT().GetActor(mock.Anything, name).Return(wireActor(true, false), nil).Twice()

		pid, err := system.ActorOf(ctx, name)
		require.NoError(t, err)
		require.NotNil(t, pid)
		assert.True(t, pid.IsRemote())

		exists, err := system.ActorExists(ctx, name)
		require.NoError(t, err)
		assert.True(t, exists)
	})

	t.Run("a singleton record on a departed node is returned without a membership read", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		clusterMock.EXPECT().GetActor(mock.Anything, name).Return(wireActor(false, true), nil).Twice()

		pid, err := system.ActorOf(ctx, name)
		require.NoError(t, err)
		require.NotNil(t, pid)
		assert.True(t, pid.IsRemote())

		exists, err := system.ActorExists(ctx, name)
		require.NoError(t, err)
		assert.True(t, exists)
	})

	t.Run("a failed membership read keeps the record", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		clusterMock.EXPECT().GetActor(mock.Anything, name).Return(wireActor(false, false), nil).Twice()
		clusterMock.EXPECT().Members(mock.Anything).Return(nil, assert.AnError).Twice()

		pid, err := system.ActorOf(ctx, name)
		require.NoError(t, err)
		require.NotNil(t, pid)
		assert.True(t, pid.IsRemote())

		exists, err := system.ActorExists(ctx, name)
		require.NoError(t, err)
		assert.True(t, exists)
	})

	t.Run("a registry read failure surfaces from ActorExists", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		clusterMock.EXPECT().GetActor(mock.Anything, name).Return(nil, assert.AnError).Once()

		exists, err := system.ActorExists(ctx, name)
		require.ErrorIs(t, err, assert.AnError)
		assert.False(t, exists)
	})

	t.Run("a nil record is not found", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		clusterMock.EXPECT().GetActor(mock.Anything, name).Return(nil, nil).Once()

		actor, err := system.getActorRecord(ctx, name)
		require.ErrorIs(t, err, cluster.ErrActorNotFound)
		require.Nil(t, actor)
	})

	t.Run("an unparseable record address is returned unchecked", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		record := internalpb.Actor_builder{Address: "not-an-address", IncarnationId: uuid.NewString()}.Build()
		clusterMock.EXPECT().GetActor(mock.Anything, name).Return(record, nil).Once()

		actor, err := system.getActorRecord(ctx, name)
		require.NoError(t, err)
		require.Same(t, record, actor)
	})

	t.Run("the remote lookup handler hides a departed owner", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.remotingEnabled.Store(true)
		clusterMock.EXPECT().GetActor(mock.Anything, name).Return(wireActor(false, false), nil).Once()
		clusterMock.EXPECT().Members(mock.Anything).Return(nil, nil).Once()

		resp, err := system.remoteLookupHandler(ctx, nullConn, internalpb.RemoteLookupRequest_builder{
			Host: "127.0.0.1",
			Port: 8080,
			Name: name,
		}.Build())
		require.NoError(t, err)
		requireProtoError(t, resp, internalpb.Code_CODE_NOT_FOUND)
	})

	t.Run("the remote lookup handler returns a live owner", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.remotingEnabled.Store(true)
		record := wireActor(false, false)
		clusterMock.EXPECT().GetActor(mock.Anything, name).Return(record, nil).Once()
		clusterMock.EXPECT().Members(mock.Anything).Return(liveHolderMembers(), nil).Once()

		resp, err := system.remoteLookupHandler(ctx, nullConn, internalpb.RemoteLookupRequest_builder{
			Host: "127.0.0.1",
			Port: 8080,
			Name: name,
		}.Build())
		require.NoError(t, err)
		lookup, ok := resp.(*internalpb.RemoteLookupResponse)
		require.True(t, ok)
		assert.Equal(t, record.GetAddress(), lookup.GetAddress())
	})
}

func TestCompleteSpawnStopFailureAfterFailedPublication(t *testing.T) {
	// when both the cluster publication and the rollback stop fail, the
	// publication error is returned and the stop failure is only logged
	ctx := context.Background()
	sys, err := NewActorSystem("complete-spawn-rollback", WithLogger(log.DiscardLogger))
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
		_ = actorSystem.Stop(ctx)
	})

	actorName := "rollback-stop-failure"
	clusterMock.EXPECT().ActorExists(mock.Anything, actorName).Return(false, nil).Once()
	clusterMock.EXPECT().PutActor(mock.Anything, mock.Anything).Return(assert.AnError).Once()
	clusterMock.EXPECT().RemoveActor(mock.Anything, actorName, mock.Anything).Return(nil, nil).Maybe()

	// MockPostStop fails its PostStop hook, so the rollback Shutdown errors too
	pid, err := actorSystem.Spawn(ctx, actorName, &MockPostStopFailingActor{})
	require.Error(t, err)
	assert.ErrorIs(t, err, assert.AnError)
	assert.Nil(t, pid)
}

func TestPutGrainOnCluster(t *testing.T) {
	ctx := context.Background()

	newTestGrainPID := func(system *actorSystem, name string) *grainPID {
		identity := &GrainIdentity{kind: "grain.kind", name: name}
		return &grainPID{
			identity:    identity,
			actorSystem: system,
			config:      newGrainConfig(),
		}
	}

	t.Run("PutGrain failure is returned", func(t *testing.T) {
		clusterMock := new(mockscluster.Cluster)
		system := newReplicationSystem(clusterMock)

		grain := newTestGrainPID(system, "grain")
		clusterMock.EXPECT().PutGrain(mock.Anything, mock.Anything).Return(assert.AnError).Once()

		err := system.putGrainOnCluster(ctx, grain)
		require.Error(t, err)
		assert.ErrorIs(t, err, assert.AnError)
		clusterMock.AssertExpectations(t)
	})

	t.Run("system grains are never published", func(t *testing.T) {
		clusterMock := new(mockscluster.Cluster)
		system := newReplicationSystem(clusterMock)

		grain := newTestGrainPID(system, reservedNames[deathWatchType])
		require.NoError(t, system.putGrainOnCluster(ctx, grain))
		clusterMock.AssertNotCalled(t, "PutGrain", mock.Anything, mock.Anything)
	})

	t.Run("no-op when clustering is disabled", func(t *testing.T) {
		clusterMock := new(mockscluster.Cluster)
		system := newReplicationSystem(clusterMock)
		system.clusterEnabled.Store(false)

		grain := newTestGrainPID(system, "no-cluster")
		require.NoError(t, system.putGrainOnCluster(ctx, grain))
		clusterMock.AssertNotCalled(t, "PutGrain", mock.Anything, mock.Anything)
	})
}

func TestCleanupStaleLocalActors(t *testing.T) {
	t.Run("returns nil when clustering disabled", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.actors = newTree()
		system.clusterEnabled.Store(false)
		system.cluster = nil

		require.NoError(t, system.cleanupStaleLocalActors(context.Background()))
	})

	t.Run("returns nil when cluster is nil", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.actors = newTree()
		system.cluster = nil

		require.NoError(t, system.cleanupStaleLocalActors(context.Background()))
	})

	t.Run("returns error when cluster actors lookup fails", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.actors = newTree()

		clusterMock.EXPECT().Actors(mock.Anything, mock.Anything).Return(nil, assert.AnError).Once()

		err := system.cleanupStaleLocalActors(context.Background())
		require.Error(t, err)
		require.ErrorIs(t, err, assert.AnError)
	})

	t.Run("skips non-stale entries and removes stale local actors", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.actors = newTree()

		addPIDNode := func(pid *PID) {
			node := newPidNode(pid)
			indexNode(system.actors, node)
		}

		localAddr := address.New("local", system.name, "127.0.0.1", 8080)
		localPID := &PID{address: localAddr, path: newPath(localAddr), actorSystem: system}
		addPIDNode(localPID)

		staleAddr := address.New("stale", system.name, "127.0.0.1", 8080)
		actors := []*internalpb.Actor{
			internalpb.Actor_builder{Address: "not-a-valid-address"}.Build(),
			internalpb.Actor_builder{Address: address.New("other", "other-system", "127.0.0.1", 8080).String()}.Build(),
			internalpb.Actor_builder{Address: address.New("other-host", system.name, "127.0.0.2", 8080).String()}.Build(),
			internalpb.Actor_builder{Address: address.New("other-port", system.name, "127.0.0.1", 8081).String()}.Build(),
			internalpb.Actor_builder{Address: address.New("GoAktSystemGuardian", system.name, "127.0.0.1", 8080).String()}.Build(),
			internalpb.Actor_builder{Address: localAddr.String()}.Build(),
			internalpb.Actor_builder{Address: staleAddr.String()}.Build(),
		}

		clusterMock.EXPECT().Actors(mock.Anything, mock.Anything).Return(actors, nil).Once()
		clusterMock.EXPECT().RemoveActor(mock.Anything, staleAddr.Name(), mock.Anything).Return(nil, nil).Once()

		require.NoError(t, system.cleanupStaleLocalActors(context.Background()))
	})

	t.Run("leaves a stale record owned by another incarnation", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.actors = newTree()
		buf := &safeBuffer{}
		logger := log.NewSlog(log.DebugLevel, buf)
		system.logger = logger

		// the record read by the scan carries the previous incarnation; by the
		// time it is removed another incarnation owns the name and keeps it
		staleAddr := address.New("stale", system.name, "127.0.0.1", 8080)
		stale := internalpb.Actor_builder{Address: staleAddr.String(), IncarnationId: uuid.NewString()}.Build()
		reowned := internalpb.Actor_builder{Address: staleAddr.String(), IncarnationId: uuid.NewString()}.Build()

		clusterMock.EXPECT().Actors(mock.Anything, mock.Anything).Return([]*internalpb.Actor{stale}, nil).Once()
		clusterMock.EXPECT().RemoveActor(mock.Anything, staleAddr.Name(), stale.GetIncarnationId()).Return(reowned, nil).Once()

		require.NoError(t, system.cleanupStaleLocalActors(context.Background()))
		_ = logger.Flush()
		require.Contains(t, buf.String(), "is owned by another incarnation, leaving its record")
	})

	t.Run("removal failure does not fail cleanup", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.actors = newTree()

		staleAddr := address.New("stale", system.name, "127.0.0.1", 8080)
		actors := []*internalpb.Actor{internalpb.Actor_builder{Address: staleAddr.String()}.Build()}

		clusterMock.EXPECT().Actors(mock.Anything, mock.Anything).Return(actors, nil).Once()
		clusterMock.EXPECT().RemoveActor(mock.Anything, staleAddr.Name(), mock.Anything).Return(nil, assert.AnError).Once()

		require.NoError(t, system.cleanupStaleLocalActors(context.Background()))
	})

	t.Run("removes stale singleton records instead of respawning", func(t *testing.T) {
		// singletons are re-arbitrated by the leader on demand: a stale
		// singleton record is dropped, never respawned locally
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.actors = newTree()

		staleAddr := address.New("stale-singleton", system.name, "127.0.0.1", 8080)
		actors := []*internalpb.Actor{internalpb.Actor_builder{
			Address:     staleAddr.String(),
			Relocatable: true,
			Singleton:   &internalpb.SingletonSpec{},
		}.Build()}

		clusterMock.EXPECT().Actors(mock.Anything, mock.Anything).Return(actors, nil).Once()
		clusterMock.EXPECT().RemoveActor(mock.Anything, staleAddr.Name(), mock.Anything).Return(nil, nil).Once()

		require.NoError(t, system.cleanupStaleLocalActors(context.Background()))
	})

	t.Run("respawn failure does not fail cleanup and restores the record", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.actors = newTree()
		system.registry = types.NewRegistry()
		system.reflection = newReflection(system.registry)

		staleAddr := address.New("stale", system.name, "127.0.0.1", 8080)
		record := internalpb.Actor_builder{
			Address:     staleAddr.String(),
			Type:        "unregistered.Type",
			Relocatable: true,
		}.Build()

		clusterMock.EXPECT().Actors(mock.Anything, mock.Anything).Return([]*internalpb.Actor{record}, nil).Once()
		// the respawn path releases the entry, fails to instantiate the
		// unregistered type, and restores the record
		clusterMock.EXPECT().GetActor(mock.Anything, staleAddr.Name()).Return(record, nil).Once()
		clusterMock.EXPECT().RemoveActor(mock.Anything, staleAddr.Name(), mock.Anything).Return(nil, nil).Once()
		clusterMock.EXPECT().PutActor(mock.Anything, record).Return(nil).Once()

		require.NoError(t, system.cleanupStaleLocalActors(context.Background()))
	})

	t.Run("respawns relocatable actors of a previous incarnation", func(t *testing.T) {
		// a container that crashes and restarts in place rejoins at the same
		// address without the cluster ever observing a NodeLeft: the registry
		// records of its previous incarnation must be respawned locally, not
		// erased
		ctx := context.TODO()
		nodePorts := dynaport.Get(3)
		host := "127.0.0.1"

		addrs := []string{
			net.JoinHostPort(host, strconv.Itoa(nodePorts[0])),
		}

		provider := new(mocksdiscovery.Provider)
		provider.EXPECT().ID().Return("testDisco")
		provider.EXPECT().Initialize().Return(nil)
		provider.EXPECT().Register().Return(nil)
		provider.EXPECT().Deregister().Return(nil)
		provider.EXPECT().DiscoverPeers().Return(addrs, nil)
		provider.EXPECT().Close().Return(nil)

		sys, err := NewActorSystem(
			"test",
			WithLogger(log.DiscardLogger),
			WithRemote(remote.NewConfig(host, nodePorts[2])),
			WithCluster(
				NewClusterConfig().
					WithKinds(new(MockActor)).
					WithReplicaCount(1).
					WithPeersPort(nodePorts[1]).
					WithDiscoveryPort(nodePorts[0]).
					WithDiscovery(provider)),
		)
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))

		x := sys.(*actorSystem)

		// spawn a relocatable actor and wait for its registry record
		pid, err := sys.Spawn(ctx, "phoenix", NewMockActor(), WithLongLived())
		require.NoError(t, err)

		// replication to the registry is asynchronous: wait for the record
		// itself, not for the local PID
		require.Eventually(t, func() bool {
			_, err := x.getCluster().GetActor(ctx, "phoenix")
			return err == nil
		}, 10*time.Second, 100*time.Millisecond)

		// simulate the previous incarnation's death: the local PID vanishes
		// while the registry record keeps pointing at this node's address
		x.actors.deleteNode(pid)
		_, found := x.actors.node(pid.getAddress().String())
		require.False(t, found)

		require.NoError(t, x.cleanupStaleLocalActors(ctx))

		// the actor is respawned locally instead of erased
		_, found = x.actors.node(pid.getAddress().String())
		require.True(t, found, "relocatable actor must be respawned, not erased")

		exists, err := sys.ActorExists(ctx, "phoenix")
		require.NoError(t, err)
		require.True(t, exists, "registry record must survive the reconciliation")

		require.NoError(t, sys.Stop(ctx))
	})
}

func TestResyncActors_ErrorPaths(t *testing.T) {
	clusterMock := new(mockscluster.Cluster)
	system := newReplicationSystem(clusterMock)

	system.locker.Lock()
	system.actors = newTree()
	system.actors.noSender.Store(system.noSender.Load())
	system.grains = xsync.NewMap[string, *grainPID]()
	system.locker.Unlock()

	dependency := mocksextension.NewDependency(t)
	dependency.EXPECT().MarshalBinary().Return(nil, assert.AnError).Once()

	pid := &PID{
		actor:        NewMockActor(),
		address:      address.New("resync-actor", system.name, "127.0.0.1", int(system.remoteConfig.BindPort())),
		dependencies: xsync.NewMap[string, extension.Dependency](),
		actorSystem:  system,
	}
	pid.dependencies.Set("dep", dependency)
	pid.setState(runningState, true)

	node := newPidNode(pid)
	indexNode(system.actors, node)
	system.actors.counter.Add(1)

	err := system.resyncActors()
	defer dependency.AssertExpectations(t)
	require.Error(t, err)
	assert.ErrorIs(t, err, assert.AnError)
}

func TestResyncActorsSkipsNameOwnedElsewhere(t *testing.T) {
	clusterMock := new(mockscluster.Cluster)
	system := newReplicationSystem(clusterMock)

	system.locker.Lock()
	system.actors = newTree()
	system.actors.noSender.Store(system.noSender.Load())
	system.locker.Unlock()

	ids := map[string]string{}

	for _, name := range []string{"resync-lost", "resync-kept"} {
		addr := address.New(name, system.name, "127.0.0.1", int(system.remoteConfig.BindPort()))
		pid := &PID{
			actor:        NewMockActor(),
			address:      addr,
			path:         newPath(addr),
			dependencies: xsync.NewMap[string, extension.Dependency](),
			actorSystem:  system,
		}
		pid.setState(runningState, true)

		node := newPidNode(pid)
		indexNode(system.actors, node)
		system.actors.counter.Add(1)
		ids[name] = pid.ID()
	}

	// the repair of resync-lost meets a name owned by another incarnation on a
	// live member, so it is not reclaimed and is skipped; resync-kept is still
	// repaired. The tree lists actors in map order, so each publication is
	// matched by its address rather than by the order it happens in.
	clusterMock.EXPECT().PutActor(mock.Anything, mock.MatchedBy(func(actor *internalpb.Actor) bool {
		return actor.GetAddress() == ids["resync-lost"]
	})).Return(cluster.ErrActorAlreadyExists).Once()
	clusterMock.EXPECT().GetActor(mock.Anything, "resync-lost").Return(departedWireActor("resync-lost", "other"), nil).Once()
	clusterMock.EXPECT().Members(mock.Anything).Return(liveHolderMembers(), nil).Once()
	clusterMock.EXPECT().PutActor(mock.Anything, mock.MatchedBy(func(actor *internalpb.Actor) bool {
		return actor.GetAddress() == ids["resync-kept"]
	})).Return(nil).Once()

	require.NoError(t, system.resyncActors())
	clusterMock.AssertExpectations(t)
}

func TestResyncGrains_Success(t *testing.T) {
	clusterMock := new(mockscluster.Cluster)
	system := newReplicationSystem(clusterMock)

	grain := NewMockGrain()
	identity := newGrainIdentity(grain, "resync-grain")
	process := newGrainPID(identity, grain, system, newGrainConfig())
	system.grains.Set(identity.String(), process)

	clusterMock.EXPECT().PutGrain(mock.Anything, mock.Anything).Return(nil).Once()

	require.NoError(t, system.resyncGrains())
	clusterMock.AssertExpectations(t)
}

func TestResyncGrains_ErrorPaths(t *testing.T) {
	clusterMock := new(mockscluster.Cluster)
	system := newReplicationSystem(clusterMock)

	system.locker.Lock()
	system.grains = xsync.NewMap[string, *grainPID]()
	system.locker.Unlock()

	dependency := mocksextension.NewDependency(t)
	dependency.EXPECT().ID().Return("dep").Once()
	dependency.EXPECT().MarshalBinary().Return(nil, assert.AnError).Once()

	config := newGrainConfig(WithGrainDependencies(dependency))

	identity := &GrainIdentity{kind: "grain.kind", name: "grain"}
	grain := &grainPID{
		identity:    identity,
		actorSystem: system,
		config:      config,
	}

	system.grains.Set(identity.String(), grain)

	err := system.resyncGrains()
	defer dependency.AssertExpectations(t)
	require.Error(t, err)
	assert.ErrorIs(t, err, assert.AnError)
}

func TestResyncAfterClusterEventSkipsWithReplicas(t *testing.T) {
	clusterMock := new(mockscluster.Cluster)
	system := newReplicationSystem(clusterMock)
	system.clusterConfig = &ClusterConfig{replicaCount: 2}

	system.locker.Lock()
	system.actors = newTree()
	system.actors.noSender.Store(system.noSender.Load())
	system.grains = xsync.NewMap[string, *grainPID]()
	system.locker.Unlock()

	pid := &PID{
		actor:        NewMockActor(),
		address:      address.New("resync-skip", system.name, "127.0.0.1", int(system.remoteConfig.BindPort())),
		dependencies: xsync.NewMap[string, extension.Dependency](),
		actorSystem:  system,
	}
	pid.setState(runningState, true)

	node := newPidNode(pid)
	indexNode(system.actors, node)
	system.actors.counter.Add(1)

	system.resyncAfterClusterEvent(cluster.NodeLeft, "127.0.0.1:9000")

	// With more than one replica olric re-replicates the departed partitions,
	// so the surviving actor must not be republished for a redundant repair.
	clusterMock.AssertNotCalled(t, "PutActor", mock.Anything, mock.Anything)
}

func TestResyncAfterClusterEventRunsWithoutReplicas(t *testing.T) {
	clusterMock := new(mockscluster.Cluster)
	system := newReplicationSystem(clusterMock)
	system.clusterConfig = &ClusterConfig{replicaCount: 1}

	system.locker.Lock()
	system.actors = newTree()
	system.actors.noSender.Store(system.noSender.Load())
	system.grains = xsync.NewMap[string, *grainPID]()
	system.locker.Unlock()

	pid := &PID{
		actor:        NewMockActor(),
		address:      address.New("resync-run", system.name, "127.0.0.1", int(system.remoteConfig.BindPort())),
		dependencies: xsync.NewMap[string, extension.Dependency](),
		actorSystem:  system,
	}
	pid.setState(runningState, true)

	node := newPidNode(pid)
	indexNode(system.actors, node)
	system.actors.counter.Add(1)

	// Without replicas the surviving actor's registry entry may have been lost
	// with the departed node, so it must be republished for cluster repair.
	clusterMock.EXPECT().PutActor(mock.Anything, mock.MatchedBy(func(actor *internalpb.Actor) bool {
		return actor.GetAddress() == pid.ID()
	})).Return(nil).Once()

	system.resyncAfterClusterEvent(cluster.NodeLeft, "127.0.0.1:9000")

	clusterMock.AssertExpectations(t)
}

func TestResyncAfterClusterEventRunsOnCorrelatedDepartures(t *testing.T) {
	clusterMock := new(mockscluster.Cluster)
	system := newReplicationSystem(clusterMock)
	system.clusterConfig = &ClusterConfig{replicaCount: 2}

	system.locker.Lock()
	system.actors = newTree()
	system.actors.noSender.Store(system.noSender.Load())
	system.grains = xsync.NewMap[string, *grainPID]()
	system.locker.Unlock()

	pid := &PID{
		actor:        NewMockActor(),
		address:      address.New("resync-correlated", system.name, "127.0.0.1", int(system.remoteConfig.BindPort())),
		dependencies: xsync.NewMap[string, extension.Dependency](),
		actorSystem:  system,
	}
	pid.setState(runningState, true)

	node := newPidNode(pid)
	indexNode(system.actors, node)
	system.actors.counter.Add(1)

	// First departure alone stays within olric's tolerance (replicaCount-1=1),
	// so the repair is skipped.
	system.resyncAfterClusterEvent(cluster.NodeLeft, "127.0.0.1:9000")
	clusterMock.AssertNotCalled(t, "PutActor", mock.Anything, mock.Anything)

	// A second, distinct departure within the correlated-departure window reaches
	// replicaCount concurrent losses, so olric backups may not have survived and
	// the repair must run to restore entries for actors alive on this survivor.
	clusterMock.EXPECT().PutActor(mock.Anything, mock.MatchedBy(func(actor *internalpb.Actor) bool {
		return actor.GetAddress() == pid.ID()
	})).Return(nil).Once()

	system.resyncAfterClusterEvent(cluster.NodeLeft, "127.0.0.2:9000")

	clusterMock.AssertExpectations(t)
}

func TestCleanupCluster_RemoveActorFailure(t *testing.T) {
	clusterMock := new(mockscluster.Cluster)
	system := newReplicationSystem(clusterMock)
	system.grains = xsync.NewMap[string, *grainPID]()

	addr := address.New("actor", system.name, "127.0.0.1", 8080)
	pid := &PID{
		address:     addr,
		path:        newPath(addr),
		actorSystem: system,
	}

	clusterMock.EXPECT().RemoveActor(mock.Anything, pid.Name(), mock.Anything).Return(nil, assert.AnError)
	t.Cleanup(func() { clusterMock.AssertExpectations(t) })

	err := system.cleanupCluster(context.Background(), []*PID{pid})
	require.Error(t, err)
	assert.ErrorIs(t, err, assert.AnError)
}

func TestCleanupCluster_ReleasesGrains(t *testing.T) {
	clusterMock := new(mockscluster.Cluster)
	system := newReplicationSystem(clusterMock)
	system.grains = xsync.NewMap[string, *grainPID]()

	addr := address.New("actor", system.name, "127.0.0.1", 8080)
	pid := &PID{
		address:     addr,
		path:        newPath(addr),
		actorSystem: system,
	}
	grainID := &GrainIdentity{kind: "grain.kind", name: "grain"}
	grain := &grainPID{identity: grainID, actorSystem: system}
	system.grains.Set(grainID.String(), grain)

	clusterMock.EXPECT().RemoveActor(mock.Anything, pid.Name(), mock.Anything).Return(nil, nil)
	// the record is released only while it still names this node
	clusterMock.EXPECT().ReleaseGrain(mock.Anything, grainID.String(), address.FormatHostPort(system.Host(), system.Port())).Return(nil, nil)
	t.Cleanup(func() { clusterMock.AssertExpectations(t) })

	require.NoError(t, system.cleanupCluster(context.Background(), []*PID{pid}))
}

func TestCleanupCluster_ReleaseGrainFailure(t *testing.T) {
	clusterMock := new(mockscluster.Cluster)
	system := newReplicationSystem(clusterMock)
	system.grains = xsync.NewMap[string, *grainPID]()

	addr := address.New("actor", system.name, "127.0.0.1", 8080)
	pid := &PID{
		address:     addr,
		path:        newPath(addr),
		actorSystem: system,
	}
	grainID := &GrainIdentity{kind: "grain.kind", name: "grain"}
	grain := &grainPID{identity: grainID, actorSystem: system}
	system.grains.Set(grainID.String(), grain)

	clusterMock.EXPECT().RemoveActor(mock.Anything, pid.Name(), mock.Anything).Return(nil, nil)
	clusterMock.EXPECT().ReleaseGrain(mock.Anything, grainID.String(), address.FormatHostPort(system.Host(), system.Port())).Return(nil, assert.AnError)
	t.Cleanup(func() { clusterMock.AssertExpectations(t) })

	err := system.cleanupCluster(context.Background(), []*PID{pid})
	require.Error(t, err)
	assert.ErrorIs(t, err, assert.AnError)
}

func TestStopSucceedsWhenRegistryCleanupFails(t *testing.T) {
	clusterMock := new(mockscluster.Cluster)
	system := newReplicationSystem(clusterMock)
	system.grains = xsync.NewMap[string, *grainPID]()
	system.extensions = xsync.NewMap[string, extension.Extension]()
	system.actors = newTree()
	system.actors.noSender.Store(nil)
	system.noSender.Store(nil)
	system.topicActor = nil
	system.rootGuardian = nil
	system.systemGuardian = nil
	system.userGuardian = nil
	system.singletonManager = nil
	system.relocator = nil
	system.deadletter = nil
	system.deathWatch = nil
	system.peerStatesWriter = nil
	system.remotingEnabled.Store(false)

	addr := address.New("actor", system.name, "127.0.0.1", 8080)
	pid := &PID{
		actor:        NewMockActor(),
		address:      addr,
		path:         newPath(addr),
		dependencies: xsync.NewMap[string, extension.Dependency](),
		actorSystem:  system,
	}
	pid.setState(runningState, true)
	node := newPidNode(pid)
	indexNode(system.actors, node)
	system.actors.counter.Add(1)

	// Peers is not called: relocation is disabled (MockReplicationTestSystem default), so preShutdown returns nil
	// and persistPeerStateToPeers is skipped.
	// The record cannot be removed, as when the node holding it is gone or
	// stopping too. It stays behind for a node that is leaving, which the
	// cluster tolerates, so the stop still succeeds and still leaves the
	// cluster.
	clusterMock.EXPECT().RemoveActor(mock.Anything, pid.Name(), mock.Anything).Return(nil, assert.AnError)
	clusterMock.EXPECT().Stop(mock.Anything).Return(nil)
	t.Cleanup(func() { clusterMock.AssertExpectations(t) })

	require.NoError(t, system.Stop(context.Background()))
}

func TestShutdownClusterReturnsLeaveError(t *testing.T) {
	clusterMock := mockscluster.NewCluster(t)
	system := newReplicationSystem(clusterMock)

	// Leaving the cluster is not best effort: its failure is reported.
	clusterMock.EXPECT().Stop(mock.Anything).Return(assert.AnError)

	err := system.shutdownCluster(context.Background(), nil, nil)
	require.ErrorIs(t, err, assert.AnError)
	assert.False(t, system.clusterEnabled.Load())
}

func TestStopSucceedsWhenListedPeersAreLeaving(t *testing.T) {
	clusterMock := mockscluster.NewCluster(t)
	system := newReplicationSystem(clusterMock)
	system.extensions = xsync.NewMap[string, extension.Extension]()
	system.actors.noSender.Store(nil)
	system.noSender.Store(nil)
	system.topicActor = nil
	system.remotingEnabled.Store(false)
	system.relocationEnabled.Store(true)
	system.shutdownTimeout = time.Minute

	// Membership still lists two peers that stopped a moment ago: both answer
	// on a connection left open that their remoting is off.
	clusterMock.EXPECT().Peers(mock.Anything).Return([]*cluster.Peer{
		{Host: "127.0.0.1", RemotingPort: 8081, PeersPort: 9001, CreatedAt: 1000},
		{Host: "127.0.0.1", RemotingPort: 8082, PeersPort: 9002, CreatedAt: 2000},
	}, nil)
	clusterMock.EXPECT().Stop(mock.Anything).Return(nil)

	remotingMock := mocksremote.NewClient(t)
	remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8081, mock.Anything).Return(gerrors.ErrRemotingDisabled)
	remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8082, mock.Anything).Return(gerrors.ErrRemotingDisabled)
	system.remoting = remotingMock

	require.NoError(t, system.Stop(context.Background()))
	assert.False(t, system.clusterEnabled.Load())
}

func TestShutdownClusterClearsClusterStateOnFailure(t *testing.T) {
	clusterMock := mockscluster.NewCluster(t)
	system := newReplicationSystem(clusterMock)
	system.pubsubEnabled.Store(true)
	system.peerRemotingPorts.Set("127.0.0.1:9001", 8081)
	system.relocationJobs["127.0.0.1:9001"] = &internalpb.PeerState{}

	// The only listed peer cannot be reached, which is a failed handover and
	// not a leaving peer.
	expectedErr := errors.New("peer unreachable")
	clusterMock.EXPECT().Peers(mock.Anything).Return([]*cluster.Peer{
		{Host: "127.0.0.1", RemotingPort: 8081, PeersPort: 9001, CreatedAt: 1000},
	}, nil)
	clusterMock.EXPECT().Stop(mock.Anything).Return(nil)

	remotingMock := mocksremote.NewClient(t)
	remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8081, mock.Anything).Return(expectedErr)
	system.remoting = remotingMock

	peerState := internalpb.PeerState_builder{Host: "127.0.0.1", PeersPort: 9000}.Build()

	err := system.shutdownCluster(context.Background(), nil, peerState)
	require.ErrorIs(t, err, expectedErr)
	assert.ErrorContains(t, err, "failed to replicate state to any peer")

	// the failure is reported, and the stopped node is no longer clustered
	assert.False(t, system.clusterEnabled.Load())
	assert.False(t, system.pubsubEnabled.Load())
	assert.Empty(t, system.relocationJobs)
	assert.Zero(t, system.peerRemotingPorts.Len())
}

// nolint:revive
func TestActorSystemRun(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("signal semantics differ on windows")
	}

	ctx := context.Background()

	sigterm := make(chan os.Signal, 1)
	signal.Notify(sigterm, syscall.SIGTERM)
	defer func() {
		signal.Stop(sigterm)
		for len(sigterm) > 0 {
			<-sigterm
		}
	}()

	sys, err := NewActorSystem("testrun", WithLogger(log.DiscardLogger))
	require.NoError(t, err)

	startHookCalled := atomic.NewBool(false)
	stopHookCalled := atomic.NewBool(false)

	done := make(chan struct{})
	go func() {
		sys.Run(ctx, func(ctx context.Context) error {
			startHookCalled.Store(true)
			return nil
		}, func(ctx context.Context) error {
			stopHookCalled.Store(true)
			return nil
		})
		close(done)
	}()

	require.Eventually(t, func() bool {
		return startHookCalled.Load()
	}, 5*time.Second, 10*time.Millisecond)

	require.Eventually(t, func() bool {
		return sys.Running()
	}, 5*time.Second, 10*time.Millisecond)

	// Ensure the signal handling goroutine is ready.
	pause.For(50 * time.Millisecond)

	// os.Process.Signal (unlike syscall.Kill) compiles on Windows, where this
	// test is skipped at runtime.
	proc, err := os.FindProcess(os.Getpid())
	require.NoError(t, err)
	require.NoError(t, proc.Signal(syscall.SIGINT))

	require.Eventually(t, func() bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	}, 5*time.Second, 10*time.Millisecond)

	require.Eventually(t, func() bool {
		return !sys.Running()
	}, 5*time.Second, 10*time.Millisecond)

	require.Eventually(t, func() bool {
		return stopHookCalled.Load()
	}, 5*time.Second, 10*time.Millisecond)

	select {
	case <-sigterm:
	case <-time.After(time.Second):
		t.Fatal("expected SIGTERM to be forwarded")
	}
}

func TestGetNodeMetric(t *testing.T) {
	t.Run("When cluster is not enabled", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.clusterEnabled.Store(false)

		request := internalpb.GetNodeMetricRequest_builder{NodeAddress: "127.0.0.1:8080"}.Build()
		resp, err := system.getNodeMetricHandler(context.Background(), nil, request)
		require.NoError(t, err)
		errResp, ok := resp.(*internalpb.Error)
		require.True(t, ok)
		assert.Equal(t, internalpb.Code_CODE_FAILED_PRECONDITION, errResp.GetCode())
		assert.Contains(t, errResp.GetMessage(), gerrors.ErrClusterDisabled.Error())
	})
	t.Run("When node address does not match", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)

		request := internalpb.GetNodeMetricRequest_builder{NodeAddress: "10.0.0.1:9999"}.Build()
		resp, err := system.getNodeMetricHandler(context.Background(), nil, request)
		require.NoError(t, err)
		errResp, ok := resp.(*internalpb.Error)
		require.True(t, ok)
		assert.Equal(t, internalpb.Code_CODE_INVALID_ARGUMENT, errResp.GetCode())
		assert.Contains(t, errResp.GetMessage(), gerrors.ErrInvalidHost.Error())
	})
	t.Run("When request type is invalid", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)

		request := internalpb.GetKindsRequest_builder{NodeAddress: "127.0.0.1:8080"}.Build()
		resp, err := system.getNodeMetricHandler(context.Background(), nil, request)
		require.NoError(t, err)
		errResp, ok := resp.(*internalpb.Error)
		require.True(t, ok)
		assert.Equal(t, internalpb.Code_CODE_INVALID_ARGUMENT, errResp.GetCode())
	})
	t.Run("When successful", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.actorsCounter.Store(5)
		system.grains = xsync.NewMap[string, *grainPID]()
		system.grains.Set("grain1", &grainPID{})
		system.grains.Set("grain2", &grainPID{})

		remoteAddr := fmt.Sprintf("%s:%d", system.remoteConfig.BindAddr(), system.remoteConfig.BindPort())
		request := internalpb.GetNodeMetricRequest_builder{NodeAddress: remoteAddr}.Build()
		resp, err := system.getNodeMetricHandler(context.Background(), nil, request)
		require.NoError(t, err)

		metricResp, ok := resp.(*internalpb.GetNodeMetricResponse)
		require.True(t, ok)
		assert.Equal(t, remoteAddr, metricResp.GetNodeAddress())
		assert.EqualValues(t, 7, metricResp.GetLoad()) // 5 actors + 2 grains
	})
	t.Run("With remoting integration", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger
		nodePorts := dynaport.Get(3)
		discoveryPort := nodePorts[0]
		peersPort := nodePorts[1]
		remotingPort := nodePorts[2]
		host := "127.0.0.1"

		addrs := []string{
			net.JoinHostPort(host, strconv.Itoa(discoveryPort)),
		}

		provider := mocksdiscovery.NewProvider(t)
		provider.EXPECT().ID().Return("testDisco")
		provider.EXPECT().Initialize().Return(nil)
		provider.EXPECT().Register().Return(nil)
		provider.EXPECT().Deregister().Return(nil)
		provider.EXPECT().DiscoverPeers().Return(addrs, nil)
		provider.EXPECT().Close().Return(nil)

		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
			WithCluster(
				NewClusterConfig().
					WithKinds(new(MockActor)).
					WithPartitionCount(9).
					WithReplicaCount(1).
					WithPeersPort(peersPort).
					WithMinimumPeersQuorum(1).
					WithDiscoveryPort(discoveryPort).
					WithDiscovery(provider)),
		)
		require.NoError(t, err)

		err = sys.Start(ctx)
		require.NoError(t, err)

		pause.For(time.Second)

		// Spawn an actor to bump the load counter
		actorName := "metric-actor"
		actor := NewMockActor()
		_, err = sys.Spawn(ctx, actorName, actor)
		require.NoError(t, err)

		// Send GetNodeMetric over the wire
		remoting := remoteclient.NewClient()
		client := remoting.NetClient(host, remotingPort)

		nodeAddr := fmt.Sprintf("%s:%d", host, remotingPort)
		request := internalpb.GetNodeMetricRequest_builder{NodeAddress: nodeAddr}.Build()
		resp, err := client.SendProto(ctx, request)
		require.NoError(t, err)

		metricResp, ok := resp.(*internalpb.GetNodeMetricResponse)
		require.True(t, ok)
		assert.Equal(t, nodeAddr, metricResp.GetNodeAddress())
		// At least 1 actor spawned; the system guardian adds more.
		assert.GreaterOrEqual(t, metricResp.GetLoad(), uint64(1))

		remoting.Close()
		t.Cleanup(func() { assert.NoError(t, sys.Stop(ctx)) })
	})
}

func TestGetKinds(t *testing.T) {
	t.Run("When cluster is not enabled", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.clusterEnabled.Store(false)

		request := internalpb.GetKindsRequest_builder{NodeAddress: "127.0.0.1:8080"}.Build()
		resp, err := system.getKindsHandler(context.Background(), nil, request)
		require.NoError(t, err)
		errResp, ok := resp.(*internalpb.Error)
		require.True(t, ok)
		assert.Equal(t, internalpb.Code_CODE_FAILED_PRECONDITION, errResp.GetCode())
		assert.Contains(t, errResp.GetMessage(), gerrors.ErrClusterDisabled.Error())
	})
	t.Run("When node address does not match", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)

		request := internalpb.GetKindsRequest_builder{NodeAddress: "10.0.0.1:9999"}.Build()
		resp, err := system.getKindsHandler(context.Background(), nil, request)
		require.NoError(t, err)
		errResp, ok := resp.(*internalpb.Error)
		require.True(t, ok)
		assert.Equal(t, internalpb.Code_CODE_INVALID_ARGUMENT, errResp.GetCode())
		assert.Contains(t, errResp.GetMessage(), gerrors.ErrInvalidHost.Error())
	})
	t.Run("When request type is invalid", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)

		request := internalpb.GetNodeMetricRequest_builder{NodeAddress: "127.0.0.1:8080"}.Build()
		resp, err := system.getKindsHandler(context.Background(), nil, request)
		require.NoError(t, err)
		errResp, ok := resp.(*internalpb.Error)
		require.True(t, ok)
		assert.Equal(t, internalpb.Code_CODE_INVALID_ARGUMENT, errResp.GetCode())
	})
	t.Run("When successful", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.clusterConfig = NewClusterConfig().
			WithKinds(new(MockActor)).
			WithPartitionCount(9).
			WithReplicaCount(1).
			WithMinimumPeersQuorum(1)

		remoteAddr := fmt.Sprintf("%s:%d", system.remoteConfig.BindAddr(), system.remoteConfig.BindPort())
		request := internalpb.GetKindsRequest_builder{NodeAddress: remoteAddr}.Build()
		resp, err := system.getKindsHandler(context.Background(), nil, request)
		require.NoError(t, err)

		kindsResp, ok := resp.(*internalpb.GetKindsResponse)
		require.True(t, ok)
		// NewClusterConfig auto-registers FuncActor, so we expect 2 kinds.
		require.Len(t, kindsResp.GetKinds(), 2)
		assert.Contains(t, kindsResp.GetKinds(), types.Name(new(MockActor)))
		assert.Contains(t, kindsResp.GetKinds(), types.Name(new(FuncActor)))
	})
	t.Run("With remoting integration", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger
		nodePorts := dynaport.Get(3)
		discoveryPort := nodePorts[0]
		peersPort := nodePorts[1]
		remotingPort := nodePorts[2]
		host := "127.0.0.1"

		addrs := []string{
			net.JoinHostPort(host, strconv.Itoa(discoveryPort)),
		}

		provider := mocksdiscovery.NewProvider(t)
		provider.EXPECT().ID().Return("testDisco")
		provider.EXPECT().Initialize().Return(nil)
		provider.EXPECT().Register().Return(nil)
		provider.EXPECT().Deregister().Return(nil)
		provider.EXPECT().DiscoverPeers().Return(addrs, nil)
		provider.EXPECT().Close().Return(nil)

		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
			WithCluster(
				NewClusterConfig().
					WithKinds(new(MockActor)).
					WithPartitionCount(9).
					WithReplicaCount(1).
					WithPeersPort(peersPort).
					WithMinimumPeersQuorum(1).
					WithDiscoveryPort(discoveryPort).
					WithDiscovery(provider)),
		)
		require.NoError(t, err)

		err = sys.Start(ctx)
		require.NoError(t, err)

		pause.For(time.Second)

		// Send GetKinds over the wire
		remoting := remoteclient.NewClient()
		client := remoting.NetClient(host, remotingPort)

		nodeAddr := fmt.Sprintf("%s:%d", host, remotingPort)
		request := internalpb.GetKindsRequest_builder{NodeAddress: nodeAddr}.Build()
		resp, err := client.SendProto(ctx, request)
		require.NoError(t, err)

		kindsResp, ok := resp.(*internalpb.GetKindsResponse)
		require.True(t, ok)
		// NewClusterConfig auto-registers FuncActor + the explicit MockActor.
		require.Len(t, kindsResp.GetKinds(), 2)
		assert.Contains(t, kindsResp.GetKinds(), types.Name(new(MockActor)))
		assert.Contains(t, kindsResp.GetKinds(), types.Name(new(FuncActor)))

		remoting.Close()
		t.Cleanup(func() { assert.NoError(t, sys.Stop(ctx)) })
	})
}

func TestPersistPeerState(t *testing.T) {
	t.Run("When remoting is not enabled", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.remotingEnabled.Store(false)

		request := internalpb.PersistPeerStateRequest_builder{
			PeerState: internalpb.PeerState_builder{Host: "127.0.0.1", PeersPort: 9000}.Build(),
		}.Build()
		resp, err := system.persistPeerStateHandler(context.Background(), nil, request)
		require.NoError(t, err)
		errResp, ok := resp.(*internalpb.Error)
		require.True(t, ok)
		assert.Equal(t, internalpb.Code_CODE_FAILED_PRECONDITION, errResp.GetCode())
		assert.Contains(t, errResp.GetMessage(), gerrors.ErrRemotingDisabled.Error())
	})
	t.Run("When cluster is not enabled", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.remotingEnabled.Store(true)
		system.clusterEnabled.Store(false)

		request := internalpb.PersistPeerStateRequest_builder{
			PeerState: internalpb.PeerState_builder{Host: "127.0.0.1", PeersPort: 9000}.Build(),
		}.Build()
		resp, err := system.persistPeerStateHandler(context.Background(), nil, request)
		require.NoError(t, err)
		errResp, ok := resp.(*internalpb.Error)
		require.True(t, ok)
		assert.Equal(t, internalpb.Code_CODE_FAILED_PRECONDITION, errResp.GetCode())
		assert.Contains(t, errResp.GetMessage(), gerrors.ErrClusterDisabled.Error())
	})
	t.Run("When request type is invalid", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.remotingEnabled.Store(true)

		request := internalpb.GetKindsRequest_builder{NodeAddress: "127.0.0.1:8080"}.Build()
		resp, err := system.persistPeerStateHandler(context.Background(), nil, request)
		require.NoError(t, err)
		errResp, ok := resp.(*internalpb.Error)
		require.True(t, ok)
		assert.Equal(t, internalpb.Code_CODE_INVALID_ARGUMENT, errResp.GetCode())
	})
	t.Run("When store returns error", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.remotingEnabled.Store(true)
		system.clusterStore = &MockRecordingPeerStateStore{err: assert.AnError}

		request := internalpb.PersistPeerStateRequest_builder{
			PeerState: internalpb.PeerState_builder{Host: "127.0.0.1", PeersPort: 9000}.Build(),
		}.Build()
		resp, err := system.persistPeerStateHandler(context.Background(), nil, request)
		require.NoError(t, err)
		errResp, ok := resp.(*internalpb.Error)
		require.True(t, ok)
		assert.Equal(t, internalpb.Code_CODE_INTERNAL_ERROR, errResp.GetCode())
	})
	t.Run("When successful", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.remotingEnabled.Store(true)
		store := &MockRecordingPeerStateStore{}
		system.clusterStore = store

		peerState := internalpb.PeerState_builder{Host: "10.0.0.1", PeersPort: 7070}.Build()
		request := internalpb.PersistPeerStateRequest_builder{PeerState: peerState}.Build()
		resp, err := system.persistPeerStateHandler(context.Background(), nil, request)
		require.NoError(t, err)

		_, ok := resp.(*internalpb.PersistPeerStateResponse)
		require.True(t, ok)
		assert.True(t, store.called)
		assert.True(t, proto.Equal(peerState, store.lastPeer))
	})
	t.Run("With remoting integration", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger
		nodePorts := dynaport.Get(3)
		discoveryPort := nodePorts[0]
		peersPort := nodePorts[1]
		remotingPort := nodePorts[2]
		host := "127.0.0.1"

		addrs := []string{
			net.JoinHostPort(host, strconv.Itoa(discoveryPort)),
		}

		provider := mocksdiscovery.NewProvider(t)
		provider.EXPECT().ID().Return("testDisco")
		provider.EXPECT().Initialize().Return(nil)
		provider.EXPECT().Register().Return(nil)
		provider.EXPECT().Deregister().Return(nil)
		provider.EXPECT().DiscoverPeers().Return(addrs, nil)
		provider.EXPECT().Close().Return(nil)

		sys, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
			WithCluster(
				NewClusterConfig().
					WithKinds(new(MockActor)).
					WithPartitionCount(9).
					WithReplicaCount(1).
					WithPeersPort(peersPort).
					WithMinimumPeersQuorum(1).
					WithDiscoveryPort(discoveryPort).
					WithDiscovery(provider)),
		)
		require.NoError(t, err)

		err = sys.Start(ctx)
		require.NoError(t, err)

		pause.For(time.Second)

		// Send PersistPeerState over the wire
		remoting := remoteclient.NewClient()
		client := remoting.NetClient(host, remotingPort)

		peerState := internalpb.PeerState_builder{
			Host:      "10.0.0.5",
			PeersPort: 3000,
		}.Build()
		request := internalpb.PersistPeerStateRequest_builder{PeerState: peerState}.Build()
		resp, err := client.SendProto(ctx, request)
		require.NoError(t, err)

		_, ok := resp.(*internalpb.PersistPeerStateResponse)
		require.True(t, ok)

		// Verify the state was persisted by checking the store
		actorsSystem := sys.(*actorSystem)
		stored, found := actorsSystem.clusterStore.GetPeerState(ctx, "10.0.0.5:3000")
		require.True(t, found)
		assert.Equal(t, "10.0.0.5", stored.GetHost())
		assert.EqualValues(t, 3000, stored.GetPeersPort())

		remoting.Close()
		t.Cleanup(func() { assert.NoError(t, sys.Stop(ctx)) })
	})
}

func TestPeers(t *testing.T) {
	t.Run("Happy path", func(t *testing.T) {
		ctx := t.Context()
		nodePorts := dynaport.Get(3)
		discoveryPort := nodePorts[0]
		peersPort := nodePorts[1]
		remotingPort := nodePorts[2]

		logger := log.DiscardLogger
		host := "127.0.0.1"

		// define discovered addresses
		addrs := []string{
			net.JoinHostPort(host, strconv.Itoa(discoveryPort)),
		}

		// mock the discovery provider
		provider := mocksdiscovery.NewProvider(t)
		provider.EXPECT().ID().Return("test")
		provider.EXPECT().Initialize().Return(nil)
		provider.EXPECT().Register().Return(nil)
		provider.EXPECT().Deregister().Return(nil)
		provider.EXPECT().DiscoverPeers().Return(addrs, nil)
		provider.EXPECT().Close().Return(nil)

		actorSystem, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
			WithCluster(
				NewClusterConfig().
					WithKinds(new(MockActor)).
					WithPartitionCount(9).
					WithReplicaCount(1).
					WithPeersPort(peersPort).
					WithMinimumPeersQuorum(1).
					WithDiscoveryPort(discoveryPort).
					WithDiscovery(provider)),
		)
		require.NoError(t, err)

		// start the actor system
		err = actorSystem.Start(ctx)
		require.NoError(t, err)

		pause.For(time.Second)

		peers, err := actorSystem.Peers(t.Context(), time.Second)
		require.NoError(t, err)
		require.Empty(t, peers)

		err = actorSystem.Stop(ctx)
		assert.NoError(t, err)
	})
	t.Run("When system has not started", func(t *testing.T) {
		nodePorts := dynaport.Get(3)
		discoveryPort := nodePorts[0]
		peersPort := nodePorts[1]
		remotingPort := nodePorts[2]

		logger := log.DiscardLogger
		host := "127.0.0.1"

		// mock the discovery provider
		provider := mocksdiscovery.NewProvider(t)
		actorSystem, err := NewActorSystem(
			"test",
			WithLogger(logger),
			WithRemote(remote.NewConfig(host, remotingPort)),
			WithCluster(
				NewClusterConfig().
					WithKinds(new(MockActor)).
					WithPartitionCount(9).
					WithReplicaCount(1).
					WithPeersPort(peersPort).
					WithMinimumPeersQuorum(1).
					WithDiscoveryPort(discoveryPort).
					WithDiscovery(provider)),
		)
		require.NoError(t, err)

		peers, err := actorSystem.Peers(t.Context(), time.Second)
		require.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrActorSystemNotStarted)
		require.Empty(t, peers)
	})
	t.Run("When cluster is enabled", func(t *testing.T) {
		ctx := context.TODO()

		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)

		system.locker.Lock()
		system.actors = newTree()
		system.locker.Unlock()

		clusterMock.EXPECT().Peers(mock.Anything).Return(nil, assert.AnError)

		peers, err := system.Peers(ctx, time.Second)
		require.Error(t, err)
		assert.ErrorIs(t, err, assert.AnError)
		require.Empty(t, peers)
	})
	t.Run("When cluster is not enabled", func(t *testing.T) {
		ctx := t.Context()
		logger := log.DiscardLogger

		actorSystem, err := NewActorSystem(
			"test",
			WithLogger(logger),
		)
		require.NoError(t, err)

		// start the actor system
		err = actorSystem.Start(ctx)
		require.NoError(t, err)

		pause.For(time.Second)

		peers, err := actorSystem.Peers(ctx, time.Second)
		require.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrClusterDisabled)
		require.Empty(t, peers)

		err = actorSystem.Stop(ctx)
		assert.NoError(t, err)
	})
}

func TestIsLeader(t *testing.T) {
	t.Run("When actor system is not started", func(t *testing.T) {
		logger := log.DiscardLogger

		actorSystem, err := NewActorSystem(
			"test",
			WithLogger(logger),
		)
		require.NoError(t, err)

		isLeader, err := actorSystem.IsLeader(t.Context())
		require.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrActorSystemNotStarted)
		assert.False(t, isLeader)
	})
	t.Run("When cluster is enabled", func(t *testing.T) {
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

		pause.For(time.Second)
		isLeader, err := node1.IsLeader(ctx)
		require.NoError(t, err)
		assert.True(t, isLeader)

		isLeader, err = node2.IsLeader(ctx)
		require.NoError(t, err)
		assert.False(t, isLeader)

		isLeader, err = node3.IsLeader(ctx)
		require.NoError(t, err)
		assert.False(t, isLeader)

		assert.NoError(t, node1.Stop(ctx))
		assert.NoError(t, node3.Stop(ctx))
		assert.NoError(t, sd1.Close())
		assert.NoError(t, sd3.Close())
		srv.Shutdown()
	})
	t.Run("When cluster is disabled", func(t *testing.T) {
		// create a context
		ctx := context.TODO()
		logger := log.DiscardLogger

		actorSystem, err := NewActorSystem(
			"test",
			WithLogger(logger),
		)
		require.NoError(t, err)

		// start the actor system
		err = actorSystem.Start(ctx)
		require.NoError(t, err)

		isLeader, err := actorSystem.IsLeader(ctx)
		require.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrClusterDisabled)
		assert.False(t, isLeader)

		err = actorSystem.Stop(ctx)
		require.NoError(t, err)
	})
}

func TestLeader(t *testing.T) {
	t.Run("When cluster is enabled", func(t *testing.T) {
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

		pause.For(time.Second)
		leader, err := node1.Leader(ctx)
		require.NoError(t, err)
		require.NotNil(t, leader)
		assert.Equal(t, node1.PeersAddress(), leader.PeersAddress())

		leader, err = node2.Leader(ctx)
		require.NoError(t, err)
		require.NotNil(t, leader)
		assert.Equal(t, node1.PeersAddress(), leader.PeersAddress())

		leader, err = node3.Leader(ctx)
		require.NoError(t, err)
		require.NotNil(t, leader)
		assert.Equal(t, node1.PeersAddress(), leader.PeersAddress())

		assert.NoError(t, node1.Stop(ctx))
		assert.NoError(t, node3.Stop(ctx))
		assert.NoError(t, sd1.Close())
		assert.NoError(t, sd3.Close())
		srv.Shutdown()
	})
	t.Run("When cluster members lookup fails", func(t *testing.T) {
		ctx := t.Context()
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)

		clusterMock.EXPECT().Members(mock.Anything).Return(nil, assert.AnError)

		leader, err := system.Leader(ctx)
		require.Error(t, err)
		assert.ErrorIs(t, err, assert.AnError)
		assert.Nil(t, leader)
	})
	t.Run("When cluster is disabled", func(t *testing.T) {
		// create a context
		ctx := context.TODO()
		logger := log.DiscardLogger

		actorSystem, err := NewActorSystem(
			"test",
			WithLogger(logger),
		)
		require.NoError(t, err)

		// start the actor system
		err = actorSystem.Start(ctx)
		require.NoError(t, err)

		leader, err := actorSystem.Leader(ctx)
		require.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrClusterDisabled)
		require.Nil(t, leader)

		err = actorSystem.Stop(ctx)
		require.NoError(t, err)
	})
	t.Run("When actor system not started", func(t *testing.T) {
		logger := log.DiscardLogger
		ctx := t.Context()

		actorSystem, err := NewActorSystem(
			"test",
			WithLogger(logger),
		)
		require.NoError(t, err)
		leader, err := actorSystem.Leader(ctx)
		require.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrActorSystemNotStarted)
		assert.Nil(t, leader)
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

		actorRef, err := sys.Spawn(ctx, "metrics-system-actor", NewMockActor())
		require.NoError(t, err)
		require.NotNil(t, actorRef)

		manual, ok := meterProvider.meter.(*MockManualMeter)
		require.True(t, ok)
		require.NotEmpty(t, manual.callbacks)

		observer := &MockManualObserver{}
		for _, cb := range manual.callbacks {
			require.NoError(t, cb(ctx, observer))
		}
		require.GreaterOrEqual(t, len(observer.records), 4)
	})
}

func TestSelectOldestPeers(t *testing.T) {
	t.Run("returns empty slice when no peers exist", func(t *testing.T) {
		ctx := context.TODO()
		clusterMock := mockscluster.NewCluster(t)
		clusterMock.EXPECT().Peers(mock.Anything).Return([]*cluster.Peer{}, nil)

		system := newReplicationSystem(clusterMock)

		peers, err := system.selectOldestPeers(ctx, 3)
		require.NoError(t, err)
		assert.Empty(t, peers)
	})

	t.Run("returns error when cluster.Peers fails", func(t *testing.T) {
		ctx := context.TODO()
		clusterMock := mockscluster.NewCluster(t)
		expectedErr := errors.New("cluster unavailable")
		clusterMock.EXPECT().Peers(mock.Anything).Return(nil, expectedErr)

		system := newReplicationSystem(clusterMock)

		peers, err := system.selectOldestPeers(ctx, 3)
		require.Error(t, err)
		assert.Equal(t, expectedErr, err)
		assert.Nil(t, peers)
	})

	t.Run("returns all peers when fewer than k exist", func(t *testing.T) {
		ctx := context.TODO()
		clusterMock := mockscluster.NewCluster(t)

		// Two peers, but we request 3
		inputPeers := []*cluster.Peer{
			{Host: "host2", PeersPort: 9002, CreatedAt: 2000},
			{Host: "host1", PeersPort: 9001, CreatedAt: 1000}, // Oldest
		}
		clusterMock.EXPECT().Peers(mock.Anything).Return(inputPeers, nil)

		system := newReplicationSystem(clusterMock)

		peers, err := system.selectOldestPeers(ctx, 3)
		require.NoError(t, err)
		require.Len(t, peers, 2)

		// Should be sorted by age (oldest first)
		assert.Equal(t, "host1", peers[0].Host)
		assert.Equal(t, "host2", peers[1].Host)
	})

	t.Run("returns k oldest peers when more than k exist", func(t *testing.T) {
		ctx := context.TODO()
		clusterMock := mockscluster.NewCluster(t)

		// Five peers, request 3
		inputPeers := []*cluster.Peer{
			{Host: "host5", PeersPort: 9005, CreatedAt: 5000}, // Newest
			{Host: "host2", PeersPort: 9002, CreatedAt: 2000},
			{Host: "host4", PeersPort: 9004, CreatedAt: 4000},
			{Host: "host1", PeersPort: 9001, CreatedAt: 1000}, // Oldest
			{Host: "host3", PeersPort: 9003, CreatedAt: 3000},
		}
		clusterMock.EXPECT().Peers(mock.Anything).Return(inputPeers, nil)

		system := newReplicationSystem(clusterMock)

		peers, err := system.selectOldestPeers(ctx, 3)
		require.NoError(t, err)
		require.Len(t, peers, 3)

		// Should be the 3 oldest, sorted by age
		assert.Equal(t, "host1", peers[0].Host) // CreatedAt: 1000
		assert.Equal(t, "host2", peers[1].Host) // CreatedAt: 2000
		assert.Equal(t, "host3", peers[2].Host) // CreatedAt: 3000
	})

	t.Run("returns exactly k peers when exactly k exist", func(t *testing.T) {
		ctx := context.TODO()
		clusterMock := mockscluster.NewCluster(t)

		// Exactly 3 peers
		inputPeers := []*cluster.Peer{
			{Host: "host3", PeersPort: 9003, CreatedAt: 3000},
			{Host: "host1", PeersPort: 9001, CreatedAt: 1000},
			{Host: "host2", PeersPort: 9002, CreatedAt: 2000},
		}
		clusterMock.EXPECT().Peers(mock.Anything).Return(inputPeers, nil)

		system := newReplicationSystem(clusterMock)

		peers, err := system.selectOldestPeers(ctx, 3)
		require.NoError(t, err)
		require.Len(t, peers, 3)

		// Should be sorted by age
		assert.Equal(t, "host1", peers[0].Host)
		assert.Equal(t, "host2", peers[1].Host)
		assert.Equal(t, "host3", peers[2].Host)
	})

	t.Run("handles single peer", func(t *testing.T) {
		ctx := context.TODO()
		clusterMock := mockscluster.NewCluster(t)

		inputPeers := []*cluster.Peer{
			{Host: "host1", PeersPort: 9001, CreatedAt: 1000},
		}
		clusterMock.EXPECT().Peers(mock.Anything).Return(inputPeers, nil)

		system := newReplicationSystem(clusterMock)

		peers, err := system.selectOldestPeers(ctx, 3)
		require.NoError(t, err)
		require.Len(t, peers, 1)
		assert.Equal(t, "host1", peers[0].Host)
	})
}

func TestPreShutdown(t *testing.T) {
	t.Run("returns nil when relocation is disabled", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.relocationEnabled.Store(false)

		peerState, err := system.preShutdown()
		require.NoError(t, err)
		assert.Nil(t, peerState)
	})

	t.Run("returns nil when cluster is not enabled", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.relocationEnabled.Store(true)
		system.clusterEnabled.Store(false)

		peerState, err := system.preShutdown()
		require.NoError(t, err)
		assert.Nil(t, peerState)
	})

	t.Run("returns nil when cluster is nil", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.relocationEnabled.Store(true)
		system.cluster = nil

		peerState, err := system.preShutdown()
		require.NoError(t, err)
		assert.Nil(t, peerState)
	})

	t.Run("snapshots only live relocatable actors", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.relocationEnabled.Store(true)

		newActor := func(name string) *PID {
			pid := newPIDAt(system, name, 8080)
			pid.actor = NewMockActor()
			pid.setState(relocationState, true)
			pid.setState(runningState, true)
			return pid
		}

		running := newActor("running")

		// a stopped actor stays in the tree until DeathWatch removes it
		stopped := newActor("stopped")
		stopped.setState(runningState, false)

		// an actor whose shutdown is still in progress
		stopping := newActor("stopping")
		stopping.setState(stoppingState, true)

		notRelocatable := newActor("notRelocatable")
		notRelocatable.setState(relocationState, false)

		tree := system.tree()
		require.NoError(t, tree.addRootNode(running))
		for _, pid := range []*PID{stopped, stopping, notRelocatable} {
			require.NoError(t, tree.addNode(running, pid))
		}

		peerState, err := system.preShutdown()
		require.NoError(t, err)
		require.NotNil(t, peerState)

		actors := peerState.GetActors()
		require.Len(t, actors, 1)
		require.Contains(t, actors, running.ID())
	})
}

func TestIsPeerLeaving(t *testing.T) {
	reset := &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)}
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}

	testCases := []struct {
		name    string
		err     error
		leaving bool
	}{
		{name: "remoting disabled", err: gerrors.ErrRemotingDisabled, leaving: true},
		{name: "cluster disabled", err: gerrors.ErrClusterDisabled, leaving: true},
		{name: "connection refused", err: refused, leaving: true},
		{name: "connection reset", err: reset, leaving: true},
		{name: "connection closed by the peer", err: io.EOF, leaving: true},
		{name: "connection closed mid-frame", err: io.ErrUnexpectedEOF, leaving: true},
		{name: "closed duplex session", err: dynaport.ErrDuplexClosed, leaving: true},
		{name: "deadline", err: context.DeadlineExceeded, leaving: false},
		{name: "send failure", err: gerrors.ErrRemoteSendFailure, leaving: false},
		{name: "other failure", err: assert.AnError, leaving: false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.leaving, isPeerLeaving(fmt.Errorf("persist peer state: %w", tc.err)))
		})
	}
}

func TestPersistPeerStateToPeers(t *testing.T) {
	// replicationPeers returns the three peers selectOldestPeers keeps for a
	// replication factor of three, oldest first.
	replicationPeers := func() []*cluster.Peer {
		return []*cluster.Peer{
			{Host: "127.0.0.1", RemotingPort: 8081, PeersPort: 9001, CreatedAt: 1000},
			{Host: "127.0.0.1", RemotingPort: 8082, PeersPort: 9002, CreatedAt: 2000},
			{Host: "127.0.0.1", RemotingPort: 8083, PeersPort: 9003, CreatedAt: 3000},
		}
	}

	// newPeerState returns the snapshot the departing node replicates.
	newPeerState := func() *internalpb.PeerState {
		return internalpb.PeerState_builder{
			Host:      "127.0.0.1",
			PeersPort: 9000,
		}.Build()
	}

	t.Run("returns nil when peerState is nil", func(t *testing.T) {
		ctx := context.TODO()
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)

		err := system.persistPeerStateToPeers(ctx, nil)
		require.NoError(t, err)
	})

	t.Run("returns nil when no peers available", func(t *testing.T) {
		ctx := context.TODO()
		clusterMock := mockscluster.NewCluster(t)
		clusterMock.EXPECT().Peers(mock.Anything).Return([]*cluster.Peer{}, nil)

		system := newReplicationSystem(clusterMock)

		err := system.persistPeerStateToPeers(ctx, newPeerState())
		require.NoError(t, err)
	})

	t.Run("returns error when cluster.Peers fails", func(t *testing.T) {
		ctx := context.TODO()
		clusterMock := mockscluster.NewCluster(t)
		expectedErr := errors.New("cluster unavailable")
		clusterMock.EXPECT().Peers(mock.Anything).Return(nil, expectedErr)

		system := newReplicationSystem(clusterMock)

		err := system.persistPeerStateToPeers(ctx, newPeerState())
		require.Error(t, err)
		assert.Equal(t, expectedErr, err)
	})

	t.Run("returns nil once the replication quorum acknowledges", func(t *testing.T) {
		ctx := context.TODO()
		clusterMock := mockscluster.NewCluster(t)
		clusterMock.EXPECT().Peers(mock.Anything).Return(replicationPeers(), nil)

		// The third send is cancelled as soon as the quorum of two is reached,
		// so no single peer is guaranteed to be reached.
		remotingMock := mocksremote.NewClient(t)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8081, mock.Anything).Return(nil).Maybe()
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8082, mock.Anything).Return(nil).Maybe()
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8083, mock.Anything).Return(nil).Maybe()

		system := newReplicationSystem(clusterMock)
		system.remoting = remotingMock

		err := system.persistPeerStateToPeers(ctx, newPeerState())
		require.NoError(t, err)
	})

	t.Run("accepts a partial replication below the quorum", func(t *testing.T) {
		ctx := context.TODO()
		expectedErr := errors.New("peer unreachable")
		clusterMock := mockscluster.NewCluster(t)
		clusterMock.EXPECT().Peers(mock.Anything).Return(replicationPeers(), nil)

		remotingMock := mocksremote.NewClient(t)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8081, mock.Anything).Return(nil)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8082, mock.Anything).Return(expectedErr)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8083, mock.Anything).Return(expectedErr)

		system := newReplicationSystem(clusterMock)
		system.remoting = remotingMock

		err := system.persistPeerStateToPeers(ctx, newPeerState())
		require.NoError(t, err)
	})

	t.Run("returns the last failure when no peer acknowledges", func(t *testing.T) {
		ctx := context.TODO()
		expectedErr := errors.New("peer unreachable")
		clusterMock := mockscluster.NewCluster(t)
		clusterMock.EXPECT().Peers(mock.Anything).Return(replicationPeers(), nil)

		remotingMock := mocksremote.NewClient(t)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8081, mock.Anything).Return(expectedErr)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8082, mock.Anything).Return(expectedErr)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8083, mock.Anything).Return(expectedErr)

		system := newReplicationSystem(clusterMock)
		system.remoting = remotingMock

		err := system.persistPeerStateToPeers(ctx, newPeerState())
		require.Error(t, err)
		assert.ErrorIs(t, err, expectedErr)
		assert.ErrorContains(t, err, "failed to replicate state to any peer")
	})

	t.Run("reports a bare failure when every send is cancelled", func(t *testing.T) {
		ctx := context.TODO()
		clusterMock := mockscluster.NewCluster(t)
		clusterMock.EXPECT().Peers(mock.Anything).Return(replicationPeers(), nil)

		// A cancelled send is not counted as a peer failure, so no error is
		// carried over into the final message.
		remotingMock := mocksremote.NewClient(t)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8081, mock.Anything).Return(context.Canceled)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8082, mock.Anything).Return(context.Canceled)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8083, mock.Anything).Return(context.Canceled)

		system := newReplicationSystem(clusterMock)
		system.remoting = remotingMock

		err := system.persistPeerStateToPeers(ctx, newPeerState())
		require.Error(t, err)
		assert.EqualError(t, err, "failed to replicate state to any peer")
		assert.NotErrorIs(t, err, context.Canceled)
	})

	t.Run("returns nil when every peer is leaving the cluster", func(t *testing.T) {
		ctx := context.TODO()
		clusterMock := mockscluster.NewCluster(t)
		clusterMock.EXPECT().Peers(mock.Anything).Return(replicationPeers(), nil)

		// A stopping peer answers with one of the two sentinels, depending on
		// how far its own shutdown is. The client hands them over wrapped or
		// bare.
		remotingMock := mocksremote.NewClient(t)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8081, mock.Anything).Return(gerrors.ErrRemotingDisabled)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8082, mock.Anything).Return(gerrors.ErrClusterDisabled)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8083, mock.Anything).Return(fmt.Errorf("peer answered: %w", gerrors.ErrRemotingDisabled))

		system := newReplicationSystem(clusterMock)
		system.remoting = remotingMock

		err := system.persistPeerStateToPeers(ctx, newPeerState())
		require.NoError(t, err)
	})

	t.Run("hands the state to a younger peer when the oldest peers are leaving", func(t *testing.T) {
		ctx := context.TODO()

		// The three oldest peers are stopping, the fourth keeps running. The
		// fourth is only contacted once the first three have answered.
		peers := append(replicationPeers(), &cluster.Peer{Host: "127.0.0.1", RemotingPort: 8084, PeersPort: 9004, CreatedAt: 4000})
		clusterMock := mockscluster.NewCluster(t)
		clusterMock.EXPECT().Peers(mock.Anything).Return(peers, nil)

		remotingMock := mocksremote.NewClient(t)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8081, mock.Anything).Return(gerrors.ErrRemotingDisabled)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8082, mock.Anything).Return(gerrors.ErrClusterDisabled)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8083, mock.Anything).Return(syscall.ECONNREFUSED)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8084, mock.Anything).Return(nil)

		system := newReplicationSystem(clusterMock)
		system.remoting = remotingMock

		err := system.persistPeerStateToPeers(ctx, newPeerState())
		require.NoError(t, err)
	})

	t.Run("returns the failure of a younger peer when the oldest peers are leaving", func(t *testing.T) {
		ctx := context.TODO()
		expectedErr := errors.New("peer unreachable")

		// The fourth peer may be a running node that never got the state, so
		// the three leaving peers do not hide its failure.
		peers := append(replicationPeers(), &cluster.Peer{Host: "127.0.0.1", RemotingPort: 8084, PeersPort: 9004, CreatedAt: 4000})
		clusterMock := mockscluster.NewCluster(t)
		clusterMock.EXPECT().Peers(mock.Anything).Return(peers, nil)

		remotingMock := mocksremote.NewClient(t)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8081, mock.Anything).Return(gerrors.ErrRemotingDisabled)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8082, mock.Anything).Return(gerrors.ErrRemotingDisabled)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8083, mock.Anything).Return(gerrors.ErrRemotingDisabled)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8084, mock.Anything).Return(expectedErr)

		system := newReplicationSystem(clusterMock)
		system.remoting = remotingMock

		err := system.persistPeerStateToPeers(ctx, newPeerState())
		require.Error(t, err)
		assert.ErrorIs(t, err, expectedErr)
		assert.ErrorContains(t, err, "failed to replicate state to any peer")
	})

	t.Run("contacts only the oldest peers when they take the state", func(t *testing.T) {
		ctx := context.TODO()

		// The fourth peer has no expectation: a call to it fails the test.
		peers := append(replicationPeers(), &cluster.Peer{Host: "127.0.0.1", RemotingPort: 8084, PeersPort: 9004, CreatedAt: 4000})
		clusterMock := mockscluster.NewCluster(t)
		clusterMock.EXPECT().Peers(mock.Anything).Return(peers, nil)

		remotingMock := mocksremote.NewClient(t)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8081, mock.Anything).Return(nil)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8082, mock.Anything).Return(gerrors.ErrRemotingDisabled)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8083, mock.Anything).Return(gerrors.ErrRemotingDisabled)

		system := newReplicationSystem(clusterMock)
		system.remoting = remotingMock

		err := system.persistPeerStateToPeers(ctx, newPeerState())
		require.NoError(t, err)
	})

	t.Run("returns nil when a stopped peer closed the connection left open", func(t *testing.T) {
		ctx := context.TODO()
		port := dynaport.Get(1)[0]

		// A real node that has stopped: it closed its remoting listener and
		// the connection the client opened before the stop.
		peer, err := NewActorSystem("stoppedPeer", WithRemote(remote.NewConfig("127.0.0.1", port)), WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, peer.Start(ctx))

		remoting := remoteclient.NewClient()
		t.Cleanup(remoting.Close)

		// the peer state sent while the peer runs opens the connection; the
		// peer is not clustered, which it reports
		err = remoting.PersistPeerState(ctx, "127.0.0.1", port, newPeerState())
		require.ErrorIs(t, err, gerrors.ErrClusterDisabled)

		clusterMock := mockscluster.NewCluster(t)
		clusterMock.EXPECT().Peers(mock.Anything).Return([]*cluster.Peer{
			{Host: "127.0.0.1", RemotingPort: port, PeersPort: 9001, CreatedAt: 1000},
		}, nil)

		system := newReplicationSystem(clusterMock)
		system.remoting = remoting

		// membership still lists the peer, and the peer state goes out right
		// after the stop, on the connection the stopped peer closes
		require.NoError(t, peer.Stop(ctx))
		require.NoError(t, system.persistPeerStateToPeers(ctx, newPeerState()))
	})

	t.Run("returns nil when the listed peers refuse the connection", func(t *testing.T) {
		ctx := context.TODO()

		// Nothing listens on these ports: the peers have closed their remoting
		// server but membership still lists them. The real client is used so
		// the refusal is the error a stopped peer produces on a new connection.
		ports := dynaport.Get(2)
		clusterMock := mockscluster.NewCluster(t)
		clusterMock.EXPECT().Peers(mock.Anything).Return([]*cluster.Peer{
			{Host: "127.0.0.1", RemotingPort: ports[0], PeersPort: 9001, CreatedAt: 1000},
			{Host: "127.0.0.1", RemotingPort: ports[1], PeersPort: 9002, CreatedAt: 2000},
		}, nil)

		remoting := remoteclient.NewClient()
		t.Cleanup(remoting.Close)

		system := newReplicationSystem(clusterMock)
		system.remoting = remoting

		err := system.persistPeerStateToPeers(ctx, newPeerState())
		require.NoError(t, err)
	})

	t.Run("returns the failure of a peer that does not answer in time", func(t *testing.T) {
		ctx := context.TODO()
		clusterMock := mockscluster.NewCluster(t)
		clusterMock.EXPECT().Peers(mock.Anything).Return(replicationPeers(), nil)

		// A peer that times out may be a running node behind a network fault,
		// so it is a failed handover even next to peers that are gone.
		remotingMock := mocksremote.NewClient(t)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8081, mock.Anything).Return(syscall.ECONNREFUSED)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8082, mock.Anything).Return(gerrors.ErrRemotingDisabled)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8083, mock.Anything).Return(gerrors.ErrRequestTimeout)

		system := newReplicationSystem(clusterMock)
		system.remoting = remotingMock

		err := system.persistPeerStateToPeers(ctx, newPeerState())
		require.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrRequestTimeout)
		assert.ErrorContains(t, err, "failed to replicate state to any peer")
	})

	t.Run("returns the failure of a peer that is not leaving", func(t *testing.T) {
		ctx := context.TODO()
		expectedErr := errors.New("peer unreachable")
		clusterMock := mockscluster.NewCluster(t)
		clusterMock.EXPECT().Peers(mock.Anything).Return(replicationPeers(), nil)

		// One peer may still be a survivor that never got the state, so the
		// leaving peers do not hide its failure.
		remotingMock := mocksremote.NewClient(t)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8081, mock.Anything).Return(gerrors.ErrRemotingDisabled)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8082, mock.Anything).Return(gerrors.ErrRemotingDisabled)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8083, mock.Anything).Return(expectedErr)

		system := newReplicationSystem(clusterMock)
		system.remoting = remotingMock

		err := system.persistPeerStateToPeers(ctx, newPeerState())
		require.Error(t, err)
		assert.ErrorIs(t, err, expectedErr)
		assert.ErrorContains(t, err, "failed to replicate state to any peer")
	})

	t.Run("accepts one acknowledgement next to leaving peers", func(t *testing.T) {
		ctx := context.TODO()
		clusterMock := mockscluster.NewCluster(t)
		clusterMock.EXPECT().Peers(mock.Anything).Return(replicationPeers(), nil)

		remotingMock := mocksremote.NewClient(t)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8081, mock.Anything).Return(nil)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8082, mock.Anything).Return(gerrors.ErrRemotingDisabled)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8083, mock.Anything).Return(gerrors.ErrClusterDisabled)

		system := newReplicationSystem(clusterMock)
		system.remoting = remotingMock

		err := system.persistPeerStateToPeers(ctx, newPeerState())
		require.NoError(t, err)
	})

	t.Run("returns an error when the parent context is cancelled before any acknowledgement", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// release keeps every send in flight until the subtest is over, so the
		// only way out of the collection loop is the parent cancellation.
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		started := make(chan struct{}, 3)

		clusterMock := mockscluster.NewCluster(t)
		clusterMock.EXPECT().Peers(mock.Anything).Return(replicationPeers(), nil)

		block := func(context.Context, string, int, *internalpb.PeerState) error {
			started <- struct{}{}
			<-release
			return nil
		}

		remotingMock := mocksremote.NewClient(t)

		for _, port := range []int{8081, 8082, 8083} {
			remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", port, mock.Anything).RunAndReturn(block).Maybe()
		}

		system := newReplicationSystem(clusterMock)
		system.remoting = remotingMock

		go func() {
			<-started
			cancel()
		}()

		err := system.persistPeerStateToPeers(ctx, newPeerState())
		require.Error(t, err)
		assert.ErrorContains(t, err, "replication interrupted")
	})

	t.Run("returns nil when the parent context is cancelled after one acknowledgement", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		done := make(chan struct{})

		clusterMock := mockscluster.NewCluster(t)
		clusterMock.EXPECT().Peers(mock.Anything).Return(replicationPeers(), nil)

		block := func(context.Context, string, int, *internalpb.PeerState) error {
			<-release
			return nil
		}

		remotingMock := mocksremote.NewClient(t)
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8081, mock.Anything).
			RunAndReturn(func(context.Context, string, int, *internalpb.PeerState) error {
				close(done)
				return nil
			})
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8082, mock.Anything).RunAndReturn(block).Maybe()
		remotingMock.EXPECT().PersistPeerState(mock.Anything, "127.0.0.1", 8083, mock.Anything).RunAndReturn(block).Maybe()

		system := newReplicationSystem(clusterMock)
		system.remoting = remotingMock

		go func() {
			<-done
			// Let the collection loop count the acknowledgement before the
			// parent cancellation makes both select cases ready.
			pause.For(500 * time.Millisecond)
			cancel()
		}()

		err := system.persistPeerStateToPeers(ctx, newPeerState())
		require.NoError(t, err)
	})
}

func TestPruneRemoteWatchesForHost(t *testing.T) {
	ctx := context.Background()
	host := "127.0.0.1"
	ports := dynaport.Get(1)

	newSystem := func(t *testing.T) *actorSystem {
		t.Helper()
		sys, err := NewActorSystem("prune-test",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))
		t.Cleanup(func() { _ = sys.Stop(ctx) })
		pause.For(time.Second)
		return sys.(*actorSystem)
	}

	t.Run("empty nodeAddress is a no-op", func(t *testing.T) {
		sys := newSystem(t)
		require.NotPanics(t, func() {
			sys.pruneRemoteWatchesForHost(ctx, "", time.Now())
		})
	})

	t.Run("unknown host with no entries is a no-op", func(t *testing.T) {
		sys := newSystem(t)
		require.NotPanics(t, func() {
			sys.pruneRemoteWatchesForHost(ctx, "10.99.99.99:7000", time.Now())
		})
	})

	t.Run("watcher entries are dropped silently", func(t *testing.T) {
		sys := newSystem(t)
		pid, err := sys.Spawn(ctx, "local-actor", NewMockActor())
		require.NoError(t, err)

		watcherAddr := address.New("remoteWatcher", "remoteSys", "10.0.0.1", 9000)
		sys.remoteWatches.addWatcher(pid.ID(), watcherAddr)

		sys.pruneRemoteWatchesForHost(ctx, "10.0.0.1:7000", time.Now())

		require.Empty(t, sys.remoteWatches.watchersFor(pid.ID()))
	})

	t.Run("watchee entries deliver synthesized Terminated with deathTime", func(t *testing.T) {
		sys := newSystem(t)
		probe := NewMockTerminatedProbeActor()
		pid, err := sys.Spawn(ctx, "watcher-actor", probe)
		require.NoError(t, err)

		watcheeAddr := address.New("remoteWatchee", "remoteSys", "10.0.0.2", 9000)
		sys.remoteWatches.addWatchee(pid.ID(), watcheeAddr)

		deathTime := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
		sys.pruneRemoteWatchesForHost(ctx, "10.0.0.2:7000", deathTime)

		select {
		case got := <-probe.received:
			require.True(t, got.terminatedAt.Equal(deathTime), "want %v got %v", deathTime, got.terminatedAt)
			require.NotNil(t, got.actorPath)
			require.Equal(t, watcheeAddr.String(), got.actorPath.String())
		case <-time.After(2 * time.Second):
			t.Fatal("did not receive synthesized Terminated")
		}

		require.Empty(t, sys.remoteWatches.watcheesFor(pid.ID()))
	})

	t.Run("missing local watcher pid is skipped without panic", func(t *testing.T) {
		sys := newSystem(t)
		watcheeAddr := address.New("remoteWatchee", "remoteSys", "10.0.0.3", 9000)
		sys.remoteWatches.addWatchee("goakt://prune-test@127.0.0.1:0/ghost", watcheeAddr)

		require.NotPanics(t, func() {
			sys.pruneRemoteWatchesForHost(ctx, "10.0.0.3:7000", time.Now())
		})
		require.Empty(t, sys.remoteWatches.watcheesFor("goakt://prune-test@127.0.0.1:0/ghost"))
	})

	t.Run("malformed nodeAddress falls back to using it as-is", func(t *testing.T) {
		sys := newSystem(t)
		// Register a watchee with host == the literal string used as nodeAddress.
		watcheeAddr := address.New("x", "remoteSys", "weirdhost", 9000)
		probe := NewMockTerminatedProbeActor()
		pid, err := sys.Spawn(ctx, "fallback-watcher", probe)
		require.NoError(t, err)
		sys.remoteWatches.addWatchee(pid.ID(), watcheeAddr)

		sys.pruneRemoteWatchesForHost(ctx, "weirdhost", time.Now())

		select {
		case <-probe.received:
		case <-time.After(2 * time.Second):
			t.Fatal("malformed nodeAddress did not trigger synthesized Terminated")
		}
	})
}

// TestBeginEndRelocation verifies the in-flight relocation job registry:
// duplicate departures are ignored while in flight, distinct addresses proceed
// concurrently, and a completed address can rebalance again (regression for the
// old rebalancedNodes set that never evicted entries).
// TestClusterReadTimeout verifies the shared accessor behind the registry scan
// budgets: the user-configured cluster read timeout wins, and the caller's
// fallback applies when clustering is not configured or the value is unset.
func TestClusterReadTimeout(t *testing.T) {
	system, err := NewActorSystem("test", WithLogger(log.DiscardLogger))
	require.NoError(t, err)

	sys := system.(*actorSystem)

	// no cluster config: the fallback applies
	require.Nil(t, sys.clusterConfig)
	assert.Equal(t, 2*time.Second, sys.clusterReadTimeout(2*time.Second))

	// cluster config without an explicit read timeout: the fallback applies
	sys.clusterConfig = NewClusterConfig()
	sys.clusterConfig.readTimeout = 0
	assert.Equal(t, 2*time.Second, sys.clusterReadTimeout(2*time.Second))

	// user-configured read timeout wins over the fallback
	sys.clusterConfig = NewClusterConfig().WithReadTimeout(5 * time.Second)
	assert.Equal(t, 5*time.Second, sys.clusterReadTimeout(2*time.Second))
}

func TestBeginEndRelocation(t *testing.T) {
	system, err := NewActorSystem("test", WithLogger(log.DiscardLogger))
	require.NoError(t, err)

	sys := system.(*actorSystem)

	peerState := internalpb.PeerState_builder{Host: "127.0.0.1", PeersPort: 9000}.Build()
	require.True(t, sys.beginRelocation("127.0.0.1:9000", peerState))
	// a duplicate NodeLeft for an in-flight relocation is ignored
	require.False(t, sys.beginRelocation("127.0.0.1:9000", peerState))

	got, ok := sys.relocationJob("127.0.0.1:9000")
	require.True(t, ok)
	require.Same(t, peerState, got)

	// distinct departed nodes relocate concurrently
	require.True(t, sys.beginRelocation("127.0.0.2:9000", peerState))

	// after completion the same address can be rebalanced again
	sys.endRelocation("127.0.0.1:9000")
	_, ok = sys.relocationJob("127.0.0.1:9000")
	require.False(t, ok)
	require.True(t, sys.beginRelocation("127.0.0.1:9000", peerState))
}

// TestDeriveRelocationSetFromRegistry verifies the crash-recovery fallback that
// reconstructs a departed node's relocation set from the replicated registry
// when no graceful-shutdown snapshot exists.
func TestDeriveRelocationSetFromRegistry(t *testing.T) {
	const (
		departedPeerAddress = "127.0.0.2:9000"
		departedHost        = "127.0.0.2"
		departedRemoting    = 7000
	)

	t.Run("derives only relocatable actors and grains hosted on the departed node", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.peerRemotingPorts.Set(departedPeerAddress, departedRemoting)

		// ActorsByHost/GrainsByHost already filter to the departed node's
		// host:port in the cluster layer, so the mock returns only records on the
		// departed node; deriveRelocationSetFromRegistry then applies the
		// relocatable and system-name filters.
		actors := []*internalpb.Actor{
			// included: relocatable actor on the departed node
			internalpb.Actor_builder{Address: address.New("worker-1", system.name, departedHost, departedRemoting).String(), Relocatable: true}.Build(),
			// excluded from the set, returned as a stale claim: not relocatable
			internalpb.Actor_builder{Address: address.New("worker-2", system.name, departedHost, departedRemoting).String(), Relocatable: false, IncarnationId: "stale"}.Build(),
			// excluded: system actor
			internalpb.Actor_builder{Address: address.New("GoAktSystemGuardian", system.name, departedHost, departedRemoting).String(), Relocatable: true}.Build(),
		}

		grains := []*internalpb.Grain{
			// included: grain on the departed node
			internalpb.Grain_builder{GrainId: internalpb.GrainId_builder{Kind: "k", Name: "g1", Value: "k/g1"}.Build(), Host: departedHost, Port: departedRemoting}.Build(),
			// excluded: system grain
			internalpb.Grain_builder{GrainId: internalpb.GrainId_builder{Kind: "k", Name: "GoAktSystemGuardian", Value: "k/GoAktSystemGuardian"}.Build(), Host: departedHost, Port: departedRemoting}.Build(),
		}

		clusterMock.EXPECT().ActorsByHost(mock.Anything, departedHost, departedRemoting, mock.Anything).Return(actors, nil).Once()
		clusterMock.EXPECT().GrainsByHost(mock.Anything, departedHost, departedRemoting, mock.Anything).Return(grains, nil).Once()

		state, claims, ok := system.deriveRelocationSetFromRegistry(context.Background(), departedPeerAddress)
		require.True(t, ok)
		require.NotNil(t, state)

		assert.Equal(t, departedHost, state.GetHost())
		assert.Equal(t, int32(9000), state.GetPeersPort())
		assert.Equal(t, int32(departedRemoting), state.GetRemotingPort())

		require.Len(t, state.GetActors(), 1)
		_, hasWorker1 := state.GetActors()["worker-1"]
		assert.True(t, hasWorker1)

		require.Len(t, state.GetGrains(), 1)
		_, hasG1 := state.GetGrains()["k/g1"]
		assert.True(t, hasG1)

		// the scan only collects the claim; RemoveActor is not expected on the
		// mock, so a removal here fails the test as an unexpected call
		require.Len(t, claims, 1)
		assert.Equal(t, staleClaim{qualifiedName: "worker-2", incarnationID: "stale"}, claims[0])
	})

	t.Run("leaves singletons and unfenced records out of the claims", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.peerRemotingPorts.Set(departedPeerAddress, departedRemoting)

		singleton := internalpb.Actor_builder{Address: address.New("single", system.name, departedHost, departedRemoting).String(), Relocatable: false, IncarnationId: "s"}.Build()
		singleton.SetSingleton(internalpb.SingletonSpec_builder{MaxRetries: 1}.Build())
		unfenced := internalpb.Actor_builder{Address: address.New("legacy", system.name, departedHost, departedRemoting).String(), Relocatable: false}.Build()

		clusterMock.EXPECT().ActorsByHost(mock.Anything, departedHost, departedRemoting, mock.Anything).Return([]*internalpb.Actor{singleton, unfenced}, nil).Once()
		clusterMock.EXPECT().GrainsByHost(mock.Anything, departedHost, departedRemoting, mock.Anything).Return(nil, nil).Once()

		state, claims, ok := system.deriveRelocationSetFromRegistry(context.Background(), departedPeerAddress)
		require.True(t, ok)
		require.NotNil(t, state)
		assert.Empty(t, state.GetActors())
		assert.Empty(t, claims)
	})

	t.Run("keeps a non-relocatable reliable endpoint in the set without a claim", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.peerRemotingPorts.Set(departedPeerAddress, departedRemoting)

		endpoint := internalpb.Actor_builder{
			Address:          address.New("orders", system.name, departedHost, departedRemoting).String(),
			Relocatable:      false,
			IncarnationId:    "e",
			ReliableDelivery: producerDeliveryConfig("orders-consumer").toProto(),
		}.Build()

		clusterMock.EXPECT().ActorsByHost(mock.Anything, departedHost, departedRemoting, mock.Anything).Return([]*internalpb.Actor{endpoint}, nil).Once()
		clusterMock.EXPECT().GrainsByHost(mock.Anything, departedHost, departedRemoting, mock.Anything).Return(nil, nil).Once()

		state, claims, ok := system.deriveRelocationSetFromRegistry(context.Background(), departedPeerAddress)
		require.True(t, ok)
		require.NotNil(t, state)
		require.Len(t, state.GetActors(), 1)
		_, hasEndpoint := state.GetActors()["orders"]
		assert.True(t, hasEndpoint)
		assert.Empty(t, claims)
	})

	t.Run("returns false when a port does not fit int32", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)

		// a peers port beyond math.MaxInt32 parses as an int but must be
		// rejected by the bounds-checked conversion instead of truncating
		// silently into the wire record
		system.peerRemotingPorts.Set("127.0.0.2:2147483648", departedRemoting)
		state, _, ok := system.deriveRelocationSetFromRegistry(context.Background(), "127.0.0.2:2147483648")
		require.False(t, ok)
		assert.Nil(t, state)

		// an out-of-range cached remoting port is rejected the same way
		system.peerRemotingPorts.Set(departedPeerAddress, math.MaxInt32+1)
		state, _, ok = system.deriveRelocationSetFromRegistry(context.Background(), departedPeerAddress)
		require.False(t, ok)
		assert.Nil(t, state)
	})

	t.Run("returns false when the remoting port is not cached", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		// no cache entry for the departed peer address

		state, _, ok := system.deriveRelocationSetFromRegistry(context.Background(), departedPeerAddress)
		assert.False(t, ok)
		assert.Nil(t, state)
	})

	t.Run("returns false on an unparseable peer address", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)

		state, _, ok := system.deriveRelocationSetFromRegistry(context.Background(), "not-an-address")
		assert.False(t, ok)
		assert.Nil(t, state)
	})

	t.Run("returns false when the peer port is not numeric", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)

		state, _, ok := system.deriveRelocationSetFromRegistry(context.Background(), "127.0.0.2:notaport")
		assert.False(t, ok)
		assert.Nil(t, state)
	})

	t.Run("floors the scan budget at the recovery timeout", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.peerRemotingPorts.Set(departedPeerAddress, departedRemoting)

		// a lookup-sized read timeout must not abandon the crash-recovery scan:
		// the recovery floor wins
		system.clusterConfig = &ClusterConfig{readTimeout: 3 * time.Second}

		clusterMock.EXPECT().ActorsByHost(mock.Anything, departedHost, departedRemoting, relocationDeriveScanTimeout).Return(nil, nil).Once()
		clusterMock.EXPECT().GrainsByHost(mock.Anything, departedHost, departedRemoting, relocationDeriveScanTimeout).Return(nil, nil).Once()

		state, _, ok := system.deriveRelocationSetFromRegistry(context.Background(), departedPeerAddress)
		require.True(t, ok)
		require.NotNil(t, state)
	})

	t.Run("honors a configured read timeout above the recovery floor", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.peerRemotingPorts.Set(departedPeerAddress, departedRemoting)

		readTimeout := relocationDeriveScanTimeout + time.Minute
		system.clusterConfig = &ClusterConfig{readTimeout: readTimeout}

		clusterMock.EXPECT().ActorsByHost(mock.Anything, departedHost, departedRemoting, readTimeout).Return(nil, nil).Once()
		clusterMock.EXPECT().GrainsByHost(mock.Anything, departedHost, departedRemoting, readTimeout).Return(nil, nil).Once()

		state, _, ok := system.deriveRelocationSetFromRegistry(context.Background(), departedPeerAddress)
		require.True(t, ok)
		require.NotNil(t, state)
	})

	t.Run("skips actors with unparseable addresses", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.peerRemotingPorts.Set(departedPeerAddress, departedRemoting)

		actors := []*internalpb.Actor{
			// relocatable but with an address that cannot be parsed: skipped
			internalpb.Actor_builder{Address: "not-an-address", Relocatable: true}.Build(),
		}
		clusterMock.EXPECT().ActorsByHost(mock.Anything, departedHost, departedRemoting, mock.Anything).Return(actors, nil).Once()
		clusterMock.EXPECT().GrainsByHost(mock.Anything, departedHost, departedRemoting, mock.Anything).Return(nil, nil).Once()

		state, _, ok := system.deriveRelocationSetFromRegistry(context.Background(), departedPeerAddress)
		require.True(t, ok)
		require.NotNil(t, state)
		assert.Empty(t, state.GetActors())
	})

	t.Run("returns false when the actor scan fails", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.peerRemotingPorts.Set(departedPeerAddress, departedRemoting)

		clusterMock.EXPECT().ActorsByHost(mock.Anything, departedHost, departedRemoting, mock.Anything).Return(nil, assert.AnError).Once()

		state, _, ok := system.deriveRelocationSetFromRegistry(context.Background(), departedPeerAddress)
		assert.False(t, ok)
		assert.Nil(t, state)
	})

	t.Run("returns false when the grain scan fails", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.peerRemotingPorts.Set(departedPeerAddress, departedRemoting)

		clusterMock.EXPECT().ActorsByHost(mock.Anything, departedHost, departedRemoting, mock.Anything).Return(nil, nil).Once()
		clusterMock.EXPECT().GrainsByHost(mock.Anything, departedHost, departedRemoting, mock.Anything).Return(nil, assert.AnError).Once()

		state, _, ok := system.deriveRelocationSetFromRegistry(context.Background(), departedPeerAddress)
		assert.False(t, ok)
		assert.Nil(t, state)
	})

	t.Run("derives an empty set when no records match the departed node", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.peerRemotingPorts.Set(departedPeerAddress, departedRemoting)

		clusterMock.EXPECT().ActorsByHost(mock.Anything, departedHost, departedRemoting, mock.Anything).Return(nil, nil).Once()
		clusterMock.EXPECT().GrainsByHost(mock.Anything, departedHost, departedRemoting, mock.Anything).Return(nil, nil).Once()

		state, _, ok := system.deriveRelocationSetFromRegistry(context.Background(), departedPeerAddress)
		require.True(t, ok)
		require.NotNil(t, state)
		assert.Empty(t, state.GetActors())
		assert.Empty(t, state.GetGrains())
		// the leader treats an empty set as nothing to rebalance
		assert.False(t, system.shouldRebalance(state))
	})
}

// TestPeerRemotingPortsCache verifies the peers-address -> remoting-port cache
// helpers used by crash recovery.
func TestPeerRemotingPortsCache(t *testing.T) {
	clusterMock := mockscluster.NewCluster(t)
	system := newReplicationSystem(clusterMock)

	_, ok := system.peerRemotingPort("127.0.0.9:9000")
	assert.False(t, ok)

	system.peerRemotingPorts.Set("127.0.0.9:9000", 7000)
	port, ok := system.peerRemotingPort("127.0.0.9:9000")
	require.True(t, ok)
	assert.Equal(t, 7000, port)

	system.forgetPeerRemotingPort("127.0.0.9:9000")
	_, ok = system.peerRemotingPort("127.0.0.9:9000")
	assert.False(t, ok)
}

// TestResetSynchronizesWithGuardedGetters verifies reset does not race with
// the locker-guarded field getters: shutdown does not wait for in-flight actor
// turns to drain, so a turn may still read these fields while reset clears
// them.
func TestResetSynchronizesWithGuardedGetters(t *testing.T) {
	system, err := NewActorSystem("test", WithLogger(log.DiscardLogger))
	require.NoError(t, err)

	sys := system.(*actorSystem)
	sys.clusterStore = &MockRecordingPeerStateStore{}

	done := make(chan struct{})

	go func() {
		defer close(done)

		for i := 0; i < 200; i++ {
			sys.getClusterStore()
			sys.getDataCenterController()
		}
	}()

	sys.reset()
	<-done

	assert.Nil(t, sys.getClusterStore())
}

func TestCleanupClusterRemovesReliableCompanionRecord(t *testing.T) {
	newEndpointPID := func(system *actorSystem, name string) *PID {
		addr := address.New(name, system.name, "127.0.0.1", 8080)
		return &PID{
			address:     addr,
			path:        newPath(addr),
			actorSystem: system,
			companion:   &pidCompanion{reliableDelivery: producerDeliveryConfig("orders-consumer")},
		}
	}

	t.Run("removes the endpoint and its controller record", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)

		endpoint := newEndpointPID(system, "orders-producer")
		companionName := reliableCompanionName(ReliableControllerRoleProducer, endpoint.incarnationID())

		// the endpoint record is removed only while it carries this activation's
		// incarnation; the companion name already identifies the activation
		clusterMock.EXPECT().RemoveActor(mock.Anything, "orders-producer", endpoint.incarnationID()).Return(nil, nil).Once()
		clusterMock.EXPECT().RemoveActor(mock.Anything, companionName, cluster.AnyIncarnation).Return(nil, nil).Once()

		require.NoError(t, system.cleanupCluster(context.Background(), []*PID{endpoint}))
		clusterMock.AssertExpectations(t)
	})

	t.Run("leaves an endpoint record owned by another incarnation", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)

		endpoint := newEndpointPID(system, "orders-producer")
		companionName := reliableCompanionName(ReliableControllerRoleProducer, endpoint.incarnationID())
		reowned := internalpb.Actor_builder{Address: endpoint.getAddress().String(), IncarnationId: uuid.NewString()}.Build()

		clusterMock.EXPECT().RemoveActor(mock.Anything, "orders-producer", endpoint.incarnationID()).Return(reowned, nil).Once()
		clusterMock.EXPECT().RemoveActor(mock.Anything, companionName, cluster.AnyIncarnation).Return(nil, nil).Once()

		require.NoError(t, system.cleanupCluster(context.Background(), []*PID{endpoint}))
		clusterMock.AssertExpectations(t)
	})

	t.Run("controller record removal failure surfaces", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)

		endpoint := newEndpointPID(system, "orders-producer")
		companionName := reliableCompanionName(ReliableControllerRoleProducer, endpoint.incarnationID())

		clusterMock.EXPECT().RemoveActor(mock.Anything, "orders-producer", endpoint.incarnationID()).Return(nil, nil).Once()
		clusterMock.EXPECT().RemoveActor(mock.Anything, companionName, cluster.AnyIncarnation).Return(nil, assert.AnError).Once()

		require.Error(t, system.cleanupCluster(context.Background(), []*PID{endpoint}))
	})

	t.Run("ordinary actors remove only their own record", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)

		addr := address.New("worker", system.name, "127.0.0.1", 8080)
		plain := &PID{address: addr, path: newPath(addr), actorSystem: system}

		clusterMock.EXPECT().RemoveActor(mock.Anything, "worker", plain.incarnationID()).Return(nil, nil).Once()

		require.NoError(t, system.cleanupCluster(context.Background(), []*PID{plain}))
		clusterMock.AssertExpectations(t)
	})
}

func TestCleanupStaleLocalActorsReliableCompanion(t *testing.T) {
	t.Run("removes an orphaned controller record", func(t *testing.T) {
		// a companion record of a previous incarnation has no live local
		// controller: companions are never recovered, so the record is removed
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.actors = newTree()

		companionName := reliableCompanionName(ReliableControllerRoleProducer, uuid.NewString())
		record := internalpb.Actor_builder{
			Address: address.New(companionName, system.name, "127.0.0.1", 8080).String(),
			ReliableCompanion: internalpb.ReliableCompanionSpec_builder{
				Role:                  internalpb.ReliableControllerRole_RELIABLE_CONTROLLER_ROLE_PRODUCER,
				EndpointName:          "orders-producer",
				EndpointIncarnationId: uuid.NewString(),
			}.Build(),
		}.Build()

		clusterMock.EXPECT().Actors(mock.Anything, mock.Anything).Return([]*internalpb.Actor{record}, nil).Once()
		clusterMock.EXPECT().RemoveActor(mock.Anything, companionName, mock.Anything).Return(nil, nil).Once()

		require.NoError(t, system.cleanupStaleLocalActors(context.Background()))
		clusterMock.AssertExpectations(t)
	})

	t.Run("keeps the record of a live controller", func(t *testing.T) {
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.actors = newTree()

		companionName := reliableCompanionName(ReliableControllerRoleProducer, uuid.NewString())
		companionAddr := address.New(companionName, system.name, "127.0.0.1", 8080)
		companion := &PID{address: companionAddr, path: newPath(companionAddr), actorSystem: system}

		node := newPidNode(companion)
		indexNode(system.actors, node)

		record := internalpb.Actor_builder{
			Address: companionAddr.String(),
			ReliableCompanion: internalpb.ReliableCompanionSpec_builder{
				Role:                  internalpb.ReliableControllerRole_RELIABLE_CONTROLLER_ROLE_PRODUCER,
				EndpointName:          "orders-producer",
				EndpointIncarnationId: uuid.NewString(),
			}.Build(),
		}.Build()

		clusterMock.EXPECT().Actors(mock.Anything, mock.Anything).Return([]*internalpb.Actor{record}, nil).Once()

		require.NoError(t, system.cleanupStaleLocalActors(context.Background()))
		clusterMock.AssertExpectations(t)
	})

	t.Run("removes an orphaned controller record whatever its relocatable flag claims", func(t *testing.T) {
		// companions are rebuilt by their endpoint's spawn transaction, never
		// recovered from a record: a tampered relocatable flag must not route
		// the record into the recovery branch where it would silently leak
		clusterMock := mockscluster.NewCluster(t)
		system := newReplicationSystem(clusterMock)
		system.actors = newTree()

		companionName := reliableCompanionName(ReliableControllerRoleConsumer, uuid.NewString())
		record := internalpb.Actor_builder{
			Address:     address.New(companionName, system.name, "127.0.0.1", 8080).String(),
			Relocatable: true,
			ReliableCompanion: internalpb.ReliableCompanionSpec_builder{
				Role:                  internalpb.ReliableControllerRole_RELIABLE_CONTROLLER_ROLE_CONSUMER,
				EndpointName:          "orders-consumer",
				EndpointIncarnationId: uuid.NewString(),
			}.Build(),
		}.Build()

		clusterMock.EXPECT().Actors(mock.Anything, mock.Anything).Return([]*internalpb.Actor{record}, nil).Once()
		clusterMock.EXPECT().RemoveActor(mock.Anything, companionName, mock.Anything).Return(nil, nil).Once()

		require.NoError(t, system.cleanupStaleLocalActors(context.Background()))
		clusterMock.AssertExpectations(t)
	})
}

func TestDeriveRelocationSetIncludesReliableRecords(t *testing.T) {
	// a non-relocatable reliable endpoint joins the crash-derived set so the
	// relocation worker can withdraw its registry records; ordinary
	// non-relocatable actors and companion records stay excluded
	clusterMock := mockscluster.NewCluster(t)
	system := newReplicationSystem(clusterMock)

	peerAddress := "127.0.0.1:9100"
	system.peerRemotingPorts.Set(peerAddress, 7777)

	relocatable := internalpb.Actor_builder{
		Address:     address.New("worker", system.name, "127.0.0.1", 7777).String(),
		Relocatable: true,
	}.Build()
	pinned := internalpb.Actor_builder{
		Address: address.New("pinned", system.name, "127.0.0.1", 7777).String(),
	}.Build()
	reliable := internalpb.Actor_builder{
		Address:          address.New("orders-producer", system.name, "127.0.0.1", 7777).String(),
		ReliableDelivery: producerDeliveryConfig("orders-consumer").toProto(),
	}.Build()
	companion := internalpb.Actor_builder{
		Address: address.New(reliableCompanionName(ReliableControllerRoleProducer, uuid.NewString()), system.name, "127.0.0.1", 7777).String(),
		ReliableCompanion: internalpb.ReliableCompanionSpec_builder{
			Role:                  internalpb.ReliableControllerRole_RELIABLE_CONTROLLER_ROLE_PRODUCER,
			EndpointName:          "orders-producer",
			EndpointIncarnationId: uuid.NewString(),
		}.Build(),
	}.Build()

	clusterMock.EXPECT().ActorsByHost(mock.Anything, "127.0.0.1", 7777, mock.Anything).
		Return([]*internalpb.Actor{relocatable, pinned, reliable, companion}, nil).Once()
	clusterMock.EXPECT().GrainsByHost(mock.Anything, "127.0.0.1", 7777, mock.Anything).
		Return(nil, nil).Once()

	peerState, _, ok := system.deriveRelocationSetFromRegistry(context.Background(), peerAddress)
	require.True(t, ok)
	require.NotNil(t, peerState)

	names := make([]string, 0, len(peerState.GetActors()))
	for _, actor := range peerState.GetActors() {
		addr, err := address.Parse(actor.GetAddress())
		require.NoError(t, err)
		names = append(names, addr.Name())
	}

	assert.ElementsMatch(t, []string{"worker", "orders-producer"}, names)
}

// TestActorMetricsAggregation verifies the aggregated per-actor metrics
// callback: constant registration count, full instrument coverage per actor,
// attribute identity, value correctness, restart continuity, and the skip
// guards for nodes without cached attributes or with a cleared PID slot.
func TestActorMetricsAggregation(t *testing.T) {
	ctx := context.Background()

	prevProvider := otel.GetMeterProvider()
	meterProvider := NewMockRecordingMeterProvider()
	otel.SetMeterProvider(meterProvider)
	t.Cleanup(func() { otel.SetMeterProvider(prevProvider) })

	sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger), WithMetrics())
	require.NoError(t, err)
	require.NoError(t, sys.Start(ctx))
	t.Cleanup(func() { require.NoError(t, sys.Stop(ctx)) })

	parent, err := sys.Spawn(ctx, "parent", NewMockActor())
	require.NoError(t, err)
	require.NotNil(t, parent)

	child, err := parent.SpawnChild(ctx, "child", NewMockActor())
	require.NoError(t, err)
	require.NotNil(t, child)
	pause.For(500 * time.Millisecond)

	// exactly three callbacks exist regardless of the population: the system
	// callback, the aggregated actor callback and the scheduler callback.
	recording := meterProvider.meter
	require.Len(t, recording.callbacks, 3)

	observer := &MockAttrObserver{}
	for _, cb := range recording.callbacks {
		require.NoError(t, cb(ctx, observer))
	}

	perActor := groupRecordsByActor(observer.records)

	expectedInstruments := []string{
		"actor.children.count",
		"actor.stash.size",
		"actor.restart.count",
		"actor.processed.count",
		"actor.last.received.duration",
		"actor.uptime",
		"actor.deadletters.count",
		"actor.failure.count",
		"actor.reinstate.count",
		"actor.unhandled.count",
		"actor.mailbox.size",
	}

	for _, name := range []string{"parent", "child"} {
		instruments := perActor[name]
		require.NotNil(t, instruments, name)

		for _, instrument := range expectedInstruments {
			require.Contains(t, instruments, instrument, name)
		}
	}

	require.EqualValues(t, 1, perActor["parent"]["actor.children.count"])
	require.EqualValues(t, 0, perActor["child"]["actor.children.count"])

	// observable counters never record negative values
	for _, record := range observer.records {
		require.GreaterOrEqual(t, record.value, int64(0), record.instrument)
	}

	// every observation carries the full attribute identity
	var parentRecord *attrObserveRecord

	for i := range observer.records {
		if value, ok := observer.records[i].attrs.Value(attribute.Key("actor.name")); ok && value.AsString() == "parent" {
			parentRecord = &observer.records[i]
			break
		}
	}

	require.NotNil(t, parentRecord)
	systemAttr, ok := parentRecord.attrs.Value(attribute.Key("actor.system"))
	require.True(t, ok)
	require.Equal(t, "testSys", systemAttr.AsString())
	addressAttr, ok := parentRecord.attrs.Value(attribute.Key("actor.address"))
	require.True(t, ok)
	require.Equal(t, parent.ID(), addressAttr.AsString())
	kindAttr, ok := parentRecord.attrs.Value(attribute.Key("actor.kind"))
	require.True(t, ok)
	require.NotEmpty(t, kindAttr.AsString())

	// a restart neither adds a registration nor drops the actor from scrapes
	require.NoError(t, parent.Restart(ctx))
	pause.For(500 * time.Millisecond)

	require.Len(t, recording.callbacks, 3)

	observer = &MockAttrObserver{}
	for _, cb := range recording.callbacks {
		require.NoError(t, cb(ctx, observer))
	}
	require.Contains(t, actorNamesFromRecords(observer.records), "parent")

	// a tree node whose PID has no cached attributes is skipped
	sysImpl := sys.(*actorSystem)
	bare := newPIDAt(sys, "bare", 0)
	require.NoError(t, sysImpl.tree().addNode(parent, bare))

	observer = &MockAttrObserver{}
	for _, cb := range recording.callbacks {
		require.NoError(t, cb(ctx, observer))
	}
	require.NotContains(t, actorNamesFromRecords(observer.records), "bare")
	sysImpl.tree().deleteNode(bare)

	// a tree node whose PID slot was cleared concurrently is skipped
	childNode, ok := sysImpl.tree().node(child.ID())
	require.True(t, ok)
	stored := childNode.value()
	childNode.pid.Store(nil)

	observer = &MockAttrObserver{}
	for _, cb := range recording.callbacks {
		require.NoError(t, cb(ctx, observer))
	}
	require.NotContains(t, actorNamesFromRecords(observer.records), "child")
	childNode.pid.Store(stored)

	// an actor that is not running (suspended, stopping, or passivating) is
	// skipped until it is running again, except for actor.mailbox.size, which is
	// reported outside the live-only gate so a backlog growing behind an actor
	// that stopped consuming stays visible.
	child.setState(suspendedState, true)

	observer = &MockAttrObserver{}
	for _, cb := range recording.callbacks {
		require.NoError(t, cb(ctx, observer))
	}
	require.Equal(t, map[string]int64{"actor.mailbox.size": 0}, groupRecordsByActor(observer.records)["child"])

	child.setState(suspendedState, false)

	observer = &MockAttrObserver{}
	for _, cb := range recording.callbacks {
		require.NoError(t, cb(ctx, observer))
	}
	require.Contains(t, actorNamesFromRecords(observer.records), "child")

	// an actor whose PostStart has not been processed yet (a mid-restart
	// scrape window) is skipped so processed.count never observes -1. Here too
	// actor.mailbox.size is the one instrument that still reports, so a restart
	// loop does not hide the backlog that is piling up meanwhile.
	storedProcessed := child.processedCount.Load()
	child.processedCount.Store(0)

	observer = &MockAttrObserver{}
	for _, cb := range recording.callbacks {
		require.NoError(t, cb(ctx, observer))
	}
	require.Equal(t, map[string]int64{"actor.mailbox.size": 0}, groupRecordsByActor(observer.records)["child"])

	child.processedCount.Store(storedProcessed)

	observer = &MockAttrObserver{}
	for _, cb := range recording.callbacks {
		require.NoError(t, cb(ctx, observer))
	}
	require.Contains(t, actorNamesFromRecords(observer.records), "child")
}

// TestActorLifecycleCounters asserts that the per-kind lifecycle counters on the
// actor system record exactly one edge per spawn, per shutdown and per
// passivation, and that a restart records none of them: the teardown a restart
// performs belongs to actor.restart.count, not to actor.stopped.count.
func TestActorLifecycleCounters(t *testing.T) {
	ctx := context.TODO()

	sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, sys.Start(ctx))

	pause.For(time.Second)

	system, ok := sys.(*actorSystem)
	require.True(t, ok)

	kind := types.Name(NewMockActor())

	pid, err := sys.Spawn(ctx, "worker", NewMockActor(), WithLongLived())
	require.NoError(t, err)
	require.NotNil(t, pid)

	counters, ok := system.actorKinds.Get(kind)
	require.True(t, ok)
	require.EqualValues(t, 1, counters.spawned.Load())
	require.Zero(t, counters.stopped.Load())
	require.Zero(t, counters.passivated.Load())

	// a restart tears the actor down and brings it back: neither half is a
	// spawn or a stop.
	require.NoError(t, pid.Restart(ctx))
	pause.For(500 * time.Millisecond)

	require.EqualValues(t, 1, counters.spawned.Load())
	require.Zero(t, counters.stopped.Load())
	require.Zero(t, counters.passivated.Load())

	require.NoError(t, pid.Shutdown(ctx))
	pause.For(500 * time.Millisecond)

	require.EqualValues(t, 1, counters.spawned.Load())
	require.EqualValues(t, 1, counters.stopped.Load())
	require.Zero(t, counters.passivated.Load())

	// a passivating actor stops through doStop, never through Shutdown, so it
	// lands on its own counter.
	ephemeral, err := sys.Spawn(ctx, "ephemeral", NewMockActor(),
		WithPassivationStrategy(passivation.NewTimeBasedStrategy(passivateAfter)))
	require.NoError(t, err)
	require.NotNil(t, ephemeral)
	require.EqualValues(t, 2, counters.spawned.Load())

	require.Eventually(t, func() bool {
		return counters.passivated.Load() == 1
	}, 5*time.Second, 50*time.Millisecond)

	require.EqualValues(t, 1, counters.stopped.Load())
	require.NoError(t, sys.Stop(ctx))
}

// TestActorLifecycleCountersExcludeSystemActors asserts that the guardians and
// the other system actors never reach the lifecycle counters, the same
// exclusion the live-actor counter applies.
func TestActorLifecycleCountersExcludeSystemActors(t *testing.T) {
	ctx := context.TODO()

	sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, sys.Start(ctx))

	pause.For(time.Second)

	system, ok := sys.(*actorSystem)
	require.True(t, ok)
	require.Zero(t, system.actorKinds.Len())

	// stopping the system shuts every guardian down through the same Shutdown
	// path a user actor takes, so this is where the stop-side gate is exercised.
	require.NoError(t, sys.Stop(ctx))
	require.Zero(t, system.actorKinds.Len())
}

// TestHandleClusterEventCountsMembershipChurn asserts that the cluster events
// loop totals every membership edge it processes: a node joining moves the
// joined counter, a node leaving moves the left counter, and a leadership
// change moves neither.
func TestHandleClusterEventCountsMembershipChurn(t *testing.T) {
	clusterMock := mockscluster.NewCluster(t)
	system := newReplicationSystem(clusterMock)
	system.eventsStream = eventstream.New()
	system.remoteWatches = newRemoteWatchRegistry()

	clusterMock.EXPECT().Peers(mock.Anything).Return(nil, nil).Maybe()
	clusterMock.EXPECT().LastRebalanceEvent().Return(time.Time{}).Maybe()

	now := time.Now()
	peer := "127.0.0.1:3320"

	system.handleClusterEvent(&cluster.Event{
		Type:    cluster.NodeJoined,
		Payload: &cluster.NodeJoinedEvent{Address: peer, Timestamp: now},
	})

	require.EqualValues(t, 1, system.membersJoinedCount.Load())
	require.EqualValues(t, 0, system.membersLeftCount.Load())

	system.handleClusterEvent(&cluster.Event{
		Type:    cluster.NodeLeft,
		Payload: &cluster.NodeLeftEvent{Address: peer, Timestamp: now},
	})

	require.EqualValues(t, 1, system.membersJoinedCount.Load())
	require.EqualValues(t, 1, system.membersLeftCount.Load())

	system.handleClusterEvent(&cluster.Event{
		Type:    cluster.LeaderChanged,
		Payload: &cluster.LeaderChangedEvent{Address: peer, Timestamp: now},
	})

	require.EqualValues(t, 1, system.membersJoinedCount.Load())
	require.EqualValues(t, 1, system.membersLeftCount.Load())
}

// TestHandleNodeLeftEventAfterStop drives a NodeLeft through the handler of a
// node whose Stop reset the system while the event was being handled, which
// leaves the cluster store nil, and through a running node as the control.
func TestHandleNodeLeftEventAfterStop(t *testing.T) {
	const peer = "127.0.0.1:3320"

	newSystem := func(t *testing.T, leader bool) *actorSystem {
		clusterMock := mockscluster.NewCluster(t)
		clusterMock.EXPECT().LastRebalanceEvent().Return(time.Time{}).Maybe()
		clusterMock.EXPECT().IsLeader(mock.Anything).Return(leader).Maybe()

		system := newReplicationSystem(clusterMock)
		system.remoteWatches = newRemoteWatchRegistry()
		system.relocationEnabled.Store(true)
		return system
	}

	nodeLeft := &cluster.Event{
		Type:    cluster.NodeLeft,
		Payload: &cluster.NodeLeftEvent{Address: peer, Timestamp: time.Now()},
	}

	t.Run("non-leader ignores the departure once Stop cleared the store", func(t *testing.T) {
		system := newSystem(t, false)
		system.clusterStore = nil

		require.NotPanics(t, func() { system.handleNodeLeftEvent(nodeLeft) })
	})

	t.Run("leader ignores the departure once Stop cleared the store", func(t *testing.T) {
		system := newSystem(t, true)
		system.clusterStore = nil

		require.NotPanics(t, func() { system.handleNodeLeftEvent(nodeLeft) })
		system.relocationJobsLocker.Lock()
		require.Empty(t, system.relocationJobs)
		system.relocationJobsLocker.Unlock()
	})

	t.Run("non-leader removes the departed node's state from the store", func(t *testing.T) {
		system := newSystem(t, false)
		store := &MockRecordingPeerStateStore{}
		system.clusterStore = store

		system.handleNodeLeftEvent(nodeLeft)

		require.True(t, store.deleteCalled)
		require.Equal(t, peer, store.deletedAddr)
	})
}

// TestPoisonAllGrainsDrainsAFullMailbox drives shutdown against a grain whose
// bounded mailbox is full: the pill goes past the capacity, the grain handles
// the queued message once its turn is released, OnDeactivate runs, and Stop
// returns clean.
func TestPoisonAllGrainsDrainsAFullMailbox(t *testing.T) {
	ctx := context.Background()
	system, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, system.Start(ctx))

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	handled := atomic.NewInt32(0)

	blocking := &MockScriptedGrain{receive: func(gctx *GrainContext) {
		if handled.Inc() == 1 {
			entered <- struct{}{}
			<-release
		}
		gctx.NoErr()
	}}

	identity, err := system.GrainIdentity(ctx, "blocked-grain", func(context.Context) (Grain, error) {
		return blocking, nil
	}, WithGrainMailboxCapacity(1))
	require.NoError(t, err)

	// The first message parks the turn inside OnReceive and the second one
	// fills the bounded mailbox. Both sends block on their own
	// acknowledgment, hence the goroutines.
	parkedAck := make(chan error, 1)
	go func() { parkedAck <- system.TellGrain(ctx, identity, new(testpb.TestSend)) }()
	<-entered
	queuedAck := make(chan error, 1)
	go func() { queuedAck <- system.TellGrain(ctx, identity, new(testpb.TestSend)) }()

	pid, ok := system.(*actorSystem).grains.Get(identity.String())
	require.True(t, ok)
	require.Eventually(t, func() bool {
		return pid.boundedMailbox.Len() == 1
	}, 2*time.Second, 10*time.Millisecond)

	stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	stopped := make(chan error, 1)
	go func() { stopped <- system.Stop(stopCtx) }()

	// the pill is queued past the capacity, behind the queued message
	require.Eventually(t, func() bool {
		return pid.boundedMailbox.Len() == 2
	}, 2*time.Second, 10*time.Millisecond)
	close(release)

	require.NoError(t, <-stopped)
	require.NoError(t, <-parkedAck)
	require.NoError(t, <-queuedAck)
	require.EqualValues(t, 2, handled.Load())
	require.EqualValues(t, 1, blocking.deactivations.Load())

	_, ok = system.(*actorSystem).grains.Get(identity.String())
	require.False(t, ok)
}

// TestPoisonAllGrainsReportsFailedDeactivation drives shutdown against a grain
// whose OnDeactivate fails: Stop names the grain in its error instead of only
// logging it, and the grain is still removed from the registry.
func TestPoisonAllGrainsReportsFailedDeactivation(t *testing.T) {
	ctx := context.Background()
	system, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, system.Start(ctx))

	identity, err := system.GrainIdentity(ctx, "failing-grain", func(context.Context) (Grain, error) {
		return NewMockDeactivationFailingGrain(), nil
	})
	require.NoError(t, err)

	stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	stopErr := system.Stop(stopCtx)
	require.ErrorIs(t, stopErr, gerrors.ErrGrainDeactivationFailure)
	require.Contains(t, stopErr.Error(), identity.String())

	_, ok := system.(*actorSystem).grains.Get(identity.String())
	require.False(t, ok)
}

// TestPoisonAllGrainsGivesUpOnAStuckGrainAtTheDeadline drives shutdown
// against a grain that never leaves OnReceive: the pill waits behind it, and
// the shutdown context bounds how long Stop waits.
func TestPoisonAllGrainsGivesUpOnAStuckGrainAtTheDeadline(t *testing.T) {
	ctx := context.Background()
	system, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, system.Start(ctx))

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	blocking := &MockScriptedGrain{receive: func(gctx *GrainContext) {
		entered <- struct{}{}
		<-release
		gctx.NoErr()
	}}

	identity, err := system.GrainIdentity(ctx, "stuck-grain", func(context.Context) (Grain, error) {
		return blocking, nil
	}, WithGrainMailboxCapacity(1))
	require.NoError(t, err)

	go func() { _ = system.TellGrain(ctx, identity, new(testpb.TestSend)) }()
	<-entered

	stopCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()

	require.ErrorIs(t, system.Stop(stopCtx), context.DeadlineExceeded)
	require.Zero(t, blocking.deactivations.Load())
}

func TestRemotingWildcardBindAddress(t *testing.T) {
	t.Run("IPv4 wildcard listens on every interface and advertises a concrete address", func(t *testing.T) {
		ctx := context.TODO()
		remotingPort := dynaport.Get(1)[0]

		sys, err := NewActorSystem("test",
			WithLogger(log.DiscardLogger),
			WithRemote(remote.NewConfig("0.0.0.0", remotingPort)),
		)
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))

		t.Cleanup(func() {
			assert.NoError(t, sys.Stop(ctx))
		})

		requireConcreteHost(t, sys)
		host := sys.Host()

		// actors are addressed by the advertised host, as before
		pid, err := sys.Spawn(ctx, "actor", NewMockActor())
		require.NoError(t, err)
		assert.Equal(t, host, pid.getAddress().Host())
		assert.Equal(t, remotingPort, pid.getAddress().Port())

		// the listener accepts connections through loopback and through the advertised address
		dialRemoting(t, "127.0.0.1", remotingPort)
		dialRemoting(t, host, remotingPort)

		// remote operations addressed to the advertised host keep working
		addr, err := remoteclient.NewClient().RemoteLookup(ctx, host, remotingPort, "actor")
		require.NoError(t, err)
		require.NotNil(t, addr)
		assert.Equal(t, host, addr.Host())
	})

	t.Run("IPv6 wildcard listens for IPv4 and IPv6 peers", func(t *testing.T) {
		probe, err := net.Listen("tcp6", "[::1]:0")
		if err != nil {
			t.Skip("IPv6 not available:", err)
		}

		require.NoError(t, probe.Close())

		ctx := context.TODO()
		remotingPort := dynaport.Get(1)[0]

		sys, err := NewActorSystem("test",
			WithLogger(log.DiscardLogger),
			WithRemote(remote.NewConfig("::", remotingPort)),
		)
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))

		t.Cleanup(func() {
			assert.NoError(t, sys.Stop(ctx))
		})

		requireConcreteHost(t, sys)
		dialRemoting(t, "127.0.0.1", remotingPort)
		dialRemoting(t, "::1", remotingPort)
	})

	t.Run("hostname bind address keeps resolving before listening", func(t *testing.T) {
		ctx := context.TODO()
		remotingPort := dynaport.Get(1)[0]

		sys, err := NewActorSystem("test",
			WithLogger(log.DiscardLogger),
			WithRemote(remote.NewConfig("localhost", remotingPort)),
		)
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))

		t.Cleanup(func() {
			assert.NoError(t, sys.Stop(ctx))
		})

		assert.Equal(t, "127.0.0.1", sys.Host())
		assert.Equal(t, "127.0.0.1", sys.(*actorSystem).listenHost)
		dialRemoting(t, "127.0.0.1", remotingPort)
	})

	t.Run("concrete bind address listens on that address only", func(t *testing.T) {
		ctx := context.TODO()
		remotingPort := dynaport.Get(1)[0]

		sys, err := NewActorSystem("test",
			WithLogger(log.DiscardLogger),
			WithRemote(remote.NewConfig("127.0.0.1", remotingPort)),
		)
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))

		t.Cleanup(func() {
			assert.NoError(t, sys.Stop(ctx))
		})

		assert.Equal(t, "127.0.0.1", sys.Host())
		dialRemoting(t, "127.0.0.1", remotingPort)

		// the other interfaces stay closed, exactly as before
		other, err := dynaport.GetBindIP("0.0.0.0:0")
		require.NoError(t, err)

		if other != "127.0.0.1" {
			_, err = net.DialTimeout("tcp", net.JoinHostPort(other, strconv.Itoa(remotingPort)), time.Second)
			require.Error(t, err, "a concrete bind address must not listen on %s", other)
		}
	})
}

func TestClusterWildcardBindAddress(t *testing.T) {
	ctx := context.TODO()

	// the address a wildcard advertises, computed the same way the actor system does
	advertised, err := dynaport.GetBindIP("0.0.0.0:0")
	require.NoError(t, err)

	srv := startNatsServer(t)
	t.Cleanup(srv.Shutdown)

	newNode := func() (ActorSystem, int) {
		ports := dynaport.Get(3)
		discoveryPort, remotingPort, peersPort := ports[0], ports[1], ports[2]

		// the provider registers the advertised address, the same one the node advertises
		provider := createNATsProvider(srv.Addr().String())(t, advertised, discoveryPort)

		clusterConfig := NewClusterConfig().
			WithKinds(new(MockActor)).
			WithDiscoveryPort(discoveryPort).
			WithPeersPort(peersPort).
			WithReplicaCount(1).
			WithMinimumPeersQuorum(1).
			WithBootstrapTimeout(5 * time.Second).
			WithClusterStateSyncInterval(300 * time.Millisecond).
			WithClusterBalancerInterval(100 * time.Millisecond).
			WithDiscovery(provider)

		sys, err := NewActorSystem("wildcard",
			WithLogger(log.DiscardLogger),
			WithRemote(remote.NewConfig("0.0.0.0", remotingPort)),
			WithCluster(clusterConfig),
		)
		require.NoError(t, err)
		return sys, remotingPort
	}

	node1, port1 := newNode()
	node2, port2 := newNode()
	require.NoError(t, node1.Start(ctx))
	require.NoError(t, node2.Start(ctx))

	t.Cleanup(func() {
		assert.NoError(t, node2.Stop(ctx))
		assert.NoError(t, node1.Stop(ctx))
	})

	// both nodes advertise the same concrete address and find each other through it
	assert.Equal(t, advertised, node1.Host())
	assert.Equal(t, advertised, node2.Host())

	require.Eventually(t, func() bool {
		peers, err := node1.(*actorSystem).cluster.Peers(ctx)
		return err == nil && len(peers) == 1
	}, 10*time.Second, 100*time.Millisecond, "node1 must see node2 as its peer")

	// each remoting server also accepts connections through loopback
	dialRemoting(t, "127.0.0.1", port1)
	dialRemoting(t, "127.0.0.1", port2)

	// an actor spawned on node1 resolves on node2 with the advertised host
	_, err = node1.Spawn(ctx, "actor", NewMockActor())
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		pid, err := node2.ActorOf(ctx, "actor")
		return err == nil && pid != nil && pid.getAddress().Host() == advertised && pid.getAddress().Port() == port1
	}, 10*time.Second, 100*time.Millisecond, "node2 must resolve the actor at node1's advertised address")
}

// TestPostStartSeesTheRegistryRecord asserts that an actor's PostStart runs
// once the actor is fully started: in a cluster its registry record exists,
// the partition it reads for its own name is the one the cluster assigns it,
// and the other nodes already find it. This holds for a child spawned from
// its parent's PostStart as well.
func TestPostStartSeesTheRegistryRecord(t *testing.T) {
	ctx := context.TODO()
	srv := startNatsServer(t)
	nodes, providers := startNATsSystems(t, srv.Addr().String(), 3)
	node, peers := nodes[0], nodes[1:]

	const parentsCount = 10
	probes := make([]*registryProbe, 0, 2*parentsCount)

	for range parentsCount {
		parentName := uuid.NewString()
		childName := uuid.NewString()
		child := &registryProbe{registryName: parentName + "/" + childName, peers: peers}
		parent := &registryProbe{registryName: parentName, childName: childName, child: child, peers: peers}
		probes = append(probes, parent, child)

		pid, err := node.Spawn(ctx, parentName, parent)
		require.NoError(t, err)
		require.NotNil(t, pid)
	}

	require.Eventually(t, func() bool {
		for _, probe := range probes {
			if _, _, done, _, _ := probe.snapshot(); !done {
				return false
			}
		}

		return true
	}, 10*time.Second, 50*time.Millisecond, "every probe must handle PostStart")

	for _, probe := range probes {
		partition, partitionErr, _, recordErr, peerErrs := probe.snapshot()
		require.NoErrorf(t, recordErr, "actor %s found no registry record from PostStart", probe.registryName)
		require.NoErrorf(t, partitionErr, "actor %s read no partition from PostStart", probe.registryName)

		expected, err := node.Partition(ctx, probe.registryName)
		require.NoError(t, err)
		require.Equalf(t, expected, partition, "actor %s read a different partition from PostStart", probe.registryName)

		for i, err := range peerErrs {
			require.NoErrorf(t, err, "node %d did not find actor %s during its PostStart", i+1, probe.registryName)
		}
	}

	for i := range nodes {
		require.NoError(t, nodes[i].Stop(ctx))
		require.NoError(t, providers[i].Close())
	}

	srv.Shutdown()
}

// TestAttachSystemActor covers attachSystemActor: a system actor attached
// under its parent receives PostStart, and a tree insertion failure is
// returned without the actor entering the tree or receiving PostStart.
func TestAttachSystemActor(t *testing.T) {
	ctx := context.TODO()
	sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, sys.Start(ctx))
	impl := sys.(*actorSystem)

	t.Run("attaches the actor and delivers PostStart", func(t *testing.T) {
		postStartCount.Store(0)
		pid, err := impl.configPID(ctx, "attached", &MockPostStartCountingActor{}, asSystem(), WithLongLived())
		require.NoError(t, err)
		require.NoError(t, impl.attachSystemActor(impl.systemGuardian, pid))

		_, ok := impl.tree().pidOf(pid.ID())
		require.True(t, ok)
		require.Eventually(t, func() bool { return postStartCount.Load() == 1 }, 5*time.Second, 50*time.Millisecond)
	})

	t.Run("returns the tree insertion error without delivering PostStart", func(t *testing.T) {
		postStartCount.Store(0)
		pid, err := impl.configPID(ctx, "orphan", &MockPostStartCountingActor{}, asSystem(), WithLongLived())
		require.NoError(t, err)

		// the parent was never inserted into the tree
		detached := newPIDAt(sys, "detached", 0)
		require.EqualError(t, impl.attachSystemActor(detached, pid), "parent pid does not exist")

		_, ok := impl.tree().pidOf(pid.ID())
		require.False(t, ok)
		pause.For(200 * time.Millisecond)
		require.Zero(t, postStartCount.Load())
		require.NoError(t, pid.Shutdown(ctx))
	})

	require.NoError(t, sys.Stop(ctx))
}

// TestHandleRemoteAskReturnsItsReplyChannel verifies that an ask that arrived
// over remoting gives its reply channel back to the target's pool shard once
// the reply is in hand, and abandons it when it times out, since a late reply
// could still reach it.
func TestHandleRemoteAskReturnsItsReplyChannel(t *testing.T) {
	ctx := context.Background()
	sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, sys.Start(ctx))
	t.Cleanup(func() { _ = sys.Stop(ctx) })

	impl := sys.(*actorSystem)

	t.Run("a reply returns the channel to the actor's shard", func(t *testing.T) {
		pid, err := sys.Spawn(ctx, "responder", NewMockActor())
		require.NoError(t, err)

		shard := pid.ctxShard
		drainGrainChannelShard(askReplyChannelPool, shard)

		reply, err := impl.handleRemoteAsk(ctx, pid, new(testpb.TestReply), time.Second)
		require.NoError(t, err)
		require.Equal(t, "received message", reply.(*testpb.Reply).GetContent())

		pooled := askReplyChannelPool.shards[shard&askReplyChannelPool.mask].pop()
		require.NotNil(t, pooled, "a completed ask must return its reply channel")
		require.Empty(t, pooled, "a pooled channel holds no reply")
	})

	t.Run("a timed-out ask abandons its channel", func(t *testing.T) {
		// MockActor stalls on TestTimeout and never replies
		pid, err := sys.Spawn(ctx, "slow", NewMockActor())
		require.NoError(t, err)

		shard := pid.ctxShard
		drainGrainChannelShard(askReplyChannelPool, shard)

		reply, err := impl.handleRemoteAsk(ctx, pid, new(testpb.TestTimeout), 20*time.Millisecond)
		require.ErrorIs(t, err, gerrors.ErrRequestTimeout)
		require.Nil(t, reply)

		pooled := askReplyChannelPool.shards[shard&askReplyChannelPool.mask].pop()
		require.Nil(t, pooled, "a timed-out ask must abandon its reply channel")
	})
}

// TestHandleRemoteAskReturnsWhenContextIsDone verifies that a remote ask whose
// context ends before the actor replies returns then, with the context's error
// joined to ErrRequestTimeout, instead of waiting for its own timeout.
func TestHandleRemoteAskReturnsWhenContextIsDone(t *testing.T) {
	ctx := context.TODO()

	sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, sys.Start(ctx))
	t.Cleanup(func() { _ = sys.Stop(ctx) })

	// MockActor does not reply to TestSend
	pid, err := sys.Spawn(ctx, "silent", NewMockActor(), WithLongLived())
	require.NoError(t, err)

	askCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	t.Cleanup(cancel)

	start := time.Now()
	response, err := sys.(*actorSystem).handleRemoteAsk(askCtx, pid, new(testpb.TestSend), time.Minute)
	elapsed := time.Since(start)

	require.Nil(t, response)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorIs(t, err, gerrors.ErrRequestTimeout)
	assert.Less(t, elapsed, 10*time.Second, "the ask must return when its context ends, not at its timeout")
}

// TestHandleRemoteAskRefusesOverflowOnBoundedMailbox pins that a remote ask
// toward an actor whose blocking BoundedMailbox is full is refused like a
// remote tell: the ask returns at its own timeout with the mailbox unchanged
// instead of blocking the goroutine that serves it until the actor drains.
func TestHandleRemoteAskRefusesOverflowOnBoundedMailbox(t *testing.T) {
	ctx := context.TODO()

	sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, sys.Start(ctx))
	t.Cleanup(func() { _ = sys.Stop(ctx) })

	impl := sys.(*actorSystem)

	const capacity = 2

	blocking := NewMockMailboxBlockingActor()
	pid, err := sys.Spawn(ctx, "blocking", blocking, WithLongLived(), WithMailbox(NewBoundedMailbox(capacity)))
	require.NoError(t, err)

	// park the actor on its first message, then fill the mailbox
	require.NoError(t, Tell(ctx, pid, new(testpb.TestSend)))
	<-blocking.entered

	for range capacity {
		require.NoError(t, impl.handleRemoteTellHeld(ctx, nil, pid, new(testpb.TestSend), nil))
	}

	require.EqualValues(t, capacity, pid.mailbox.Len())

	const timeout = 200 * time.Millisecond

	start := time.Now()
	_, err = impl.handleRemoteAsk(ctx, pid, new(testpb.TestSend), timeout)
	elapsed := time.Since(start)

	require.ErrorIs(t, err, gerrors.ErrRequestTimeout)
	assert.Less(t, elapsed, time.Second, "the ask must return at its timeout, not when the actor drains")
	assert.EqualValues(t, capacity, pid.mailbox.Len(), "the refused ask must not enter the mailbox")

	// one dead letter for the refusal and one for the timeout, as for any
	// ask that is not answered in time
	var deadletters int64

	require.Eventually(t, func() bool {
		deadletters = sys.Metric(ctx).DeadlettersCount()
		return deadletters == 2
	}, time.Second, 10*time.Millisecond, "expected 2 dead letters, got %d", deadletters)

	close(blocking.release)
}

func TestDispatcherPools(t *testing.T) {
	ctx := context.TODO()

	t.Run("an actor spawned with WithDispatcher runs on the named pool", func(t *testing.T) {
		sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger), WithDispatcherPool("blocking", 2))
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))
		t.Cleanup(func() { require.NoError(t, sys.Stop(ctx)) })

		blocking := sys.(*actorSystem).dispatchers["blocking"]
		pid, err := sys.Spawn(ctx, "ledger", NewMockPingActor(), WithDispatcher("blocking"))
		require.NoError(t, err)
		require.Same(t, blocking, pid.dispatcher)

		reply, err := Ask(ctx, pid, new(testpb.TestPing), time.Second)
		require.NoError(t, err)
		require.IsType(t, new(testpb.TestPong), reply)

		child, err := pid.SpawnChild(ctx, "onPool", NewMockPingActor(), WithDispatcher("blocking"))
		require.NoError(t, err)
		require.Same(t, blocking, child.dispatcher)

		sibling, err := pid.SpawnChild(ctx, "onDefault", NewMockPingActor())
		require.NoError(t, err)
		require.Same(t, sys.(*actorSystem).dispatcher, sibling.dispatcher, "a child does not inherit its parent's pool")

		plain, err := sys.Spawn(ctx, "plain", NewMockPingActor())
		require.NoError(t, err)
		require.Same(t, sys.(*actorSystem).dispatcher, plain.dispatcher)
	})

	t.Run("a spawn that names a pool the system did not declare fails", func(t *testing.T) {
		sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger), WithDispatcherPool("blocking", 2))
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))
		t.Cleanup(func() { require.NoError(t, sys.Stop(ctx)) })

		pid, err := sys.Spawn(ctx, "ledger", NewMockPingActor(), WithDispatcher("io"))
		require.ErrorIs(t, err, gerrors.ErrDispatcherNotFound)
		require.Nil(t, pid)

		parent, err := sys.Spawn(ctx, "parent", NewMockPingActor())
		require.NoError(t, err)

		child, err := parent.SpawnChild(ctx, "child", NewMockPingActor(), WithDispatcher("io"))
		require.ErrorIs(t, err, gerrors.ErrDispatcherNotFound)
		require.Nil(t, child)
	})

	t.Run("a grain activated with WithGrainDispatcher runs on the named pool", func(t *testing.T) {
		sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger), WithDispatcherPool("blocking", 2))
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))
		t.Cleanup(func() { require.NoError(t, sys.Stop(ctx)) })

		identity, err := sys.GrainIdentity(ctx, "ledger", func(context.Context) (Grain, error) { return NewMockGrain(), nil }, WithGrainDispatcher("blocking"))
		require.NoError(t, err)

		reply, err := sys.AskGrain(ctx, identity, new(testpb.TestReply), time.Second)
		require.NoError(t, err)
		require.IsType(t, new(testpb.Reply), reply)

		process, ok := sys.(*actorSystem).grains.Get(identity.String())
		require.True(t, ok)
		require.Same(t, sys.(*actorSystem).dispatchers["blocking"], process.dispatcher)

		plain, err := sys.GrainIdentity(ctx, "plain", func(context.Context) (Grain, error) { return NewMockGrain(), nil })
		require.NoError(t, err)

		process, ok = sys.(*actorSystem).grains.Get(plain.String())
		require.True(t, ok)
		require.Same(t, sys.(*actorSystem).dispatcher, process.dispatcher)
	})

	t.Run("a grain that names a pool the system did not declare fails to activate", func(t *testing.T) {
		sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))
		t.Cleanup(func() { require.NoError(t, sys.Stop(ctx)) })

		identity, err := sys.GrainIdentity(ctx, "ledger", func(context.Context) (Grain, error) { return NewMockGrain(), nil }, WithGrainDispatcher("blocking"))
		require.ErrorIs(t, err, gerrors.ErrDispatcherNotFound)
		require.Nil(t, identity)
	})

	t.Run("handlers that block on the named pool leave the default pool running", func(t *testing.T) {
		sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger), WithDispatcherPoolSize(2), WithDispatcherPool("blocking", 2))
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))
		t.Cleanup(func() { require.NoError(t, sys.Stop(ctx)) })

		bystander, err := sys.Spawn(ctx, "bystander", NewMockPingActor())
		require.NoError(t, err)

		blockers := []*MockMailboxBlockingActor{NewMockMailboxBlockingActor(), NewMockMailboxBlockingActor()}
		for i, blocker := range blockers {
			pid, err := sys.Spawn(ctx, fmt.Sprintf("blocker-%d", i), blocker, WithDispatcher("blocking"))
			require.NoError(t, err)
			require.NoError(t, Tell(ctx, pid, new(testpb.TestSend)))
			<-blocker.entered
		}

		t.Cleanup(func() {
			for _, blocker := range blockers {
				close(blocker.release)
			}
		})

		reply, err := Ask(ctx, bystander, new(testpb.TestPing), 2*time.Second)
		require.NoError(t, err, "the default pool must keep answering while every worker of the named pool is held")
		require.IsType(t, new(testpb.TestPong), reply)
	})

	t.Run("handlers that block on the default pool leave the named pool running", func(t *testing.T) {
		sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger), WithDispatcherPoolSize(2), WithDispatcherPool("blocking", 2))
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))

		bystander, err := sys.Spawn(ctx, "bystander", NewMockPingActor(), WithDispatcher("blocking"))
		require.NoError(t, err)

		blockers := []*MockMailboxBlockingActor{NewMockMailboxBlockingActor(), NewMockMailboxBlockingActor()}
		for i, blocker := range blockers {
			pid, err := sys.Spawn(ctx, fmt.Sprintf("blocker-%d", i), blocker)
			require.NoError(t, err)
			require.NoError(t, Tell(ctx, pid, new(testpb.TestSend)))
			<-blocker.entered
		}

		reply, err := Ask(ctx, bystander, new(testpb.TestPing), 2*time.Second)
		require.NoError(t, err, "the named pool must keep answering while every worker of the default pool is held")
		require.IsType(t, new(testpb.TestPong), reply)

		// the system actors run on the default pool, so release it before stopping
		for _, blocker := range blockers {
			close(blocker.release)
		}

		require.NoError(t, sys.Stop(ctx))
	})

	t.Run("an actor on a named pool is supervised by that pool", func(t *testing.T) {
		sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger), WithDispatcherPool("blocking", 2))
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))
		t.Cleanup(func() { require.NoError(t, sys.Stop(ctx)) })

		restart := supervisor.NewSupervisor(supervisor.WithAnyErrorDirective(supervisor.RestartDirective))
		pid, err := sys.Spawn(ctx, "fragile", NewMockActor(), WithDispatcher("blocking"), WithSupervisor(restart))
		require.NoError(t, err)
		require.Same(t, sys.(*actorSystem).dispatchers["blocking"], pid.dispatcher)

		require.NoError(t, Tell(ctx, pid, new(testpb.TestPanic)))
		require.Eventually(t, func() bool {
			return pid.RestartCount() == 1 && pid.IsRunning()
		}, 2*time.Second, 10*time.Millisecond, "the named pool's supervision consumer must restart the actor")

		reply, err := Ask(ctx, pid, new(testpb.TestReply), time.Second)
		require.NoError(t, err)
		require.IsType(t, new(testpb.Reply), reply)
	})

	t.Run("a system started again after a stop gets fresh named pools", func(t *testing.T) {
		sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger), WithDispatcherPool("blocking", 2))
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))

		first := sys.(*actorSystem).dispatchers["blocking"]
		require.NoError(t, sys.Stop(ctx))
		require.True(t, first.stopping.Load())

		require.NoError(t, sys.Start(ctx))
		t.Cleanup(func() { require.NoError(t, sys.Stop(ctx)) })

		second := sys.(*actorSystem).dispatchers["blocking"]
		require.NotSame(t, first, second)
		require.Len(t, second.workers, 2)

		pid, err := sys.Spawn(ctx, "ledger", NewMockPingActor(), WithDispatcher("blocking"))
		require.NoError(t, err)
		require.Same(t, second, pid.dispatcher)

		reply, err := Ask(ctx, pid, new(testpb.TestPing), time.Second)
		require.NoError(t, err)
		require.IsType(t, new(testpb.TestPong), reply)
	})
}
