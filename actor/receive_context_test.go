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
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/tochemey/goakt/v4/errors"
	"github.com/tochemey/goakt/v4/internal/address"
	"github.com/tochemey/goakt/v4/internal/commands"
	dynaport "github.com/tochemey/goakt/v4/internal/net"
	"github.com/tochemey/goakt/v4/internal/pause"
	"github.com/tochemey/goakt/v4/log"
	mocksremote "github.com/tochemey/goakt/v4/mocks/remoteclient"
	"github.com/tochemey/goakt/v4/remote"
	"github.com/tochemey/goakt/v4/test/data/testpb"
)

func TestReceiveContext(t *testing.T) {
	t.Run("With behaviors handling", func(t *testing.T) {
		ctx := context.TODO()
		// create the actor path
		actor := &MockBehaviorActor{}
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		pid, err := actorSystem.Spawn(ctx, "User", actor)
		require.NoError(t, err)
		require.NotNil(t, pid)

		// send Login
		var expected proto.Message
		success, err := Ask(ctx, pid, new(testpb.TestLogin), replyTimeout)
		require.NoError(t, err)
		require.NotNil(t, success)
		expected = &testpb.TestLoginSuccess{}
		actual, ok := success.(*testpb.TestLoginSuccess)
		require.True(t, ok)
		require.True(t, proto.Equal(expected, actual))

		// ask for readiness
		ready, err := Ask(ctx, pid, new(testpb.TestReadiness), replyTimeout)
		require.NoError(t, err)
		require.NotNil(t, ready)
		expected = &testpb.TestReady{}
		actualReady, ok := ready.(*testpb.TestReady)
		require.True(t, ok)
		require.True(t, proto.Equal(expected, actualReady))

		// send a message to create account
		created, err := Ask(ctx, pid, new(testpb.CreateAccount), replyTimeout)
		require.NoError(t, err)
		require.NotNil(t, created)
		expected = &testpb.AccountCreated{}
		actualCreated, ok := created.(*testpb.AccountCreated)
		require.True(t, ok)
		require.True(t, proto.Equal(expected, actualCreated))

		// credit account
		credited, err := Ask(ctx, pid, new(testpb.CreditAccount), replyTimeout)
		require.NoError(t, err)
		require.NotNil(t, credited)
		expected = &testpb.AccountCredited{}
		actualCredited, ok := credited.(*testpb.AccountCredited)
		require.True(t, ok)
		require.True(t, proto.Equal(expected, actualCredited))

		// debit account
		debited, err := Ask(ctx, pid, new(testpb.DebitAccount), replyTimeout)
		require.NoError(t, err)
		require.NotNil(t, debited)
		expected = &testpb.AccountDebited{}
		actualDebited, ok := debited.(*testpb.AccountDebited)
		require.True(t, ok)
		require.True(t, proto.Equal(expected, actualDebited))

		// send bye
		err = Tell(ctx, pid, new(testpb.TestBye))
		require.NoError(t, err)

		pause.For(time.Second)
		assert.False(t, pid.IsRunning())
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With successful Tell command", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create actor1
		actor1 := &MockExchanger{}
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    pid1,
		}

		// create actor2
		actor2 := &MockExchanger{}
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", actor2)
		require.NoError(t, err)
		require.NotNil(t, pid2)

		context.Tell(pid2, new(testpb.TestSend))
		require.NoError(t, context.getError())

		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With failed Tell", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create actor1
		actor1 := &MockExchanger{}
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    pid1,
		}

		// create actor2
		actor2 := &MockExchanger{}
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", actor2)
		require.NoError(t, err)
		require.NotNil(t, pid2)

		// wait a while and shutdown actor2
		pause.For(time.Second)
		assert.NoError(t, pid2.Shutdown(ctx))
		context.Tell(pid2, new(testpb.TestSend))
		require.Error(t, context.getError())

		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With successful Ask command", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)
		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create actor1
		actor1 := &MockExchanger{}
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    pid1,
		}

		// create actor2
		actor2 := &MockExchanger{}
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", actor2)
		require.NoError(t, err)
		require.NotNil(t, pid2)

		reply := context.Ask(pid2, new(testpb.TestReply), time.Minute)
		require.NotNil(t, reply)
		expected := new(testpb.Reply)
		actual, ok := reply.(*testpb.Reply)
		require.True(t, ok)
		assert.True(t, proto.Equal(expected, actual))

		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With failed Ask", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)
		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create actor1
		actor1 := &MockExchanger{}
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    pid1,
		}

		// create actor2
		actor2 := &MockExchanger{}
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", actor2)
		require.NoError(t, err)
		require.NotNil(t, pid2)

		// wait a while and shutdown actor2
		pause.For(time.Second)
		assert.NoError(t, pid2.Shutdown(ctx))

		context.Ask(pid2, new(testpb.TestReply), time.Minute)
		require.Error(t, context.getError())

		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With successful RemoteAsk", func(t *testing.T) {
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

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// create an exchanger two
		actorName2 := "Exchange2"
		actorRef2, err := sys.Spawn(ctx, actorName2, &MockExchanger{})
		require.NoError(t, err)
		assert.NotNil(t, actorRef2)

		// create actor1
		actor1 := &MockExchanger{}
		pid1, err := sys.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  sys.NoSender(),
			self:    pid1,
		}

		// get the address of the exchanger actor one
		addr1 := context.RemoteLookup(host, remotingPort, actorName2)
		// send the message to t exchanger actor one using remote messaging
		reply := context.Ask(addr1, new(testpb.TestReply), time.Minute)
		// perform some assertions
		require.NotNil(t, reply)
		actual, ok := reply.(*testpb.Reply)
		require.True(t, ok)
		expected := new(testpb.Reply)
		assert.True(t, proto.Equal(expected, actual))

		pause.For(time.Second)

		t.Cleanup(
			func() {
				assert.NoError(t, pid1.Shutdown(ctx))
				assert.NoError(t, sys.Stop(ctx))
			},
		)
	})
	t.Run("With failed RemoteAsk", func(t *testing.T) {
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

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// create an exchanger two
		actorName2 := "Exchange2"

		// create actor1
		actor1 := &MockExchanger{}
		pid1, err := sys.Spawn(ctx, "Exchange1", actor1)

		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  sys.NoSender(),
			self:    pid1,
		}

		addr := address.New(actorName2, sys.Name(), "127.0.0.1", remotingPort)
		context.Ask(newRemotePID(addr, pid1.remoting), new(testpb.TestReply), time.Minute)
		require.Error(t, context.getError())
		pause.For(time.Second)

		t.Cleanup(
			func() {
				assert.NoError(t, pid1.Shutdown(ctx))
				assert.NoError(t, sys.Stop(ctx))
			},
		)
	})
	t.Run("With successful RemoteTell", func(t *testing.T) {
		// create the context
		ctx := context.TODO()
		// define the logger to use
		logger := log.DiscardLogger
		// generate the remoting port
		nodePorts := dynaport.Get(2)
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

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// create an exchanger two
		actorName2 := "Exchange2"
		actorRef2, err := sys.Spawn(ctx, actorName2, &MockExchanger{})

		require.NoError(t, err)
		assert.NotNil(t, actorRef2)

		// create actor1
		actor1 := &MockExchanger{}
		sys2, err := NewActorSystem("sys", WithLogger(logger),
			WithRemote(remote.NewConfig(host, nodePorts[1])))

		require.NoError(t, err)
		require.NoError(t, sys2.Start(ctx))

		pause.For(time.Second)

		pid1, err := sys2.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  sys.NoSender(),
			self:    pid1,
		}

		// get the address of the exchanger actor one
		addr1 := context.RemoteLookup(host, remotingPort, actorName2)
		// send the message to t exchanger actor one using remote messaging
		context.Tell(addr1, new(testpb.TestRemoteSend))
		require.NoError(t, context.getError())
		pause.For(time.Second)

		t.Cleanup(
			func() {
				assert.NoError(t, pid1.Shutdown(ctx))
				assert.NoError(t, sys.Stop(ctx))
				assert.NoError(t, sys2.Stop(ctx))
			},
		)
	})
	t.Run("With failed RemoteTell", func(t *testing.T) {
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

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// create an exchanger two
		actorName2 := "Exchange2"

		// create actor1
		actor1 := &MockExchanger{}
		ports := dynaport.Get(1)
		sys2, err := NewActorSystem("sys", WithLogger(logger),
			WithRemote(remote.NewConfig(host, ports[0])))
		require.NoError(t, err)
		require.NoError(t, sys2.Start(ctx))
		pause.For(time.Second)

		pid1, err := sys2.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  sys.NoSender(),
			self:    pid1,
		}

		// send a message with no registered serializer (a plain string) to
		// force a synchronous error out of the remoting client; this is the
		// sync failure path the context must surface via getError.
		addr := address.New(actorName2, sys.Name(), "127.0.0.1", remotingPort)
		context.Tell(newRemotePID(addr, pid1.remoting), "not a registered proto message")
		require.Error(t, context.getError())
		pause.For(time.Second)

		t.Cleanup(
			func() {
				assert.NoError(t, pid1.Shutdown(ctx))
				assert.NoError(t, sys.Stop(ctx))
				assert.NoError(t, sys2.Stop(ctx))
			},
		)
	})
	t.Run("With address not found RemoteLookup", func(t *testing.T) {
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

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// create an exchanger two
		actorName2 := "Exchange2"

		// create actor1
		actor1 := &MockExchanger{}
		ports := dynaport.Get(1)
		sys2, err := NewActorSystem("sys", WithLogger(logger),
			WithRemote(remote.NewConfig(host, ports[0])))
		require.NoError(t, err)
		require.NoError(t, sys2.Start(ctx))
		pause.For(time.Second)

		pid1, err := sys2.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  sys.NoSender(),
			self:    pid1,
		}

		// actor not found — RemoteLookup returns nil and records ErrActorNotFound
		remotePID := context.RemoteLookup(host, remotingPort, actorName2)
		require.Nil(t, remotePID)
		require.Error(t, context.getError())
		require.ErrorIs(t, context.getError(), errors.ErrActorNotFound)

		pause.For(time.Second)

		t.Cleanup(
			func() {
				assert.NoError(t, pid1.Shutdown(ctx))
				assert.NoError(t, sys.Stop(ctx))
				assert.NoError(t, sys2.Stop(ctx))
			},
		)
	})
	t.Run("With failed RemoteLookup", func(t *testing.T) {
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
		)
		// assert there are no error
		require.NoError(t, err)

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// create an exchanger two
		actorName2 := "Exchange2"

		// create actor1
		actor1 := &MockExchanger{}
		ports := dynaport.Get(1)

		sys2, err := NewActorSystem("sys", WithLogger(logger),
			WithRemote(remote.NewConfig(host, ports[0])))
		require.NoError(t, err)
		require.NoError(t, sys2.Start(ctx))
		pause.For(time.Second)

		pid1, err := sys2.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  sys.NoSender(),
			self:    pid1,
		}
		context.RemoteLookup(host, remotingPort, actorName2)
		require.Error(t, context.getError())
		pause.For(time.Second)

		t.Cleanup(
			func() {
				assert.NoError(t, pid1.Shutdown(ctx))
				assert.NoError(t, sys.Stop(ctx))
				assert.NoError(t, sys2.Stop(ctx))
			},
		)
	})
	t.Run("With successful Shutdown", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)
		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create actor1
		actor1 := &MockExchanger{}
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)

		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    pid1,
		}

		context.Shutdown()
		require.NoError(t, context.getError())
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With successful SpawnChild", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)
		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the parent actor
		parent, err := actorSystem.Spawn(ctx, "Parent", NewMockSupervisor())
		require.NoError(t, err)
		assert.NotNil(t, parent)

		pause.For(time.Second)

		// create an instance of receive receiveCtx
		receiveCtx := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    parent,
		}

		// create the child actor
		name := "monitored"
		child := receiveCtx.Spawn(name, NewMockSupervised())
		assert.NotNil(t, child)
		assert.Len(t, receiveCtx.Children(), 1)

		actual := receiveCtx.Child(name)
		require.NotNil(t, actual)
		assert.Equal(t, child.Path().String(), actual.Path().String())

		t.Cleanup(
			func() {
				receiveCtx.Shutdown()
				assert.NoError(t, actorSystem.Stop(ctx))
			},
		)
	})
	t.Run("With failed SpawnChild", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the parent actor
		parent, err := actorSystem.Spawn(ctx, "Parent", NewMockSupervisor())
		require.NoError(t, err)
		assert.NotNil(t, parent)

		pause.For(time.Second)

		require.NoError(t, err)
		assert.NotNil(t, parent)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    parent,
		}

		// stop the actor
		context.Shutdown()

		// create the child actor
		context.Spawn("SpawnChild", NewMockSupervised())
		require.Error(t, context.getError())
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With not found Child", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the parent actor
		parent, err := actorSystem.Spawn(ctx, "Parent", NewMockSupervisor())
		require.NoError(t, err)
		assert.NotNil(t, parent)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    parent,
		}

		// create the child actor
		name := "monitored"
		child := context.Spawn(name, NewMockSupervised())
		assert.NotNil(t, child)
		assert.Len(t, context.Children(), 1)

		// stop the child
		require.NoError(t, child.Shutdown(ctx))

		context.Child(name)
		require.Error(t, context.getError())
		t.Cleanup(
			func() {
				context.Shutdown()
				assert.NoError(t, actorSystem.Stop(ctx))
			},
		)
	})
	t.Run("With dead parent Child", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)
		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the parent actor
		parent, err := actorSystem.Spawn(ctx, "Parent", NewMockSupervisor())

		require.NoError(t, err)
		assert.NotNil(t, parent)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    parent,
		}

		// create the child actor
		name := "monitored"
		child := context.Spawn(name, NewMockSupervised())
		assert.NotNil(t, child)
		assert.Len(t, context.Children(), 1)

		// stop the parent
		context.Shutdown()

		context.Child(name)
		require.Error(t, context.getError())
		t.Cleanup(
			func() {
				require.NoError(t, child.Shutdown(ctx))
				assert.NoError(t, actorSystem.Stop(ctx))
			},
		)
	})
	t.Run("With successful Stop", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)
		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)
		parent, err := actorSystem.Spawn(ctx, "Parent", NewMockSupervisor())

		require.NoError(t, err)
		assert.NotNil(t, parent)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    parent,
		}

		// create the child actor
		name := "monitored"
		child := context.Spawn(name, NewMockSupervised())
		assert.NotNil(t, child)
		assert.Len(t, context.Children(), 1)

		// stop the child actor
		context.Stop(child)
		require.NoError(t, context.getError())
		pause.For(time.Second)
		assert.Empty(t, context.Children())
		t.Cleanup(
			func() {
				context.Shutdown()
				assert.NoError(t, actorSystem.Stop(ctx))
			},
		)
	})
	t.Run("With child actor Stop freeing up parent link", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)
		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		parent, err := actorSystem.Spawn(ctx, "Parent", NewMockSupervisor())

		require.NoError(t, err)
		assert.NotNil(t, parent)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    parent,
		}

		// create the child actor
		name := "monitored"
		child := context.Spawn(name, NewMockSupervised())
		assert.NotNil(t, child)
		assert.Len(t, context.Children(), 1)

		// let us stop the child actor
		require.NoError(t, child.Shutdown(ctx))

		pause.For(time.Second)

		assert.Empty(t, context.Children())

		pause.For(time.Second)
		assert.Empty(t, context.Children())
		t.Cleanup(
			func() {
				context.Shutdown()
				assert.NoError(t, actorSystem.Stop(ctx))
			},
		)
	})
	t.Run("With failed Stop: child not defined", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)
		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		parent, err := actorSystem.Spawn(ctx, "Parent", NewMockSupervisor())

		require.NoError(t, err)
		assert.NotNil(t, parent)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    parent,
		}

		pause.For(time.Second)
		// stop the child actor
		context.Stop(actorSystem.NoSender())
		require.Error(t, context.getError())
		t.Cleanup(
			func() {
				context.Shutdown()
				assert.NoError(t, actorSystem.Stop(ctx))
			},
		)
	})
	t.Run("With failed Stop: parent is dead", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)
		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		parent, err := actorSystem.Spawn(ctx, "Parent", NewMockSupervisor())

		require.NoError(t, err)
		assert.NotNil(t, parent)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    parent,
		}

		name := "monitored"
		child := context.Spawn(name, NewMockSupervised())
		assert.NotNil(t, child)
		assert.Len(t, context.Children(), 1)

		pause.For(time.Second)

		context.Shutdown()

		pause.For(time.Second)

		// stop the child actor
		context.Stop(child)
		require.Error(t, context.getError())
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With failed Stop: actor not found", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)
		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		parent, err := actorSystem.Spawn(ctx, "Parent", NewMockSupervisor())
		require.NoError(t, err)
		assert.NotNil(t, parent)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    parent,
		}

		// create the child actor
		childPath := address.New("child", "sys", "127.0.0.1", ports[0])
		child, err := newPID(ctx, childPath, NewMockSupervisor(), &pidSettings{actorSystem: actorSystem, initMaxRetries: 1})

		require.NoError(t, err)

		// stop the child actor
		context.Stop(child)
		require.Error(t, context.getError())
		t.Cleanup(
			func() {
				context.Shutdown()
				assert.NoError(t, child.Shutdown(ctx))
				assert.NoError(t, actorSystem.Stop(ctx))
			},
		)
	})
	t.Run("With Stop when child is already stopped", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)
		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		parent, err := actorSystem.Spawn(ctx, "Parent", NewMockSupervisor())

		require.NoError(t, err)
		assert.NotNil(t, parent)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    parent,
		}

		// create the child actor
		name := "monitored"
		child := context.Spawn(name, NewMockSupervised())
		assert.NotNil(t, child)
		assert.Len(t, context.Children(), 1)

		// stop the child
		assert.NoError(t, child.Shutdown(ctx))
		// stop the child actor
		context.Stop(child)
		require.Error(t, context.getError())
		pause.For(time.Second)
		assert.Empty(t, context.Children())
		t.Cleanup(
			func() {
				context.Shutdown()
				assert.NoError(t, actorSystem.Stop(ctx))
			},
		)
	})
	t.Run("With failed Shutdown", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)
		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create actor1
		actor1 := &MockPostStopFailingActor{}
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    pid1,
		}

		context.Shutdown()
		require.Error(t, context.getError())
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With successful Forward", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create actorA
		actorA := &MockExchanger{}
		pidA, err := actorSystem.Spawn(ctx, "actorA", actorA)
		require.NoError(t, err)
		require.NotNil(t, pidA)

		// create actorC
		actorC := &MockExchanger{}
		pidC, err := actorSystem.Spawn(ctx, "actorC", actorC)
		require.NoError(t, err)
		require.NotNil(t, pidC)

		// create actorB
		actorB := &MockForwardingActor{
			actorRef: pidC,
		}

		pidB, err := actorSystem.Spawn(ctx, "actorB", actorB)
		require.NoError(t, err)
		require.NotNil(t, pidB)

		// actor A is killing actor C using a forward pattern
		// actorA tell actorB forward actorC
		die := new(testpb.TestBye)
		err = pidA.Tell(ctx, pidB, die)
		require.NoError(t, err)

		// wait for the async call to properly complete
		pause.For(time.Second)
		require.True(t, pidA.IsRunning())
		require.True(t, pidB.IsRunning())
		require.False(t, pidC.IsRunning())

		// let us shutdown the rest
		require.NoError(t, pidA.Shutdown(ctx))
		require.NoError(t, pidB.Shutdown(ctx))
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With Unhandled with no sender", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)
		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create a consumer
		consumer, err := actorSystem.Subscribe()
		require.NoError(t, err)

		// create actor1
		actor1 := &MockExchanger{}
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		send := new(testpb.TestSend)
		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: send,
			sender:  actorSystem.NoSender(),
			self:    pid1,
		}

		// calling unhandled will push the current message to deadletter
		context.Unhandled()

		// wait for messages to be published
		pause.For(time.Second)

		var items []*Deadletter
		for message := range consumer.Iterator() {
			payload := message.Payload()
			assert.Equal(t, eventsTopic, message.Topic())
			deadletter, ok := payload.(*Deadletter)
			if ok {
				items = append(items, deadletter)
			}
		}

		noSender := actorSystem.NoSender()
		require.Len(t, items, 1)
		deadletter := items[0]
		msg := deadletter.Message()
		actual := new(testpb.TestSend)
		actualMsg, ok := msg.(*testpb.TestSend)
		require.True(t, ok)

		require.True(t, proto.Equal(send, actualMsg))
		require.True(t, proto.Equal(send, actual))
		require.Equal(t, deadletter.Reason(), errors.ErrUnhandled.Error())
		path := deadletter.Sender()
		require.True(t, noSender.Path().Equals(path))

		assert.EqualValues(t, 1, len(consumer.Topics()))

		t.Cleanup(
			func() {
				// shutdown the consumer
				consumer.Shutdown()
				context.Shutdown()
				assert.NoError(t, actorSystem.Stop(ctx))
			},
		)
	})
	t.Run("With Unhandled with a sender", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create a consumer
		consumer, err := actorSystem.Subscribe()
		require.NoError(t, err)

		// create actor1
		actor1 := &MockExchanger{}
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)

		require.NoError(t, err)
		require.NotNil(t, pid1)

		actor2 := &MockExchanger{}
		// nolint
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", actor2)

		send := new(testpb.TestSend)
		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: send,
			sender:  pid2,
			self:    pid1,
		}

		// calling unhandled will push the current message to deadletter
		context.Unhandled()

		// wait for messages to be published
		pause.For(time.Second)

		var items []*Deadletter
		for message := range consumer.Iterator() {
			payload := message.Payload()
			deadletter, ok := payload.(*Deadletter)
			if ok {
				items = append(items, deadletter)
			}
		}

		require.Len(t, items, 1)
		deadletter := items[0]
		msg := deadletter.Message()
		actualMsg, ok := msg.(*testpb.TestSend)
		require.True(t, ok)
		actual := new(testpb.TestSend)
		require.True(t, proto.Equal(actual, actualMsg))
		require.Equal(t, deadletter.Reason(), errors.ErrUnhandled.Error())
		assert.Equal(t, deadletter.Sender().String(), pid2.Path().String())

		assert.EqualValues(t, 1, len(consumer.Topics()))

		require.NoError(t, pid2.Shutdown(ctx))
		// shutdown the consumer
		consumer.Shutdown()
		context.Shutdown()
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With Unhandled with system messages", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create a consumer
		consumer, err := actorSystem.Subscribe()
		require.NoError(t, err)

		// create actor1
		actor1 := &MockExchanger{}
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)

		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(PostStart),
			sender:  actorSystem.NoSender(),
			self:    pid1,
		}

		// calling unhandled will push the current message to deadletter
		context.Unhandled()

		// wait for messages to be published
		pause.For(time.Second)

		var items []*Deadletter
		for message := range consumer.Iterator() {
			payload := message.Payload()
			assert.Equal(t, eventsTopic, message.Topic())
			deadletter, ok := payload.(*Deadletter)
			if ok {
				items = append(items, deadletter)
			}
		}

		require.Empty(t, items)

		assert.EqualValues(t, 1, len(consumer.Topics()))

		t.Cleanup(
			func() {
				// shutdown the consumer
				consumer.Shutdown()
				context.Shutdown()
				assert.NoError(t, actorSystem.Stop(ctx))
			},
		)
	})
	t.Run("With Unhandled bumps the unhandled counter", func(t *testing.T) {
		ctx := context.TODO()
		actorSystem, err := NewActorSystem("sys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		pid, err := actorSystem.Spawn(ctx, "Exchange1", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid)

		require.Zero(t, pid.unhandledCount.Load())

		receiveContext := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    pid,
		}

		receiveContext.Unhandled()
		receiveContext.Unhandled()

		require.EqualValues(t, 2, pid.unhandledCount.Load())

		t.Cleanup(func() {
			assert.NoError(t, actorSystem.Stop(ctx))
		})
	})
	t.Run("With successful BatchTell", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create actor1
		actor1 := &MockExchanger{}
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    pid1,
		}

		// create actor2
		actor2 := &MockExchanger{}
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", actor2)
		require.NoError(t, err)
		require.NotNil(t, pid2)

		context.BatchTell(pid2, new(testpb.TestSend), new(testpb.TestSend))
		require.NoError(t, context.getError())

		pause.For(time.Second)
		assert.NoError(t, pid1.Shutdown(ctx))
		assert.NoError(t, pid2.Shutdown(ctx))
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With successful BatchTell as a Tell", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create actor1
		actor1 := &MockExchanger{}

		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    pid1,
		}

		// create actor2
		actor2 := &MockExchanger{}
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", actor2)
		require.NoError(t, err)
		require.NotNil(t, pid2)

		context.BatchTell(pid2, new(testpb.TestSend))
		require.NoError(t, context.getError())

		pause.For(time.Second)
		assert.NoError(t, pid1.Shutdown(ctx))
		assert.NoError(t, pid2.Shutdown(ctx))
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With failed BatchTell", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create actor1
		actor1 := &MockExchanger{}
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    pid1,
		}

		// create actor2
		actor2 := &MockExchanger{}
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", actor2)
		require.NoError(t, err)
		require.NotNil(t, pid2)

		// wait a while and shutdown actor2
		pause.For(time.Second)
		assert.NoError(t, pid2.Shutdown(ctx))

		context.BatchTell(pid2, new(testpb.TestSend), new(testpb.TestSend))
		require.Error(t, context.getError())

		pause.For(time.Second)
		assert.NoError(t, pid1.Shutdown(ctx))
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With successful BatchAsk", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create actor1
		actor1 := &MockExchanger{}
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    pid1,
		}

		// create actor2
		actor2 := &MockExchanger{}
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", actor2)
		require.NoError(t, err)
		require.NotNil(t, pid2)

		replies := context.BatchAsk(pid2, []any{new(testpb.TestReply), new(testpb.TestReply)}, time.Minute)
		require.NotNil(t, replies)
		require.Len(t, replies, 2)
		for reply := range replies {
			expected := new(testpb.Reply)
			actual, ok := reply.(*testpb.Reply)
			require.True(t, ok)
			assert.True(t, proto.Equal(expected, actual))
		}

		pause.For(time.Second)
		assert.NoError(t, pid1.Shutdown(ctx))
		assert.NoError(t, pid2.Shutdown(ctx))
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With failed BatchAsk", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create actor1
		actor1 := &MockExchanger{}

		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    pid1,
		}

		// create actor2
		actor2 := &MockExchanger{}
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", actor2)
		require.NoError(t, err)
		require.NotNil(t, pid2)

		// wait a while and shutdown actor2
		pause.For(time.Second)
		assert.NoError(t, pid2.Shutdown(ctx))

		context.BatchAsk(pid2, []any{new(testpb.TestReply), new(testpb.TestReply)}, time.Minute)
		require.Error(t, context.getError())

		pause.For(time.Second)
		assert.NoError(t, pid1.Shutdown(ctx))
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With successful RemoteBatchTell", func(t *testing.T) {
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

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// create test actor
		tester := "test"
		testActor := NewMockActor()
		testerRef, err := sys.Spawn(ctx, tester, testActor)
		require.NoError(t, err)
		require.NotNil(t, testerRef)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:    ctx,
			sender: sys.NoSender(),
			self:   testerRef,
		}

		// get the address of the exchanger actor one
		testerAddr := context.RemoteLookup(host, remotingPort, tester)
		// send the message to t exchanger actor one using remote messaging
		messages := []any{new(testpb.TestSend), new(testpb.TestSend), new(testpb.TestSend)}
		context.BatchTell(testerAddr, messages...)
		require.NoError(t, context.getError())
		// wait for processing to complete on the actor side
		pause.For(500 * time.Millisecond)
		require.EqualValues(t, 3, testerRef.ProcessedCount()-1)

		pause.For(time.Second)

		t.Cleanup(
			func() {
				assert.NoError(t, testerRef.Shutdown(ctx))
				assert.NoError(t, sys.Stop(ctx))
			},
		)
	})
	t.Run("With successful RemoteBatchAsk", func(t *testing.T) {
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

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// create test actor
		tester := "test"
		testActor := NewMockActor()
		testerRef, err := sys.Spawn(ctx, tester, testActor)
		require.NoError(t, err)
		require.NotNil(t, testerRef)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:    ctx,
			sender: sys.NoSender(),
			self:   testerRef,
		}

		// get the address of the exchanger actor one
		testerAddr := context.RemoteLookup(host, remotingPort, tester)
		// send the message to t exchanger actor one using remote messaging
		messages := []any{new(testpb.TestReply), new(testpb.TestReply), new(testpb.TestReply)}
		replies := context.BatchAsk(testerAddr, messages, time.Minute)
		require.NoError(t, context.getError())
		require.Len(t, replies, 3)
		pause.For(time.Second)

		t.Cleanup(
			func() {
				assert.NoError(t, testerRef.Shutdown(ctx))
				assert.NoError(t, sys.Stop(ctx))
			},
		)
	})
	t.Run("With RemoteBatchAsk when remoting is not enabled", func(t *testing.T) {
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

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// create test actor
		tester := "test"
		testActor := NewMockActor()
		testerRef, err := sys.Spawn(ctx, tester, testActor)
		require.NoError(t, err)
		require.NotNil(t, testerRef)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:    ctx,
			sender: sys.NoSender(),
			self:   testerRef,
		}

		testerRef.remoting = nil
		// Use a remote PID so BatchAsk takes the remote path; caller has no remoting so we get ErrRemotingDisabled
		remotingMock := mocksremote.NewClient(t)
		remoteTarget := newRemotePID(pathToAddress(testerRef.Path()), remotingMock)
		messages := []any{new(testpb.TestReply), new(testpb.TestReply), new(testpb.TestReply)}
		replies := context.BatchAsk(remoteTarget, messages, time.Minute)
		err = context.getError()
		require.Error(t, err)
		require.Nil(t, replies)
		assert.ErrorIs(t, err, errors.ErrRemotingDisabled)

		t.Cleanup(
			func() {
				assert.NoError(t, testerRef.Shutdown(ctx))
				assert.NoError(t, sys.Stop(ctx))
			},
		)
	})
	t.Run("With failed RemoteBatchTell", func(t *testing.T) {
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

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// create an exchanger two
		actorName2 := "Exchange2"

		// create actor1
		actor1 := &MockExchanger{}
		pid1, err := sys.Spawn(ctx, "Exchange1", actor1)

		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  sys.NoSender(),
			self:    pid1,
		}

		// send a message with no registered serializer so the remoting client
		// returns a synchronous error (ErrInvalidMessage) the context must
		// surface via getError.
		addr := address.New(actorName2, sys.Name(), "127.0.0.1", remotingPort)
		context.BatchTell(newRemotePID(addr, pid1.remoting), "not a registered proto message")
		require.Error(t, context.getError())
		pause.For(time.Second)

		t.Cleanup(
			func() {
				assert.NoError(t, pid1.Shutdown(ctx))
				assert.NoError(t, sys.Stop(ctx))
			},
		)
	})
	t.Run("With RemoteBatchTell when remoting is not enabled", func(t *testing.T) {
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

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// create test actor
		tester := "test"
		testActor := NewMockActor()
		testerRef, err := sys.Spawn(ctx, tester, testActor)
		require.NoError(t, err)
		require.NotNil(t, testerRef)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:    ctx,
			sender: sys.NoSender(),
			self:   testerRef,
		}

		// get the address of the exchanger actor one
		testerAddr := context.RemoteLookup(host, remotingPort, tester)

		testerRef.remoting = nil

		// send the message to t exchanger actor one using remote messaging
		messages := []any{new(testpb.TestSend), new(testpb.TestSend), new(testpb.TestSend)}
		context.BatchTell(testerAddr, messages...)
		err = context.getError()
		require.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrRemotingDisabled)

		pause.For(time.Second)

		t.Cleanup(
			func() {
				assert.NoError(t, testerRef.Shutdown(ctx))
				assert.NoError(t, sys.Stop(ctx))
			},
		)
	})
	t.Run("With successful RemoteBatchAsk", func(t *testing.T) {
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

		// start the actor system
		err = sys.Start(ctx)
		assert.NoError(t, err)

		// create an exchanger two
		actorName2 := "Exchange2"

		// create actor1
		actor1 := &MockExchanger{}
		pid1, err := sys.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  sys.NoSender(),
			self:    pid1,
		}

		addr := address.New(actorName2, sys.Name(), "127.0.0.1", remotingPort)
		context.BatchAsk(newRemotePID(addr, pid1.remoting), []any{new(testpb.TestReply)}, time.Minute)
		require.Error(t, context.getError())
		pause.For(time.Second)

		t.Cleanup(
			func() {
				assert.NoError(t, pid1.Shutdown(ctx))
				assert.NoError(t, sys.Stop(ctx))
			},
		)
	})
	t.Run("With RemoteReSpawn when actor not found returns ErrActorNotFound", func(t *testing.T) {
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

		pid1, err := sys.Spawn(ctx, "Exchange1", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid1)

		rctx := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  sys.NoSender(),
			self:    pid1,
		}

		remotePID := rctx.RemoteReSpawn(host, remotingPort, "nonexistent")
		require.Nil(t, remotePID)
		require.Error(t, rctx.getError())
		assert.ErrorIs(t, rctx.getError(), errors.ErrActorNotFound)

		t.Cleanup(func() {
			assert.NoError(t, pid1.Shutdown(ctx))
			assert.NoError(t, sys.Stop(ctx))
		})
	})

	t.Run("With RemoteReSpawn when actor found returns PID", func(t *testing.T) {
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

		pid1, err := sys.Spawn(ctx, "Exchange1", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid1)

		rctx := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  sys.NoSender(),
			self:    pid1,
		}

		remotePID := rctx.RemoteReSpawn(host, remotingPort, "Exchange1")
		require.NotNil(t, remotePID)
		assert.True(t, remotePID.IsRemote())
		require.NoError(t, rctx.getError())

		t.Cleanup(func() {
			assert.NoError(t, pid1.Shutdown(ctx))
			assert.NoError(t, sys.Stop(ctx))
		})
	})

	t.Run("With RemoteReSpawn when remoting unreachable returns error", func(t *testing.T) {
		ctx := context.TODO()
		logger := log.DiscardLogger
		nodePorts := dynaport.Get(1)
		remotingPort := nodePorts[0]
		host := "127.0.0.1"

		sys, err := NewActorSystem("test", WithLogger(logger))
		require.NoError(t, err)
		require.NoError(t, sys.Start(ctx))

		pid1, err := sys.Spawn(ctx, "Exchange1", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pid1)

		rctx := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  sys.NoSender(),
			self:    pid1,
		}

		remotePID := rctx.RemoteReSpawn(host, remotingPort, "Exchange2")
		require.Nil(t, remotePID)
		require.Error(t, rctx.getError())

		t.Cleanup(func() {
			assert.NoError(t, pid1.Shutdown(ctx))
			assert.NoError(t, sys.Stop(ctx))
		})
	})
	t.Run("With successful PipeTo", func(t *testing.T) {
		askTimeout := time.Minute
		ctx := context.TODO()
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create actor1
		actor1 := &MockExchanger{}
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create actor2
		actor2 := &MockExchanger{}

		pid2, err := actorSystem.Spawn(ctx, "Exchange2", actor2)
		require.NoError(t, err)
		require.NotNil(t, pid2)

		pause.For(time.Second)

		// zero message received by both actors
		require.Zero(t, pid1.ProcessedCount()-1)
		require.Zero(t, pid2.ProcessedCount()-1)

		// create an instance of receive context
		messageContext := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TaskComplete),
			sender:  actorSystem.NoSender(),
			self:    pid1,
		}

		task := func() (any, error) {
			// simulate a long-running task
			pause.For(500 * time.Millisecond)
			return new(testpb.TaskComplete), nil
		}
		messageContext.PipeTo(pid2, task)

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

		require.EqualValues(t, 3, pid1.ProcessedCount()-1)
		require.EqualValues(t, 1, pid2.ProcessedCount()-1)

		pause.For(time.Second)
		assert.NoError(t, pid1.Shutdown(ctx))
		assert.NoError(t, pid2.Shutdown(ctx))
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With failed PipeTo: no task defined", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create actor1
		actor1 := &MockExchanger{}

		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create actor2
		actor2 := &MockExchanger{}

		pid2, err := actorSystem.Spawn(ctx, "Exchange2", actor2)
		require.NoError(t, err)
		require.NotNil(t, pid2)

		pause.For(time.Second)

		// zero message received by both actors
		require.Zero(t, pid1.ProcessedCount()-1)
		require.Zero(t, pid2.ProcessedCount()-1)

		// create an instance of receive context
		messageContext := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TaskComplete),
			sender:  actorSystem.NoSender(),
			self:    pid1,
		}

		messageContext.PipeTo(pid2, nil)
		require.Error(t, messageContext.getError())
		assert.NoError(t, pid1.Shutdown(ctx))
		assert.NoError(t, pid2.Shutdown(ctx))
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With failed PipeTo: task returns an error", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create a deadletter subscriber
		consumer, err := actorSystem.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, consumer)

		// create actor1
		actor1 := &MockExchanger{}

		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create actor2
		actor2 := &MockExchanger{}

		pid2, err := actorSystem.Spawn(ctx, "Exchange2", actor2)
		require.NoError(t, err)
		require.NotNil(t, pid2)

		pause.For(time.Second)

		// zero message received by both actors
		require.Zero(t, pid1.ProcessedCount()-1)
		require.Zero(t, pid2.ProcessedCount()-1)

		task := func() (any, error) {
			// simulate a long-running task
			pause.For(500 * time.Millisecond)
			return nil, assert.AnError
		}

		// create an instance of receive context
		messageContext := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TaskComplete),
			sender:  actorSystem.NoSender(),
			self:    pid1,
		}

		messageContext.PipeTo(pid2, task)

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

		assert.NoError(t, pid1.Shutdown(ctx))
		assert.NoError(t, pid2.Shutdown(ctx))
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With successful SendAsync command", func(t *testing.T) {
		ctx := context.Background()
		actorSystem, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := actorSystem.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		// create actor1
		actor1 := &MockExchanger{}
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    pid1,
		}

		// create actor2
		actor2 := &MockExchanger{}
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", actor2)
		require.NoError(t, err)
		require.NotNil(t, pid2)

		context.SendAsync(pid2.Name(), new(testpb.TestSend))
		require.NoError(t, context.getError())

		t.Cleanup(
			func() {
				assert.NoError(t, actorSystem.Stop(ctx))
			},
		)
	})
	t.Run("With failed SendAsync", func(t *testing.T) {
		ctx := context.Background()
		actorSystem, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := actorSystem.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		// create actor1
		actor1 := &MockExchanger{}
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    pid1,
		}

		// create actor2
		actor2 := &MockExchanger{}
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", actor2)
		require.NoError(t, err)
		require.NotNil(t, pid2)

		// wait a while and shutdown actor2
		pause.For(time.Second)
		assert.NoError(t, pid2.Shutdown(ctx))
		context.SendAsync(pid2.Name(), new(testpb.TestSend))
		require.Error(t, context.getError())

		t.Cleanup(
			func() {
				assert.NoError(t, actorSystem.Stop(ctx))
			},
		)
	})
	t.Run("With successful SendSync command", func(t *testing.T) {
		ctx := context.Background()
		actorSystem, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := actorSystem.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		// create actor1
		actor1 := &MockExchanger{}
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    pid1,
		}

		// create actor2
		actor2 := &MockExchanger{}
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", actor2)
		require.NoError(t, err)
		require.NotNil(t, pid2)

		reply := context.SendSync(pid2.Name(), new(testpb.TestReply), time.Minute)
		require.NotNil(t, reply)
		expected := new(testpb.Reply)
		actual, ok := reply.(*testpb.Reply)
		require.True(t, ok)
		assert.True(t, proto.Equal(expected, actual))
		require.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With failed SendSync", func(t *testing.T) {
		ctx := context.Background()
		actorSystem, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := actorSystem.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		// create actor1
		actor1 := &MockExchanger{}
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    pid1,
		}

		// create actor2
		actor2 := &MockExchanger{}
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", actor2)
		require.NoError(t, err)
		require.NotNil(t, pid2)

		// wait a while and shutdown actor2
		pause.For(time.Second)
		assert.NoError(t, pid2.Shutdown(ctx))

		context.SendSync(pid2.Name(), new(testpb.TestReply), time.Minute)
		require.Error(t, context.getError())

		t.Cleanup(
			func() {
				assert.NoError(t, actorSystem.Stop(ctx))
			},
		)
	})
	t.Run("With Stash when stash not set", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the actor path
		actor := &MockStashingActor{}
		pid, err := actorSystem.Spawn(ctx, "stashQA", actor)
		require.NoError(t, err)
		require.NotNil(t, pid)

		// wait for the actor to properly start
		pause.For(5 * time.Millisecond)

		// create a receiveContext
		receiveContext := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    pid,
		}

		receiveContext.Stash()
		err = receiveContext.getError()
		require.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrStashBufferNotSet)
		err = pid.Shutdown(ctx)
		assert.NoError(t, err)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With Unstash when stash not set", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the actor path
		actor := &MockStashingActor{}

		pid, err := actorSystem.Spawn(ctx, "stashQA", actor)
		require.NoError(t, err)
		require.NotNil(t, pid)

		// wait for the actor to properly start
		pause.For(5 * time.Millisecond)

		// create a receiveContext
		receiveContext := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    pid,
		}

		receiveContext.Unstash()
		err = receiveContext.getError()
		require.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrStashBufferNotSet)
		err = pid.Shutdown(ctx)
		assert.NoError(t, err)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With UnstashAll when stash not set", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create the actor path
		actor := &MockStashingActor{}

		pid, err := actorSystem.Spawn(ctx, "stashQA", actor)
		require.NoError(t, err)
		require.NotNil(t, pid)

		// wait for the actor to properly start
		pause.For(5 * time.Millisecond)

		// create a receive context
		receiveContext := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    pid,
		}

		receiveContext.UnstashAll()
		err = receiveContext.getError()
		require.Error(t, err)
		assert.ErrorIs(t, err, errors.ErrStashBufferNotSet)
		err = pid.Shutdown(ctx)
		assert.NoError(t, err)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With successful Forward", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(2)
		host := "127.0.0.1"

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		actorSystem2, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[1])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem2)

		require.NoError(t, actorSystem2.Start(ctx))

		// create actorA
		pidA, err := actorSystem2.Spawn(ctx, "ExchangeA", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pidA)

		pidC, err := actorSystem2.Spawn(ctx, "ExchangeC", &MockForwardTargetActor{})
		require.NoError(t, err)
		require.NotNil(t, pidC)

		// create actorB
		actorB := &MockForwardingActor{
			remoteRef: pidC,
		}

		pidB, err := actorSystem2.Spawn(ctx, "ExchangeB", actorB)
		require.NoError(t, err)
		require.NotNil(t, pidB)

		// actor A is killing actor C using a forward pattern
		// actorA tell actorB forward actorC
		err = pidA.Tell(ctx, pidB, new(testpb.TestRemoteForward))
		require.NoError(t, err)

		// wait for the async call to properly complete
		pause.For(time.Second)
		require.True(t, pidA.IsRunning())
		require.True(t, pidB.IsRunning())
		require.False(t, pidC.IsRunning())

		// let us shutdown the rest
		require.NoError(t, pidA.Shutdown(ctx))
		require.NoError(t, pidB.Shutdown(ctx))
	})
	t.Run("With Forward of an Ask the final actor answers the asker", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(2)
		host := "127.0.0.1"

		actorSystem, err := NewActorSystem("testSys", WithRemote(remote.NewConfig(host, ports[0])), WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))
		t.Cleanup(func() { _ = actorSystem.Stop(ctx) })

		final, err := actorSystem.Spawn(ctx, "final", NewMockActor())
		require.NoError(t, err)

		front, err := actorSystem.Spawn(ctx, "front", &MockForwardingActor{actorRef: final})
		require.NoError(t, err)

		// a local Ask
		reply, err := Ask(ctx, front, new(testpb.TestReply), time.Second)
		require.NoError(t, err)
		require.Equal(t, "received message", reply.(*testpb.Reply).GetContent())

		// an Ask from another node
		other, err := NewActorSystem("testSys", WithRemote(remote.NewConfig(host, ports[1])), WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, other.Start(ctx))
		t.Cleanup(func() { _ = other.Stop(ctx) })

		remoteFront, err := other.NoSender().RemoteLookup(ctx, host, ports[0], "front")
		require.NoError(t, err)

		reply, err = other.NoSender().Ask(ctx, remoteFront, new(testpb.TestReply), time.Second)
		require.NoError(t, err)
		require.Equal(t, "received message", reply.(*testpb.Reply).GetContent())
	})
	t.Run("With failed Forward to stopped actor", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(2)
		host := "127.0.0.1"

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		actorSystem2, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[1])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem2)

		require.NoError(t, actorSystem2.Start(ctx))

		// create actorA
		pidA, err := actorSystem2.Spawn(ctx, "ExchangeA", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pidA)

		pidC, err := actorSystem2.Spawn(ctx, "ExchangeC", &MockForwardTargetActor{})
		require.NoError(t, err)
		require.NotNil(t, pidC)

		// create actorB
		actorB := &MockForwardingActor{
			remoteRef: pidC,
		}

		require.NoError(t, pidC.Shutdown(ctx))

		pidB, err := actorSystem2.Spawn(ctx, "ExchangeB", actorB)
		require.NoError(t, err)
		require.NotNil(t, pidB)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestRemoteForward),
			sender:  pidA,
			self:    pidB,
		}

		// actor A is killing actor C using a forward pattern
		// actorA tell actorB forward actorC
		context.Forward(pidC)
		require.Error(t, context.getError())

		// let us shutdown the rest
		require.NoError(t, pidA.Shutdown(ctx))
		require.NoError(t, pidB.Shutdown(ctx))

		assert.NoError(t, actorSystem.Stop(ctx))
		assert.NoError(t, actorSystem2.Stop(ctx))
	})
	t.Run("With successful Forward case 2", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(2)
		host := "127.0.0.1"

		actorSystem, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[0])),
			WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NotNil(t, actorSystem)

		require.NoError(t, actorSystem.Start(ctx))

		actorSystem2, err := NewActorSystem("testSys",
			WithRemote(remote.NewConfig(host, ports[1])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NotNil(t, actorSystem2)

		require.NoError(t, actorSystem2.Start(ctx))

		// create actorA
		pidA, err := actorSystem2.Spawn(ctx, "ExchangeA", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pidA)

		pidC, err := actorSystem2.Spawn(ctx, "ExchangeC", &MockForwardTargetActor{})
		require.NoError(t, err)
		require.NotNil(t, pidC)

		// create actorB
		actorB := &MockForwardingActor{
			remoteRef: pidC,
		}

		pidB, err := actorSystem2.Spawn(ctx, "ExchangeB", actorB)
		require.NoError(t, err)
		require.NotNil(t, pidB)

		// actor A is killing actor C using a forward pattern
		// actorA tell actorB forward actorC
		err = pidA.remoteTell(ctx, pathToAddress(pidB.Path()), new(testpb.TestRemoteForward))
		require.NoError(t, err)

		// wait for the async call to properly complete
		pause.For(time.Second)
		require.True(t, pidA.IsRunning())
		require.True(t, pidB.IsRunning())
		require.False(t, pidC.IsRunning())

		// let us shutdown the rest
		require.NoError(t, pidA.Shutdown(ctx))
		require.NoError(t, pidB.Shutdown(ctx))
		assert.NoError(t, actorSystem.Stop(ctx))
		assert.NoError(t, actorSystem2.Stop(ctx))
	})
	t.Run("With successful ForwardTo", func(t *testing.T) {
		// create a context
		ctx := context.TODO()
		// start the NATS server
		srv := startNatsServer(t)

		// create and start system cluster
		actorSystem, provider1 := startNATsSystem(t, srv.Addr().String())
		require.NotNil(t, actorSystem)
		require.NotNil(t, provider1)

		// create and start system cluster
		actorSystem2, provider2 := startNATsSystem(t, srv.Addr().String())
		require.NotNil(t, actorSystem2)
		require.NotNil(t, provider2)

		// create actorA
		pidA, err := actorSystem2.Spawn(ctx, "ExchangeA", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pidA)

		// create actorC
		pidC, err := actorSystem2.Spawn(ctx, "ExchangeC", &MockForwardTargetActor{})
		require.NoError(t, err)
		require.NotNil(t, pidC)

		// create actorB
		actorB := &MockForwardingActor{
			remoteRef: pidC,
		}

		pidB, err := actorSystem2.Spawn(ctx, "ExchangeB", actorB)
		require.NoError(t, err)
		require.NotNil(t, pidB)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestRemoteForward),
			sender:  pidA,
			self:    pidB,
		}

		// actor A is killing actor C using a forward pattern
		// actorA tell actorB forward actorC
		context.ForwardTo("ExchangeC")
		require.NoError(t, context.getError())

		// wait for the async call to properly complete
		pause.For(time.Second)

		require.True(t, pidA.IsRunning())
		require.True(t, pidB.IsRunning())
		require.False(t, pidC.IsRunning())

		// let us shutdown the rest
		require.NoError(t, actorSystem.Stop(ctx))
		require.NoError(t, actorSystem2.Stop(ctx))
		srv.Shutdown()
	})
	t.Run("With failed ForwardTo", func(t *testing.T) {
		// create a context
		ctx := context.TODO()
		// start the NATS server
		srv := startNatsServer(t)

		// create and start system cluster
		actorSystem, provider1 := startNATsSystem(t, srv.Addr().String())
		require.NotNil(t, actorSystem)
		require.NotNil(t, provider1)

		// create and start system cluster
		actorSystem2, provider2 := startNATsSystem(t, srv.Addr().String())
		require.NotNil(t, actorSystem2)
		require.NotNil(t, provider2)

		// create actorA
		pidA, err := actorSystem2.Spawn(ctx, "ExchangeA", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pidA)

		// actorB's target was never spawned. ForwardTo must surface the
		// lookup failure via the context's error channel.
		actorB := &MockForwardingActor{remoteRef: nil}

		pidB, err := actorSystem2.Spawn(ctx, "ExchangeB", actorB)
		require.NoError(t, err)
		require.NotNil(t, pidB)

		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestRemoteForward),
			sender:  pidA,
			self:    pidB,
		}

		context.ForwardTo("NonExistentActor")
		require.Error(t, context.getError())

		// wait for the async call to properly complete
		pause.For(time.Second)

		// let us shutdown the rest
		require.NoError(t, actorSystem.Stop(ctx))
		require.NoError(t, actorSystem2.Stop(ctx))
		srv.Shutdown()
	})
	t.Run("With Watch/UnWatch", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create actor1
		actor1 := &MockExchanger{}
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    pid1,
		}

		// create actor2
		actor2 := &MockExchanger{}
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", actor2)
		require.NoError(t, err)
		require.NotNil(t, pid2)

		// watch actor2
		context.Watch(pid2)

		pnode, ok := pid2.ActorSystem().tree().node(pid2.ID())
		require.True(t, ok)

		found := false
		for _, watcher := range pnode.watchers {
			if watcher.Equals(pid1) {
				found = true
				break
			}
		}

		require.True(t, found)

		// reset the found
		found = false
		// unwatch actor2
		context.UnWatch(pid2)
		for _, watcher := range pnode.watchers {
			if watcher.Equals(pid1) {
				found = true
				break
			}
		}

		require.False(t, found)
		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With extensions", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create actor1
		actor1 := &MockExchanger{}
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    pid1,
		}

		extensions := context.Extensions()
		require.NotNil(t, extensions)
		require.Empty(t, extensions)

		extension := context.Extension("test")
		require.Nil(t, extension)

		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})

	t.Run("With successful Reinstate", func(t *testing.T) {
		ctx := context.Background()
		actorSystem, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := actorSystem.Start(ctx)
		assert.NoError(t, err)

		consumer, err := actorSystem.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, consumer)

		// create actor1
		actor1 := &MockExchanger{}
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    pid1,
		}

		// create actor2
		actor2 := &MockExchanger{}
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", actor2)
		require.NoError(t, err)
		require.NotNil(t, pid2)

		// suspend actor2
		pid2.suspend("test")
		require.True(t, pid2.IsSuspended())
		require.False(t, pid2.IsRunning())

		// reinstate actor2
		context.Reinstate(pid2)
		require.NoError(t, context.getError())
		require.True(t, pid2.IsRunning())
		require.False(t, pid2.IsSuspended())

		var items []*ActorReinstated
		for message := range consumer.Iterator() {
			payload := message.Payload()
			reinstated, ok := payload.(*ActorReinstated)
			if ok {
				items = append(items, reinstated)
			}
		}

		require.Len(t, items, 1)
		item := items[0]
		require.Equal(t, pid2.Path().String(), item.ActorPath().String())
		require.NotZero(t, item.ReinstatedAt())

		require.NoError(t, actorSystem.Stop(ctx))
	})

	t.Run("With failed Reinstate", func(t *testing.T) {
		ctx := context.Background()
		actorSystem, _ := NewActorSystem("testSys", WithLogger(log.DiscardLogger))

		// start the actor system
		err := actorSystem.Start(ctx)
		assert.NoError(t, err)

		pause.For(time.Second)

		// create actor1
		actor1 := &MockExchanger{}
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    pid1,
		}

		// create actor2
		actor2 := &MockExchanger{}
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", actor2)
		require.NoError(t, err)
		require.NotNil(t, pid2)

		// stop actor2
		err = pid2.Shutdown(ctx)
		require.NoError(t, err)

		pause.For(time.Second)
		require.False(t, pid2.IsRunning())

		// reinstate actor2
		context.Reinstate(pid2)
		require.Error(t, context.getError())

		require.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With successful ReinstateNamed", func(t *testing.T) {
		// create a context
		ctx := context.TODO()
		// start the NATS server
		srv := startNatsServer(t)

		// create and start system cluster
		actorSystem, provider1 := startNATsSystem(t, srv.Addr().String())
		require.NotNil(t, actorSystem)
		require.NotNil(t, provider1)

		// create and start system cluster
		actorSystem2, provider2 := startNATsSystem(t, srv.Addr().String())
		require.NotNil(t, actorSystem2)
		require.NotNil(t, provider2)

		consumer, err := actorSystem2.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, consumer)

		// create actorA
		pidA, err := actorSystem.Spawn(ctx, "ExchangeA", &MockExchanger{})
		require.NoError(t, err)
		require.NotNil(t, pidA)

		pause.For(time.Second)

		// create actorB
		pidB, err := actorSystem2.Spawn(ctx, "ExchangeC", &MockForwardTargetActor{})
		require.NoError(t, err)
		require.NotNil(t, pidB)

		pause.For(time.Second)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			self:    pidA,
		}

		pidB.suspend("test")
		require.True(t, pidB.IsSuspended())
		require.False(t, pidB.IsRunning())

		context.ReinstateNamed("ExchangeC")

		// wait for the async call to properly complete
		pause.For(time.Second)

		require.NoError(t, context.getError())
		require.True(t, pidB.IsRunning())
		require.False(t, pidB.IsSuspended())

		var items []*ActorReinstated
		for message := range consumer.Iterator() {
			payload := message.Payload()
			reinstated, ok := payload.(*ActorReinstated)
			if ok {
				items = append(items, reinstated)
			}
		}

		require.Len(t, items, 1)
		item := items[0]
		require.Equal(t, pidB.ID(), item.ActorPath().String())
		require.NotZero(t, item.ReinstatedAt())

		// let us shutdown the rest
		require.NoError(t, actorSystem.Stop(ctx))
		require.NoError(t, actorSystem2.Stop(ctx))
		srv.Shutdown()
	})
	t.Run("With successful PipeToName", func(t *testing.T) {
		askTimeout := time.Minute
		ctx := context.TODO()
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create actor1
		actor1 := &MockExchanger{}
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create actor2
		actor2 := &MockExchanger{}

		pid2, err := actorSystem.Spawn(ctx, "Exchange2", actor2)
		require.NoError(t, err)
		require.NotNil(t, pid2)

		pause.For(time.Second)

		// zero message received by both actors
		require.Zero(t, pid1.ProcessedCount()-1)
		require.Zero(t, pid2.ProcessedCount()-1)

		// create an instance of receive context
		messageContext := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TaskComplete),
			sender:  actorSystem.NoSender(),
			self:    pid1,
		}

		task := func() (any, error) {
			// simulate a long-running task
			pause.For(500 * time.Millisecond)
			return new(testpb.TaskComplete), nil
		}
		messageContext.PipeToName("Exchange2", task)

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

		require.EqualValues(t, 3, pid1.ProcessedCount()-1)
		require.EqualValues(t, 1, pid2.ProcessedCount()-1)

		pause.For(time.Second)
		assert.NoError(t, pid1.Shutdown(ctx))
		assert.NoError(t, pid2.Shutdown(ctx))
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With failed PipeToName: no task defined", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create actor1
		actor1 := &MockExchanger{}

		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create actor2
		actor2 := &MockExchanger{}

		pid2, err := actorSystem.Spawn(ctx, "Exchange2", actor2)
		require.NoError(t, err)
		require.NotNil(t, pid2)

		pause.For(time.Second)

		// zero message received by both actors
		require.Zero(t, pid1.ProcessedCount()-1)
		require.Zero(t, pid2.ProcessedCount()-1)

		// create an instance of receive context
		messageContext := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TaskComplete),
			sender:  actorSystem.NoSender(),
			self:    pid1,
		}

		messageContext.PipeToName("Exchange2", nil)
		require.Error(t, messageContext.getError())
		assert.NoError(t, pid1.Shutdown(ctx))
		assert.NoError(t, pid2.Shutdown(ctx))
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With failed PipeToName: task returns an error", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create a deadletter subscriber
		consumer, err := actorSystem.Subscribe()
		require.NoError(t, err)
		require.NotNil(t, consumer)

		// create actor1
		actor1 := &MockExchanger{}

		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create actor2
		actor2 := &MockExchanger{}

		pid2, err := actorSystem.Spawn(ctx, "Exchange2", actor2)
		require.NoError(t, err)
		require.NotNil(t, pid2)

		pause.For(time.Second)

		// zero message received by both actors
		require.Zero(t, pid1.ProcessedCount()-1)
		require.Zero(t, pid2.ProcessedCount()-1)

		task := func() (any, error) {
			// simulate a long-running task
			pause.For(500 * time.Millisecond)
			return nil, assert.AnError
		}

		// create an instance of receive context
		messageContext := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TaskComplete),
			sender:  actorSystem.NoSender(),
			self:    pid1,
		}

		messageContext.PipeToName("Exchange2", task)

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

		assert.NoError(t, pid1.Shutdown(ctx))
		assert.NoError(t, pid2.Shutdown(ctx))
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With Sender and Receiver Address", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		// create actor1
		actor1 := &MockExchanger{}
		pid1, err := actorSystem.Spawn(ctx, "Exchange1", actor1)
		require.NoError(t, err)
		require.NotNil(t, pid1)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    pid1,
		}

		senderAddr := pathToAddress(context.Sender().Path())
		require.NotNil(t, senderAddr)
		require.True(t, senderAddr.Equals(pathToAddress(actorSystem.NoSender().Path())))

		receiverAddr := pathToAddress(context.Self().Path())
		require.NotNil(t, receiverAddr)
		require.True(t, receiverAddr.Equals(pathToAddress(pid1.Path())))

		// create actor2
		actor2 := &MockExchanger{}
		pid2, err := actorSystem.Spawn(ctx, "Exchange2", actor2)
		require.NoError(t, err)
		require.NotNil(t, pid2)

		// simulate a remote sender: materialise pid2's address as a remote PID
		context = &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  newRemotePID(pathToAddress(pid2.Path()), pid2.remoting),
			self:    pid1,
		}

		senderAddr = pathToAddress(context.Sender().Path())
		require.NotNil(t, senderAddr)
		require.True(t, senderAddr.Equals(pathToAddress(pid2.Path())))

		context = &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  nil,
			self:    nil, // may never happen but for test sake
		}

		senderAddr = pathToAddress(context.Sender().Path())
		require.NotNil(t, senderAddr)
		require.True(t, senderAddr.Equals(address.NoSender()))

		receiverAddr = pathToAddress(context.Self().Path())
		require.NotNil(t, receiverAddr)
		require.True(t, receiverAddr.Equals(address.NoSender()))

		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With dependency injection", func(t *testing.T) {
		ctx := context.TODO()
		ports := dynaport.Get(1)

		actorSystem, err := NewActorSystem("sys",
			WithRemote(remote.NewConfig("127.0.0.1", ports[0])),
			WithLogger(log.DiscardLogger))

		require.NoError(t, err)
		require.NoError(t, actorSystem.Start(ctx))

		pause.For(time.Second)

		dependencyID := "dependency"
		dependency := NewMockDependency(dependencyID, "some-test", "some-test")
		actor1 := &MockExchanger{}
		pid, err := actorSystem.Spawn(ctx, "Exchange1", actor1, WithDependencies(dependency), WithLongLived())
		require.NoError(t, err)
		require.NotNil(t, pid)

		pause.For(time.Second)

		// create an instance of receive context
		context := &ReceiveContext{
			ctx:     ctx,
			message: new(testpb.TestSend),
			sender:  actorSystem.NoSender(),
			self:    pid,
		}

		deps := context.Dependencies()
		require.NotNil(t, deps)
		require.Len(t, deps, 1)

		dep := context.Dependency(dependencyID)
		require.NotNil(t, dep)

		mockDep, ok := dep.(*MockDependency)
		require.True(t, ok)
		require.Equal(t, dependencyID, mockDep.id)

		assert.NoError(t, actorSystem.Stop(ctx))
	})
}

