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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/tochemey/goakt/v4/errors"
	"github.com/tochemey/goakt/v4/internal/address"
	"github.com/tochemey/goakt/v4/internal/internalpb"
	dynaport "github.com/tochemey/goakt/v4/internal/net"
	"github.com/tochemey/goakt/v4/internal/pause"
	"github.com/tochemey/goakt/v4/log"
	mocksremote "github.com/tochemey/goakt/v4/mocks/remoteclient"
	"github.com/tochemey/goakt/v4/remote"
	"github.com/tochemey/goakt/v4/test/data/testpb"
)

func TestAsk(t *testing.T) {
	t.Run("With nil PID", func(t *testing.T) {
		ctx := context.Background()
		reply, err := Ask(ctx, nil, new(testpb.TestReply), time.Second)
		require.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrDead)
		assert.Nil(t, reply)
	})
	t.Run("With started actor", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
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

		// create a test actor
		actorName := "test"
		actor := NewMockActor()
		actorRef, err := sys.Spawn(ctx, actorName, actor)
		require.NoError(t, err)
		assert.NotNil(t, actorRef)

		// create a message to send to the test actor
		message := new(testpb.TestReply)
		// send the message to the actor
		reply, err := Ask(ctx, actorRef, message, replyTimeout)
		// perform some assertions
		require.NoError(t, err)
		assert.NotNil(t, reply)

		actual, ok := reply.(*testpb.Reply)
		require.True(t, ok)
		expected := testpb.Reply_builder{Content: "received message"}.Build()
		assert.True(t, proto.Equal(expected, actual))

		err = sys.Stop(ctx)
		require.NoError(t, err)
	})
	t.Run("With stopped actor", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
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

		// create a test actor
		actorName := "test"
		actor := NewMockActor()
		actorRef, err := sys.Spawn(ctx, actorName, actor)
		require.NoError(t, err)
		assert.NotNil(t, actorRef)

		// Shutdown the actor after some time
		pause.For(time.Second)
		require.NoError(t, actorRef.Shutdown(ctx))

		// create a message to send to the test actor
		message := new(testpb.TestReply)
		// send the message to the actor
		reply, err := Ask(ctx, actorRef, message, replyTimeout)
		// perform some assertions
		require.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrDead)
		assert.Nil(t, reply)

		err = sys.Stop(ctx)
		require.NoError(t, err)
	})
	t.Run("With remote PID and remoting disabled", func(t *testing.T) {
		ctx := context.TODO()
		addr := address.New("remote-actor", "sys", "127.0.0.1", 9000)
		remotePID := newRemotePID(addr, nil) // nil remoting
		reply, err := Ask(ctx, remotePID, new(testpb.TestReply), time.Second)
		require.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrRemotingDisabled)
		assert.Nil(t, reply)
	})
	t.Run("With remote PID and remoting enabled (success)", func(t *testing.T) {
		ctx := context.TODO()
		addr := address.New("remote-actor", "sys", "127.0.0.1", 9000)
		remotingMock := mocksremote.NewClient(t)
		expected := testpb.Reply_builder{Content: "remote response"}.Build()
		remotingMock.EXPECT().
			RemoteAsk(
				mock.Anything,
				mock.MatchedBy(func(a *address.Address) bool { return a != nil && a.Equals(address.NoSender()) }),
				mock.MatchedBy(func(a *address.Address) bool { return a != nil && a.Equals(addr) }),
				mock.Anything,
				time.Second,
			).
			Return(expected, nil).Once()
		remotePID := newRemotePID(addr, remotingMock)
		reply, err := Ask(ctx, remotePID, new(testpb.TestReply), time.Second)
		require.NoError(t, err)
		require.NotNil(t, reply)
		assert.True(t, proto.Equal(expected, reply.(*testpb.Reply)))
		remotingMock.AssertExpectations(t)
	})
	t.Run("With remote PID and invalid timeout", func(t *testing.T) {
		ctx := context.TODO()
		addr := address.New("remote-actor", "sys", "127.0.0.1", 9000)
		remotingMock := mocksremote.NewClient(t)
		remotePID := newRemotePID(addr, remotingMock)
		reply, err := Ask(ctx, remotePID, new(testpb.TestReply), 0)
		require.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrInvalidTimeout)
		assert.Nil(t, reply)
		remotingMock.AssertNotCalled(t, "RemoteAsk")
	})
	t.Run("With remote PID and RemoteAsk returns error", func(t *testing.T) {
		ctx := context.TODO()
		addr := address.New("remote-actor", "sys", "127.0.0.1", 9000)
		remotingMock := mocksremote.NewClient(t)
		expectedErr := errors.ErrRequestTimeout
		remotingMock.EXPECT().
			RemoteAsk(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(nil, expectedErr).Once()
		remotePID := newRemotePID(addr, remotingMock)
		reply, err := Ask(ctx, remotePID, new(testpb.TestReply), time.Second)
		require.Error(t, err)
		assert.ErrorIs(t, err, expectedErr)
		assert.Nil(t, reply)
		remotingMock.AssertExpectations(t)
	})
	t.Run("With context canceled", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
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

		// create a test actor
		actorName := "test"
		actor := NewMockActor()
		actorRef, err := sys.Spawn(ctx, actorName, actor)
		require.NoError(t, err)
		assert.NotNil(t, actorRef)

		// create a message to send to the test actor
		message := new(testpb.TestTimeout)
		cancelCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancel()
		// send the message to the actor
		reply, err := Ask(cancelCtx, actorRef, message, 2*time.Second)
		// perform some assertions
		require.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrRequestTimeout)
		assert.Nil(t, reply)

		err = sys.Stop(ctx)
		require.NoError(t, err)
	})
	t.Run("With request timeout", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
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

		// create a test actor
		actorName := "test"
		actor := NewMockActor()
		actorRef, err := sys.Spawn(ctx, actorName, actor)
		require.NoError(t, err)
		assert.NotNil(t, actorRef)

		// create a message to send to the test actor
		message := new(testpb.TestTimeout)
		// send the message to the actor
		reply, err := Ask(ctx, actorRef, message, 100*time.Millisecond)
		// perform some assertions
		require.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrRequestTimeout)
		assert.Nil(t, reply)

		err = sys.Stop(ctx)
		require.NoError(t, err)
	})
	t.Run("With invalid remote message", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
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

		// create a test actor
		actorName := "test"
		actor := NewMockActor()
		actorRef, err := sys.Spawn(ctx, actorName, actor)
		require.NoError(t, err)
		assert.NotNil(t, actorRef)

		pause.For(time.Second)

		// create a message to send to the test actor
		message := &internalpb.RemoteMessage{}
		// send the message to the actor
		reply, err := Ask(ctx, actorRef, message, replyTimeout)
		// perform some assertions
		require.Error(t, err)
		assert.Nil(t, reply)

		err = sys.Stop(ctx)
		require.NoError(t, err)
	})
	t.Run("With invalid remote sender address", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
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

		// create a test actor
		actorName := "test"
		actor := NewMockActor()
		actorRef, err := sys.Spawn(ctx, actorName, actor)
		require.NoError(t, err)
		assert.NotNil(t, actorRef)

		pause.For(time.Second)

		// Use the actor system's serializer so Message deserializes successfully;
		// we need to reach the address.Parse error path for invalid Sender.
		as := sys.(*actorSystem)
		serializer := as.remoting.Serializer(new(testpb.TestSend))
		msgBytes, err := serializer.Serialize(new(testpb.TestSend))
		require.NoError(t, err)

		message := internalpb.RemoteMessage_builder{
			Sender:   "invalid-address",
			Receiver: actorRef.Path().String(),
			Message:  msgBytes,
		}.Build()
		reply, err := Ask(ctx, actorRef, message, replyTimeout)
		// perform some assertions
		require.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrInvalidRemoteMessage)
		assert.Nil(t, reply)

		err = sys.Stop(ctx)
		require.NoError(t, err)
	})
	t.Run("With valid RemoteMessage and empty sender", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger
		sys, err := NewActorSystem("test", WithLogger(logger))
		require.NoError(t, err)
		err = sys.Start(ctx)
		assert.NoError(t, err)
		pause.For(time.Second)

		actorName := "test"
		actor := NewMockActor()
		actorRef, err := sys.Spawn(ctx, actorName, actor)
		require.NoError(t, err)
		assert.NotNil(t, actorRef)
		pause.For(time.Second)

		// Use the actor system's serializer to produce wire-format bytes
		as := sys.(*actorSystem)
		serializer := as.remoting.Serializer(new(testpb.TestReply))
		msgBytes, err := serializer.Serialize(new(testpb.TestReply))
		require.NoError(t, err)
		message := internalpb.RemoteMessage_builder{
			Sender:   "",
			Receiver: actorRef.Path().String(),
			Message:  msgBytes,
		}.Build()
		reply, err := Ask(ctx, actorRef, message, replyTimeout)
		require.NoError(t, err)
		require.NotNil(t, reply)
		actual, ok := reply.(*testpb.Reply)
		require.True(t, ok)
		assert.True(t, proto.Equal(testpb.Reply_builder{Content: "received message"}.Build(), actual))

		require.NoError(t, sys.Stop(ctx))
	})
	t.Run("With valid RemoteMessage and valid sender", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger
		sys, err := NewActorSystem("test", WithLogger(logger))
		require.NoError(t, err)
		err = sys.Start(ctx)
		assert.NoError(t, err)
		pause.For(time.Second)

		actorName := "test"
		actor := NewMockActor()
		actorRef, err := sys.Spawn(ctx, actorName, actor)
		require.NoError(t, err)
		assert.NotNil(t, actorRef)
		pause.For(time.Second)

		as := sys.(*actorSystem)
		serializer := as.remoting.Serializer(new(testpb.TestReply))
		msgBytes, err := serializer.Serialize(new(testpb.TestReply))
		require.NoError(t, err)
		validSenderAddr := "goakt://sys@127.0.0.1:9000/remote-sender"
		message := internalpb.RemoteMessage_builder{
			Sender:   validSenderAddr,
			Receiver: actorRef.Path().String(),
			Message:  msgBytes,
		}.Build()
		reply, err := Ask(ctx, actorRef, message, replyTimeout)
		require.NoError(t, err)
		require.NotNil(t, reply)
		actual, ok := reply.(*testpb.Reply)
		require.True(t, ok)
		assert.True(t, proto.Equal(testpb.Reply_builder{Content: "received message"}.Build(), actual))

		require.NoError(t, sys.Stop(ctx))
	})
	t.Run("With Batch request happy path", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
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

		// create a test actor
		actorName := "test"
		actor := NewMockActor()
		actorRef, err := sys.Spawn(ctx, actorName, actor)
		require.NoError(t, err)
		assert.NotNil(t, actorRef)

		// create a message to send to the test actor
		// send the message to the actor
		replies, err := BatchAsk(ctx, actorRef, replyTimeout, new(testpb.TestReply), new(testpb.TestReply))
		// perform some assertions
		require.NoError(t, err)
		assert.NotNil(t, replies)
		assert.NotEmpty(t, replies)
		assert.Len(t, replies, 2)

		for reply := range replies {
			actual, ok := reply.(*testpb.Reply)
			require.True(t, ok)
			expected := testpb.Reply_builder{Content: "received message"}.Build()
			assert.True(t, proto.Equal(expected, actual))
		}

		err = sys.Stop(ctx)
		require.NoError(t, err)
	})
	t.Run("With Batch request with timeout", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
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

		// create a test actor
		actorName := "test"
		actor := NewMockActor()
		actorRef, err := sys.Spawn(ctx, actorName, actor)
		require.NoError(t, err)
		assert.NotNil(t, actorRef)

		// create a message to send to the test actor
		// send the message to the actor
		replies, err := BatchAsk(ctx, actorRef, replyTimeout, new(testpb.TestTimeout), new(testpb.TestReply))
		// perform some assertions
		require.Error(t, err)
		require.ErrorIs(t, err, errors.ErrRequestTimeout)
		assert.Empty(t, replies)

		// stop the actor after some time
		// this is due to the actor Waitgroup to gracefully close
		pause.For(time.Second)

		err = sys.Stop(ctx)
		require.NoError(t, err)
	})
	t.Run("With Batch request with dead actor", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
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

		// create a test actor
		actorName := "test"
		actor := NewMockActor()
		actorRef, err := sys.Spawn(ctx, actorName, actor)
		require.NoError(t, err)
		assert.NotNil(t, actorRef)

		// stop the actor
		require.NoError(t, actorRef.Shutdown(ctx))

		// create a message to send to the test actor
		// send the message to the actor
		replies, err := BatchAsk(ctx, actorRef, replyTimeout, new(testpb.TestTimeout), new(testpb.TestReply))
		// perform some assertions
		require.Error(t, err)
		assert.Empty(t, replies)

		err = sys.Stop(ctx)
		require.NoError(t, err)
	})

	t.Run("With actor not ready", func(t *testing.T) {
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
		pid, err := actorSystem.Spawn(ctx, "test", NewMockActor())
		require.NoError(t, err)
		assert.NotNil(t, pid)

		// stop the actor
		err = pid.Shutdown(ctx)
		assert.NoError(t, err)

		actual, err := Ask(ctx, pid, new(testpb.TestReply), replyTimeout)
		assert.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrDead)
		assert.Nil(t, actual)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
}

