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
	"github.com/stretchr/testify/require"

	"github.com/tochemey/goakt/v4/errors"
	dynaport "github.com/tochemey/goakt/v4/internal/net"
	"github.com/tochemey/goakt/v4/internal/pause"
	"github.com/tochemey/goakt/v4/log"
	"github.com/tochemey/goakt/v4/remote"
	"github.com/tochemey/goakt/v4/test/data/testpb"
)

func TestStash(t *testing.T) {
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

		// create the actor pathx
		actor := &MockStashingActor{}
		pid, err := actorSystem.Spawn(ctx, "Stash", actor, WithStashing())
		require.NoError(t, err)
		require.NotNil(t, pid)

		// wait for the actor to properly start
		pause.For(time.Second)

		// send a stash message to the actor
		err = Tell(ctx, pid, new(testpb.TestStash))
		require.NoError(t, err)

		// add some pause here due to async calls
		pause.For(time.Second)
		require.EqualValues(t, 1, pid.StashSize())

		// at this stage any message sent to the actor is stashed
		for range 5 {
			assert.NoError(t, Tell(ctx, pid, new(testpb.TestSend)))
		}

		// add some pause here due to async calls
		pause.For(time.Second)

		// when we assert the actor received count it will only show 1
		require.EqualValues(t, 1, pid.StashSize())

		// send another stash
		require.NoError(t, Tell(ctx, pid, new(testpb.TestLogin)))
		// add some pause here due to async calls
		pause.For(time.Second)
		require.EqualValues(t, 2, pid.StashSize())

		// add some pause here due to async calls
		pause.For(time.Second)
		assert.NoError(t, Tell(ctx, pid, new(testpb.TestUnstash)))

		// add some pause here due to async calls
		pause.For(time.Second)
		require.EqualValues(t, 1, pid.StashSize())

		// add some pause here due to async calls
		pause.For(time.Second)
		require.NoError(t, Tell(ctx, pid, new(testpb.TestUnstashAll)))

		// add some pause here due to async calls
		pause.For(time.Second)

		require.Zero(t, pid.StashSize())

		// stop the actor
		err = Tell(ctx, pid, new(testpb.TestBye))
		require.NoError(t, err)

		pause.For(time.Second)
		require.False(t, pid.IsRunning())
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With stash failure", func(t *testing.T) {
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
		actor := &MockStashingActor{}
		pid, err := actorSystem.Spawn(ctx, "Stash", actor)
		require.NoError(t, err)
		require.NotNil(t, pid)

		// wait for the actor to properly start
		pause.For(5 * time.Millisecond)

		err = pid.stash(new(ReceiveContext))
		assert.Error(t, err)
		assert.EqualError(t, err, errors.ErrStashBufferNotSet.Error())

		err = pid.Shutdown(ctx)
		assert.NoError(t, err)
		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With unstash when stash not set", func(t *testing.T) {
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
		actor := &MockStashingActor{}
		pid, err := actorSystem.Spawn(ctx, "Stash", actor)
		require.NoError(t, err)
		require.NotNil(t, pid)

		// wait for the actor to properly start
		pause.For(5 * time.Millisecond)

		err = pid.unstash()
		assert.Error(t, err)
		assert.EqualError(t, err, errors.ErrStashBufferNotSet.Error())

		err = pid.unstashAll()
		assert.Error(t, err)
		assert.EqualError(t, err, errors.ErrStashBufferNotSet.Error())

		err = pid.Shutdown(ctx)
		assert.NoError(t, err)
		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With unstash when there is no stashed message", func(t *testing.T) {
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
		actor := &MockStashingActor{}
		pid, err := actorSystem.Spawn(ctx, "Stash", actor, WithStashing())
		require.NoError(t, err)
		require.NotNil(t, pid)

		// wait for the actor to properly start
		pause.For(time.Second)

		// send a stash message to the actor
		err = Tell(ctx, pid, new(testpb.TestStash))
		require.NoError(t, err)

		// add some pause here due to async calls
		pause.For(time.Second)
		require.EqualValues(t, 1, pid.StashSize())

		// at this stage any message sent to the actor is stashed
		for range 5 {
			assert.NoError(t, Tell(ctx, pid, new(testpb.TestSend)))
		}

		// add some pause here due to async calls
		pause.For(time.Second)

		// when we assert the actor received count it will only show 1
		require.EqualValues(t, 1, pid.StashSize())

		// send another stash
		require.NoError(t, Tell(ctx, pid, new(testpb.TestLogin)))
		// add some pause here due to async calls
		pause.For(time.Second)
		require.EqualValues(t, 2, pid.StashSize())

		// add some pause here due to async calls
		pause.For(time.Second)
		assert.NoError(t, Tell(ctx, pid, new(testpb.TestUnstash)))

		// add some pause here due to async calls
		pause.For(time.Second)
		require.EqualValues(t, 1, pid.StashSize())

		// add some pause here due to async calls
		pause.For(time.Second)
		assert.NoError(t, Tell(ctx, pid, new(testpb.TestUnstashAll)))

		// add some pause here due to async calls
		pause.For(time.Second)

		require.Zero(t, pid.StashSize())

		err = pid.unstash()
		assert.Error(t, err)
		assert.EqualError(t, err, "stash buffer may be closed")

		err = pid.Shutdown(ctx)
		assert.NoError(t, err)
		pause.For(time.Second)
		assert.NoError(t, actorSystem.Stop(ctx))
	})
	t.Run("With stashed Ask replies under concurrent load", func(t *testing.T) {
		assertConcurrentStashedAsks(t, "StashAsk", &MockStashAskActor{})
	})
	t.Run("With UnstashAll Ask replies under concurrent load", func(t *testing.T) {
		assertConcurrentStashedAsks(t, "StashAskAll", &MockStashAskAllActor{})
	})
}