func TestReceiveContextCarriesTheAskDeadline(t *testing.T) {
	type key struct{}
	parent := context.WithValue(context.Background(), key{}, "value")

	t.Run("a message without a deadline keeps its context", func(t *testing.T) {
		rctx := &ReceiveContext{ctx: parent}
		require.Equal(t, parent, rctx.Context())
		require.Nil(t, rctx.deadlineScope)

		// nothing to release
		rctx.releaseDeadlineContext()
	})

	t.Run("the context ends at the deadline and when the turn ends", func(t *testing.T) {
		rctx := &ReceiveContext{ctx: parent, deadline: askDeadline(parent, time.Minute)}

		derived := rctx.Context()
		deadline, ok := derived.Deadline()
		require.True(t, ok)
		require.WithinDuration(t, time.Now().Add(time.Minute), deadline, time.Second)
		require.Equal(t, "value", derived.Value(key{}))
		require.NoError(t, derived.Err())

		// one derived context per turn
		require.Equal(t, derived, rctx.Context())

		rctx.releaseDeadlineContext()
		require.ErrorIs(t, derived.Err(), context.Canceled)
		require.Nil(t, rctx.deadlineScope)
	})

	t.Run("a sender context that ends earlier is returned as is", func(t *testing.T) {
		sender, cancel := context.WithTimeout(parent, time.Second)
		t.Cleanup(cancel)

		rctx := &ReceiveContext{ctx: sender, deadline: askDeadline(parent, time.Minute)}
		require.Equal(t, sender, rctx.Context())
		require.Nil(t, rctx.deadlineScope.cancel)

		rctx.releaseDeadlineContext()
		require.NoError(t, sender.Err())
	})

	t.Run("a recycled context forgets the deadline and its envelope keeps it", func(t *testing.T) {
		rctx := getContext()
		rctx.ctx = parent
		rctx.deadline = askDeadline(parent, time.Minute)
		_ = rctx.Context()

		again := new(ReceiveContext)
		again.open(envelopeOf(rctx.ctx, rctx), nil)
		require.Equal(t, rctx.deadline, again.deadline)
		require.Nil(t, again.deadlineScope)

		rctx.reset()
		require.Zero(t, rctx.deadline)
		require.Nil(t, rctx.deadlineScope)
	})
}