// TestAskReturnsItsReplyChannel verifies that an Ask from outside an actor
// gives its reply channel back to the pool once the reply is in hand, so a
// later ask reuses it, and abandons the channel when it times out, since a
// late reply could still reach it.
func TestAskReturnsItsReplyChannel(t *testing.T) {
	ctx := context.Background()
	sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, sys.Start(ctx))
	t.Cleanup(func() { _ = sys.Stop(ctx) })

	t.Run("a reply returns the channel, and a timeout abandons it", func(t *testing.T) {
		requireAskRecyclesItsReplyChannel(t, sys, Ask)
	})

	t.Run("a steady stream of asks allocates no reply channel", func(t *testing.T) {
		pid, err := sys.Spawn(ctx, "steady", NewMockActor())
		require.NoError(t, err)

		// the first asks put a channel in the pool; the measured ones reuse it
		for range 10 {
			_, err := Ask(ctx, pid, new(testpb.TestReply), time.Second)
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
				_, err := Ask(ctx, pid, message, time.Second)
				require.NoError(t, err)
			})

			if allocs <= 1 {
				break
			}
		}

		assert.LessOrEqual(t, allocs, 1.0)
	})
}

// TestAsk_DecodesARemoteReplyOfAnotherSerializer asks an actor from the other
// nodes of a three-node cluster with a CBOR request it answers with a proto
// reply, and with a proto request it answers with a CBOR reply: each reply
// must be decoded with its own serializer, not the request's.
func TestAsk_DecodesARemoteReplyOfAnotherSerializer(t *testing.T) {
	ctx := t.Context()
	srv := startNatsServer(t)
	t.Cleanup(srv.Shutdown)

	systems, _ := startNATsSystems(t, srv.Addr().String(), 3, withTestSerializables(new(MockCBORRequest), new(MockCBORReply)))
	node1, node2, node3 := systems[0], systems[1], systems[2]
	t.Cleanup(func() {
		_ = node3.Stop(ctx)
		_ = node2.Stop(ctx)
		_ = node1.Stop(ctx)
	})

	require.Eventually(t, func() bool {
		peers, err := node1.Peers(ctx, time.Second)
		return err == nil && len(peers) == 2
	}, 10*time.Second, 100*time.Millisecond)

	const actorName = "crossed-reply-actor"
	_, err := node3.Spawn(ctx, actorName, &MockReentrancyActor{receive: func(rctx *ReceiveContext) {
		rctx.Response(crossedSerializerReply(rctx.Message()))
	}})

	require.NoError(t, err)

	for _, node := range []ActorSystem{node1, node2} {
		var pid *PID
		require.Eventually(t, func() bool {
			pid, err = node.ActorOf(ctx, actorName)
			return err == nil
		}, 10*time.Second, 100*time.Millisecond)

		require.True(t, pid.IsRemote())

		reply, err := Ask(ctx, pid, &MockCBORRequest{Amount: 1}, time.Second)
		require.NoError(t, err)
		require.IsType(t, new(testpb.Reply), reply)

		reply, err = Ask(ctx, pid, new(testpb.TestSend), time.Second)
		require.NoError(t, err)
		require.Equal(t, &MockCBORReply{Amount: 1}, reply)
	}
}

