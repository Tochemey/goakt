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

	"github.com/stretchr/testify/require"

	inet "github.com/tochemey/goakt/v4/internal/net"
)

// TestEnvelope verifies that an envelope shows the message it carries, and that
// opening it gives the handler's context all that came with the message.
func TestEnvelope(t *testing.T) {
	self, sender := &PID{}, &PID{}

	t.Run("a Tell is detached from the cancellation of its context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.WithValue(context.Background(), mailboxTestCtxKey{}, "v"))
		msg := newTellEnvelope(ctx, sender, "tell")
		cancel()

		received := new(ReceiveContext)
		received.open(msg, self)
		require.Equal(t, "tell", msg.Message())
		require.False(t, msg.isRemote())
		require.Equal(t, "tell", received.Message())
		require.Same(t, sender, received.Sender())
		require.Same(t, self, received.Self())
		require.NoError(t, received.Context().Err())
		require.Equal(t, "v", received.Context().Value(mailboxTestCtxKey{}))
	})

	t.Run("a Tell sent with context.Background is not wrapped", func(t *testing.T) {
		msg := newTellEnvelope(context.Background(), sender, "tell")
		require.Equal(t, Envelope{message: "tell", sender: sender}, msg)

		// the previous message this context served had a context of its own
		received := &ReceiveContext{ctx: context.WithValue(context.Background(), mailboxTestCtxKey{}, "v")}
		received.open(msg, self)
		require.Equal(t, context.Background(), received.Context())
	})

	t.Run("only a context other than context.Background allocates", func(t *testing.T) {
		var msg Envelope
		require.Zero(t, testing.AllocsPerRun(1000, func() {
			msg = newTellEnvelope(context.Background(), sender, "tell")
		}))
		require.Nil(t, msg.ctx)

		ctx := context.WithValue(context.Background(), mailboxTestCtxKey{}, "v")
		require.EqualValues(t, 1, testing.AllocsPerRun(1000, func() {
			msg = newTellEnvelope(ctx, sender, "tell")
		}))
		require.Equal(t, ctx, msg.context())
	})

	t.Run("an Ask brings its channel and deadline", func(t *testing.T) {
		msg, response := newAskEnvelope(context.Background(), sender, "ask", 7)
		require.Equal(t, "ask", msg.Message())
		require.False(t, msg.isRemote())

		// the previous Ask this context served was answered
		received := new(ReceiveContext)
		received.responseClosed.Store(true)
		received.open(msg, self)
		require.Equal(t, "ask", received.Message())
		require.EqualValues(t, 7, received.deadline)

		received.Response("answer")
		require.Equal(t, "answer", <-response)
	})

	t.Run("a remote message brings its credit", func(t *testing.T) {
		hold := new(inet.CreditShare)
		msg := newTellEnvelope(context.Background(), sender, "remote").fromRemote(hold)
		require.Equal(t, "remote", msg.Message())
		require.True(t, msg.isRemote())

		received := new(ReceiveContext)
		received.open(msg, self)
		require.Equal(t, "remote", received.Message())
		require.Same(t, hold, received.remoteHold)
	})

	t.Run("a remote Ask keeps its reply route", func(t *testing.T) {
		msg, response := newAskEnvelope(context.Background(), sender, "ask", 7)
		msg = msg.fromRemote(nil)
		require.True(t, msg.isRemote())
		require.Equal(t, "ask", msg.Message())

		received := new(ReceiveContext)
		received.open(msg, self)
		require.Equal(t, response, received.response)
		require.EqualValues(t, 7, received.deadline)
	})

	t.Run("discarding a Tell releases nothing", func(t *testing.T) {
		msg := newTellEnvelope(context.Background(), sender, "tell")
		msg.discard()
		require.Equal(t, "tell", msg.Message())
	})
}