func TestActorSkipsAnExpiredAskAtDispatch(t *testing.T) {
	ctx := context.Background()

	sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, sys.Start(ctx))
	t.Cleanup(func() { _ = sys.Stop(ctx) })

	worker, err := sys.Spawn(ctx, "worker", &MockReentrancyActor{receive: func(rctx *ReceiveContext) {
		if _, ok := rctx.Message().(*testpb.Reply); ok {
			t.Error("an expired ask reached Receive")
		}
	}})
	require.NoError(t, err)

	received := &ReceiveContext{ctx: ctx, self: worker, sender: sys.NoSender(), message: new(testpb.Reply), deadline: askDeadline(ctx, -time.Second)}
	worker.dispatchOne(received, time.Now())
}

// TestReceiveContextOpen verifies that a worker's turn context is
// filled for each message without leaking what handling the previous one
// left on it.
func TestReceiveContextOpen(t *testing.T) {
	self := &PID{}
	sender := &PID{}
	ctx := context.WithValue(context.Background(), mailboxTestCtxKey{}, "v")

	// each case leaves exactly one field behind, so every condition of the
	// reset check is exercised on its own
	leftBehind := map[string]func(rctx *ReceiveContext){
		"an error":        func(rctx *ReceiveContext) { rctx.err = assert.AnError },
		"a reply channel": func(rctx *ReceiveContext) { rctx.response = make(chan any, 1) },
		"a request id":    func(rctx *ReceiveContext) { rctx.requestID = "request" },
		"a deadline":      func(rctx *ReceiveContext) { rctx.deadline = 1 },
	}

	for name, leave := range leftBehind {
		t.Run("clears "+name+" left behind", func(t *testing.T) {
			rctx := &ReceiveContext{self: self}
			leave(rctx)

			rctx.open(newTellEnvelope(ctx, sender, "next"), self)
			require.NoError(t, rctx.getError())
			require.Nil(t, rctx.response)
			require.Empty(t, rctx.requestID)
			require.Zero(t, rctx.deadline)
			require.Same(t, self, rctx.Self(), "a reset must not lose the actor")
			require.Same(t, sender, rctx.Sender())
			require.Equal(t, "next", rctx.Message())
			require.Equal(t, "v", rctx.Context().Value(mailboxTestCtxKey{}))
		})
	}

	t.Run("fills a clean context", func(t *testing.T) {
		rctx := &ReceiveContext{}
		rctx.open(newTellEnvelope(context.Background(), nil, "first"), self)
		require.Same(t, self, rctx.Self())
		require.Nil(t, rctx.sender)
		require.Equal(t, "first", rctx.Message())

		rctx.open(newTellEnvelope(ctx, sender, "second"), self)
		require.Same(t, sender, rctx.Sender())
		require.Equal(t, "second", rctx.Message())
	})
}