func TestTell(t *testing.T) {
	t.Run("With nil PID", func(t *testing.T) {
		ctx := context.Background()
		err := Tell(ctx, nil, new(testpb.TestSend))
		require.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrDead)
	})
	t.Run("With started actor", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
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

		// create a test actor
		actorName := "test"
		actor := NewMockActor()
		actorRef, err := sys.Spawn(ctx, actorName, actor)
		require.NoError(t, err)
		assert.NotNil(t, actorRef)

		pause.For(time.Second)

		// create a message to send to the test actor
		message := new(testpb.TestSend)
		// send the message to the actor
		err = Tell(ctx, actorRef, message)
		// perform some assertions
		require.NoError(t, err)

		// stop the actor after some time
		pause.For(time.Second)

		err = sys.Stop(ctx)
		assert.NoError(t, err)
	},
	)
	t.Run("With remote PID and remoting disabled", func(t *testing.T) {
		ctx := context.TODO()
		addr := address.New("remote-actor", "sys", "127.0.0.1", 9000)
		remotePID := newRemotePID(addr, nil) // nil remoting
		err := Tell(ctx, remotePID, new(testpb.TestSend))
		require.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrRemotingDisabled)
	})
	t.Run("With remote PID and remoting enabled (success)", func(t *testing.T) {
		ctx := context.TODO()
		addr := address.New("remote-actor", "sys", "127.0.0.1", 9000)
		remotingMock := mocksremote.NewClient(t)
		remotingMock.EXPECT().
			RemoteTell(
				mock.Anything,
				mock.MatchedBy(func(a *address.Address) bool { return a != nil && a.Equals(address.NoSender()) }),
				mock.MatchedBy(func(a *address.Address) bool { return a != nil && a.Equals(addr) }),
				mock.Anything,
			).
			Return(nil).Once()
		remotePID := newRemotePID(addr, remotingMock)
		err := Tell(ctx, remotePID, new(testpb.TestSend))
		require.NoError(t, err)
		remotingMock.AssertExpectations(t)
	})
	t.Run("With remote PID and RemoteTell returns error", func(t *testing.T) {
		ctx := context.TODO()
		addr := address.New("remote-actor", "sys", "127.0.0.1", 9000)
		remotingMock := mocksremote.NewClient(t)
		expectedErr := errors.ErrRemotingDisabled
		remotingMock.EXPECT().
			RemoteTell(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(expectedErr).Once()
		remotePID := newRemotePID(addr, remotingMock)
		err := Tell(ctx, remotePID, new(testpb.TestSend))
		require.Error(t, err)
		assert.ErrorIs(t, err, expectedErr)
		remotingMock.AssertExpectations(t)
	})
	t.Run("With stopped actor", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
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

		// create a test actor
		actorName := "test"
		actor := NewMockActor()
		actorRef, err := sys.Spawn(ctx, actorName, actor)
		require.NoError(t, err)
		assert.NotNil(t, actorRef)

		// Shutdown the actor after some time
		pause.For(time.Second)
		require.NoError(t, actorRef.Shutdown(ctx))

		// create a message to send to the test actor
		message := new(testpb.TestSend)
		// send the message to the actor
		err = Tell(ctx, actorRef, message)
		// perform some assertions
		require.Error(t, err)
		require.ErrorIs(t, err, errors.ErrDead)

		err = sys.Stop(ctx)
		require.NoError(t, err)
	},
	)
	t.Run("With invalid remote message", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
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

		// create a test actor
		actorName := "test"
		actor := NewMockActor()
		actorRef, err := sys.Spawn(ctx, actorName, actor)
		require.NoError(t, err)
		assert.NotNil(t, actorRef)

		// create a message to send to the test actor
		message := &internalpb.RemoteMessage{}
		// send the message to the actor
		err = Tell(ctx, actorRef, message)
		require.Error(t, err)

		err = sys.Stop(ctx)
		require.NoError(t, err)
	},
	)
	t.Run("With valid RemoteMessage via Tell", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger
		sys, err := NewActorSystem("test", WithLogger(logger))
		require.NoError(t, err)
		err = sys.Start(ctx)
		assert.NoError(t, err)
		pause.For(time.Second)

		actorName := "test"
		actor := NewMockActor()
		actorRef, err := sys.Spawn(ctx, actorName, actor)
		require.NoError(t, err)
		assert.NotNil(t, actorRef)
		pause.For(time.Second)

		as := sys.(*actorSystem)
		serializer := as.remoting.Serializer(new(testpb.TestSend))
		msgBytes, err := serializer.Serialize(new(testpb.TestSend))
		require.NoError(t, err)
		message := internalpb.RemoteMessage_builder{
			Sender:   "goakt://sys@127.0.0.1:9000/sender",
			Receiver: actorRef.Path().String(),
			Message:  msgBytes,
		}.Build()
		err = Tell(ctx, actorRef, message)
		require.NoError(t, err)
		pause.For(500 * time.Millisecond)

		require.NoError(t, sys.Stop(ctx))
	},
	)
	t.Run(
		"With Batch request", func(t *testing.T) {
			// create the context
			ctx := context.TODO()
			// define the logger to use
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

			// create a test actor
			actorName := "test"
			actor := NewMockActor()
			actorRef, err := sys.Spawn(ctx, actorName, actor)
			require.NoError(t, err)
			assert.NotNil(t, actorRef)

			pause.For(time.Second)

			// create a message to send to the test actor
			// send the message to the actor
			err = BatchTell(ctx, actorRef, new(testpb.TestSend), new(testpb.TestSend))
			// perform some assertions
			require.NoError(t, err)
			// wait for processing to be done
			pause.For(500 * time.Millisecond)
			require.EqualValues(t, 2, actorRef.ProcessedCount()-1)

			err = sys.Stop(ctx)
			assert.NoError(t, err)
		},
	)
	t.Run("With Batch request with a dead actor", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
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

		// create a test actor
		actorName := "test"
		actor := NewMockActor()
		actorRef, err := sys.Spawn(ctx, actorName, actor)
		require.NoError(t, err)
		assert.NotNil(t, actorRef)

		pause.For(time.Second)
		require.NoError(t, actorRef.Shutdown(ctx))

		// create a message to send to the test actor
		// send the message to the actor
		err = BatchTell(ctx, actorRef, new(testpb.TestSend), new(testpb.TestSend))
		// perform some assertions
		require.Error(t, err)
		require.ErrorIs(t, err, errors.ErrDead)

		err = sys.Stop(ctx)
		assert.NoError(t, err)
	})
}