// TestStashMovesTheReplyGuard verifies that stashing an Ask hands the right to answer
// it to the stashed message. The asker's channel serves another Ask once the reply is
// in hand, so a second reply would answer that one.
func TestStashMovesTheReplyGuard(t *testing.T) {
	stash := func(t *testing.T, rctx *ReceiveContext) *ReceiveContext {
		pid := newDispatchTestPID(newDispatcher(1, dispatcherThroughput))
		withStash()(pid)
		rctx.ctx, rctx.self, rctx.message = context.Background(), pid, new(testpb.TestReply)
		rctx.Stash()
		require.NoError(t, rctx.getError())

		msg, ok := pid.stashState.Load().pop()
		require.True(t, ok)
		stashed := new(ReceiveContext)
		stashed.open(msg, pid)
		return stashed
	}

	t.Run("only the stashed message can reply", func(t *testing.T) {
		current := &ReceiveContext{response: make(chan any, 1)}
		stashed := stash(t, current)

		current.Response("early")
		require.Empty(t, current.response)

		stashed.Response("late")
		require.Equal(t, "late", <-current.response)
	})

	t.Run("a reply already sent leaves none to the stashed message", func(t *testing.T) {
		current := &ReceiveContext{response: make(chan any, 1)}
		current.Response("first")
		stashed := stash(t, current)
		require.Equal(t, "first", <-current.response)

		stashed.Response("second")
		require.Empty(t, current.response)
	})

	t.Run("without a stash buffer the handler keeps the right to reply", func(t *testing.T) {
		current := &ReceiveContext{self: &PID{}, response: make(chan any, 1)}
		current.Stash()
		require.ErrorIs(t, current.getError(), errors.ErrStashBufferNotSet)

		current.Response("reply")
		require.Equal(t, "reply", <-current.response)
	})

	t.Run("an Ask gets the reply given after the unstash", func(t *testing.T) {
		ctx := context.Background()
		system, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
		require.NoError(t, err)
		require.NoError(t, system.Start(ctx))
		t.Cleanup(func() { require.NoError(t, system.Stop(ctx)) })

		unstashed := false
		pid, err := system.Spawn(ctx, "stasher", &MockReentrancyActor{receive: func(rctx *ReceiveContext) {
			switch rctx.Message().(type) {
			case *testpb.TestReply:
				if unstashed {
					rctx.Response("late")
					return
				}

				rctx.Stash()
				rctx.Response("early")
				rctx.Tell(rctx.Self(), new(testpb.TestUnstash))
			case *testpb.TestUnstash:
				unstashed = true
				rctx.Unstash()
			}
		}}, WithStashing())
		require.NoError(t, err)

		reply, err := Ask(ctx, pid, new(testpb.TestReply), 10*time.Second)
		require.NoError(t, err)
		require.Equal(t, "late", reply)
	})
}