// TestReceiveContextTellSchedulesOnTheTurnWorker verifies that Tell and
// BatchTell made from a turn schedule an idle recipient on the worker running
// the turn, and on the dispatcher's shared queue when there is no turn.
func TestReceiveContextTellSchedulesOnTheTurnWorker(t *testing.T) {
	newSender := func() *PID {
		sender := &PID{}
		sender.setState(runningState, true)
		return sender
	}

	t.Run("Tell from a turn", func(t *testing.T) {
		d := newDispatcher(2, dispatcherThroughput)
		sender := newSender()
		sender.turnWorker.Store(d.workers[1])
		recipient := newDispatchTestPID(d)

		(&ReceiveContext{self: sender}).Tell(recipient, new(testpb.TestSend))
		require.Same(t, recipient, d.readyQueue.locals[1].popRunnext(), "the recipient is the turn worker's next actor")
		require.Zero(t, d.readyQueue.locals[1].length())
		require.Zero(t, d.readyQueue.globalLen())
		require.Equal(t, dispatchScheduled, recipient.schedState.v.Load())
	})

	t.Run("BatchTell from a turn", func(t *testing.T) {
		d := newDispatcher(2, dispatcherThroughput)
		sender := newSender()
		sender.turnWorker.Store(d.workers[0])
		recipient := newDispatchTestPID(d)

		(&ReceiveContext{self: sender}).BatchTell(recipient, new(testpb.TestSend), new(testpb.TestSend))
		require.Same(t, recipient, d.readyQueue.locals[0].popRunnext(), "the recipient is the turn worker's next actor")
		require.Zero(t, d.readyQueue.locals[0].length())
		require.Zero(t, d.readyQueue.globalLen())
		require.Equal(t, int64(2), recipient.mailbox.Len())
	})

	t.Run("Tell outside a turn", func(t *testing.T) {
		d := newDispatcher(2, dispatcherThroughput)
		recipient := newDispatchTestPID(d)

		(&ReceiveContext{self: newSender()}).Tell(recipient, new(testpb.TestSend))
		require.Zero(t, d.readyQueue.locals[0].length())
		require.Zero(t, d.readyQueue.locals[1].length())
		require.Equal(t, 1, d.readyQueue.globalLen())
	})
}