// TestUnwrapRemoteMessage covers every branch of unwrapRemoteMessage:
// deserialize failure, empty sender fallback, unparseable sender, and the
// happy path with a concrete sender PID.
func TestUnwrapRemoteMessage(t *testing.T) {
	ctx := context.Background()
	host := "127.0.0.1"
	port := dynaport.Get(1)[0]

	sys, err := NewActorSystem("test", WithLogger(log.DiscardLogger), WithRemote(remote.NewConfig(host, port)))
	require.NoError(t, err)
	require.NoError(t, sys.Start(ctx))
	pause.For(200 * time.Millisecond)
	t.Cleanup(func() { assert.NoError(t, sys.Stop(ctx)) })

	target, err := sys.Spawn(ctx, "target", NewMockActor())
	require.NoError(t, err)

	t.Run("deserialize failure returns ErrInvalidRemoteMessage", func(t *testing.T) {
		msg := internalpb.RemoteMessage_builder{Message: []byte{0xDE, 0xAD}}.Build()
		payload, from, err := unwrapRemoteMessage(target, msg)
		require.Error(t, err)
		require.ErrorIs(t, err, errors.ErrInvalidRemoteMessage)
		assert.Nil(t, payload)
		assert.Nil(t, from)
	})

	validPayload, err := sys.(*actorSystem).remoting.Serializer(new(testpb.TestSend)).Serialize(new(testpb.TestSend))
	require.NoError(t, err)

	t.Run("empty sender yields target system NoSender", func(t *testing.T) {
		msg := internalpb.RemoteMessage_builder{Message: validPayload}.Build()
		payload, from, err := unwrapRemoteMessage(target, msg)
		require.NoError(t, err)
		assert.NotNil(t, payload)
		assert.Equal(t, target.ActorSystem().NoSender(), from)
	})

	t.Run("unparseable sender returns ErrInvalidRemoteMessage", func(t *testing.T) {
		msg := internalpb.RemoteMessage_builder{Message: validPayload, Sender: "not-a-valid-address"}.Build()
		payload, from, err := unwrapRemoteMessage(target, msg)
		require.Error(t, err)
		require.ErrorIs(t, err, errors.ErrInvalidRemoteMessage)
		assert.Nil(t, payload)
		assert.Nil(t, from)
	})

	t.Run("parseable sender yields a remote PID at the wire address", func(t *testing.T) {
		wireSender := address.New("remote", "otherSys", "10.0.0.1", 9999)
		msg := internalpb.RemoteMessage_builder{Message: validPayload, Sender: wireSender.String()}.Build()
		payload, from, err := unwrapRemoteMessage(target, msg)
		require.NoError(t, err)
		assert.NotNil(t, payload)
		require.NotNil(t, from)
		assert.True(t, from.IsRemote(), "wire sender must be a remote PID")
		assert.Equal(t, wireSender.String(), from.getAddress().String())
	})
}