// TestReceiveContextForwardMovesTheReplyGuard verifies that a forward hands the right
// to answer an Ask to the receiver, and that at most one of the two can use it.
func TestReceiveContextForwardMovesTheReplyGuard(t *testing.T) {
	forward := func(t *testing.T, rctx *ReceiveContext) *ReceiveContext {
		d := newDispatcher(2, dispatcherThroughput)
		recipient := newDispatchTestPID(d)
		recipient.setState(runningState, true)
		rctx.ctx, rctx.self, rctx.sender, rctx.message = context.Background(), newDispatchTestPID(d), &PID{}, new(testpb.TestReply)
		rctx.Forward(recipient)

		received := dequeueContext(recipient.mailbox)
		require.NotNil(t, received)
		require.Same(t, rctx.sender, received.Sender())
		require.Same(t, rctx.message, received.Message())
		return received
	}

	t.Run("the forwarding context can no longer reply and the receiver can", func(t *testing.T) {
		from := &ReceiveContext{response: make(chan any, 1), deadline: 1}
		to := forward(t, from)

		require.True(t, from.responseClosed.Load())
		require.False(t, to.responseClosed.Load())
		require.Equal(t, from.response, to.response)
		require.Equal(t, from.deadline, to.deadline)
	})

	t.Run("a reply already sent closes the receiver too", func(t *testing.T) {
		from := &ReceiveContext{response: make(chan any, 1)}
		from.responseClosed.Store(true)
		require.True(t, forward(t, from).responseClosed.Load())
	})

	t.Run("an async request keeps its reply route", func(t *testing.T) {
		from := &ReceiveContext{requestID: "request", requestReplyTo: new(commands.AsyncReplyTo)}
		to := forward(t, from)
		require.Equal(t, "request", to.requestID)
		require.Same(t, from.requestReplyTo, to.requestReplyTo)
	})

	t.Run("a Tell has no route and its error stays behind", func(t *testing.T) {
		to := forward(t, &ReceiveContext{err: assert.AnError})
		require.Nil(t, to.response)
		require.NoError(t, to.getError())
	})
}

// TestReceiveContextForwardWaitsForRoom verifies that a forward to a full
// BoundedMailbox waits and completes once there is room.
func TestReceiveContextForwardWaitsForRoom(t *testing.T) {
	pool := newDispatcher(2, dispatcherThroughput)
	t.Cleanup(pool.signalStop)
	mailbox := newFullBoundedMailbox(t)
	recipient := newCustomMailboxTestPID(pool, mailbox)
	received := &ReceiveContext{self: newDispatchTestPID(pool), sender: &PID{}, message: new(testpb.TestSend)}

	returned := make(chan struct{})
	go func() {
		defer close(returned)
		received.Forward(recipient)
	}()

	pause.For(20 * time.Millisecond)
	require.EqualValues(t, 2, mailbox.Len(), "the forward must still be waiting")
	require.NotNil(t, dequeueContext(mailbox))
	requireReturns(t, returned)
	require.NoError(t, received.getError())
	require.EqualValues(t, 2, mailbox.Len())
}