// TestResolveDispatch covers every branch of resolveDispatch:
// non-RemoteMessage passthrough, RemoteMessage with a caller-supplied
// concrete sender (wins over the wire), RemoteMessage with NoSender
// falling back to the wire sender, and unwrap errors propagating.
func TestResolveDispatch(t *testing.T) {
	ctx := context.Background()
	host := "127.0.0.1"
	port := dynaport.Get(1)[0]

	sys, err := NewActorSystem("test", WithLogger(log.DiscardLogger), WithRemote(remote.NewConfig(host, port)))
	require.NoError(t, err)
	require.NoError(t, sys.Start(ctx))
	pause.For(200 * time.Millisecond)
	t.Cleanup(func() { assert.NoError(t, sys.Stop(ctx)) })

	target, err := sys.Spawn(ctx, "target", NewMockActor())
	require.NoError(t, err)
	noSender := target.ActorSystem().NoSender()

	t.Run("non-RemoteMessage is passed through unchanged", func(t *testing.T) {
		typed := new(testpb.TestSend)
		payload, from, err := resolveDispatch(target, noSender, typed)
		require.NoError(t, err)
		assert.Same(t, typed, payload)
		assert.Equal(t, noSender, from)
	})

	validPayload, err := sys.(*actorSystem).remoting.Serializer(new(testpb.TestSend)).Serialize(new(testpb.TestSend))
	require.NoError(t, err)
	wireSender := address.New("remote", "otherSys", "10.0.0.1", 9999)
	msg := internalpb.RemoteMessage_builder{Message: validPayload, Sender: wireSender.String()}.Build()

	t.Run("RemoteMessage with NoSender caller falls back to wire sender", func(t *testing.T) {
		payload, from, err := resolveDispatch(target, noSender, msg)
		require.NoError(t, err)
		assert.NotNil(t, payload)
		require.NotNil(t, from)
		assert.True(t, from.IsRemote())
		assert.Equal(t, wireSender.String(), from.getAddress().String())
	})

	t.Run("RemoteMessage with concrete caller sender wins over wire sender", func(t *testing.T) {
		callerSender := target // any non-NoSender PID
		payload, from, err := resolveDispatch(target, callerSender, msg)
		require.NoError(t, err)
		assert.NotNil(t, payload)
		assert.Same(t, callerSender, from, "caller's concrete sender must be respected")
	})

	t.Run("unwrap error is propagated", func(t *testing.T) {
		bad := internalpb.RemoteMessage_builder{Message: []byte{0x00, 0x01}}.Build()
		payload, from, err := resolveDispatch(target, noSender, bad)
		require.Error(t, err)
		require.ErrorIs(t, err, errors.ErrInvalidRemoteMessage)
		assert.Nil(t, payload)
		assert.Nil(t, from)
	})
}

// BenchmarkTellContext compares a Tell sent with context.Background, whose envelope
// holds only the message and its sender, with one whose context has to travel too
// (see newTellEnvelope).
func BenchmarkTellContext(b *testing.B) {
	contexts := map[string]context.Context{
		"background": context.Background(),
		"value":      context.WithValue(context.Background(), mailboxTestCtxKey{}, "v"),
	}

	for _, name := range []string{"background", "value"} {
		b.Run(name, func(b *testing.B) {
			ctx := context.Background()
			sys, err := NewActorSystem("bench", WithLogger(log.DiscardLogger))
			require.NoError(b, err)
			require.NoError(b, sys.Start(ctx))
			b.Cleanup(func() { _ = sys.Stop(ctx) })

			countdown := NewMockCountdownActor(b.N)
			pid, err := sys.Spawn(ctx, "receiver", countdown, WithLongLived())
			require.NoError(b, err)

			sendCtx, message := contexts[name], new(testpb.TestSend)

			b.ReportAllocs()
			b.ResetTimer()

			for range b.N {
				if err := Tell(sendCtx, pid, message); err != nil {
					b.Fatal(err)
				}
			}

			<-countdown.done
		})
	}
}
