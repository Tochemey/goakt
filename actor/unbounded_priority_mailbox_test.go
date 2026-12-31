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
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tochemey/goakt/v4/test/data/testpb"
)

func TestUnboundedPriorityMailBox(t *testing.T) {
	t.Run("With highest priority mailbox", func(t *testing.T) {
		priorityFunc := func(msg1, msg2 any) bool {
			p1, ok := msg1.(*testpb.TestMessage)
			require.True(t, ok)
			p2, ok := msg2.(*testpb.TestMessage)
			require.True(t, ok)
			return p1.GetPriority() > p2.GetPriority()
		}

		// create an instance of the mailbox
		mailbox := NewUnboundedPriorityMailBox(priorityFunc)
		msg1 := &ReceiveContext{message: testpb.TestMessage_builder{Priority: 1}.Build()}
		msg2 := &ReceiveContext{message: testpb.TestMessage_builder{Priority: 5}.Build()}
		msg3 := &ReceiveContext{message: testpb.TestMessage_builder{Priority: 2}.Build()}

		require.NoError(t, enqueueContext(mailbox, msg1))
		require.NoError(t, enqueueContext(mailbox, msg2))
		require.NoError(t, enqueueContext(mailbox, msg3))

		// let us start dequeuing the mailbox
		actual := dequeueContext(mailbox)
		msg, ok := actual.Message().(*testpb.TestMessage)
		require.True(t, ok)
		require.EqualValues(t, 5, msg.GetPriority())
		require.EqualValues(t, 2, mailbox.Len())

		actual = dequeueContext(mailbox)
		msg, ok = actual.Message().(*testpb.TestMessage)
		require.True(t, ok)
		require.EqualValues(t, 2, msg.GetPriority())
		require.EqualValues(t, 1, mailbox.Len())

		actual = dequeueContext(mailbox)
		msg, ok = actual.Message().(*testpb.TestMessage)
		require.True(t, ok)
		require.EqualValues(t, 1, msg.GetPriority())
		require.True(t, mailbox.IsEmpty())
		mailbox.Dispose()
	})
	t.Run("With lowest priority mailbox", func(t *testing.T) {
		priorityFunc := func(msg1, msg2 any) bool {
			p1, ok := msg1.(*testpb.TestMessage)
			require.True(t, ok)
			p2, ok := msg2.(*testpb.TestMessage)
			require.True(t, ok)
			return p1.GetPriority() <= p2.GetPriority()
		}

		// create an instance of the mailbox
		mailbox := NewUnboundedPriorityMailBox(priorityFunc)
		msg1 := &ReceiveContext{message: testpb.TestMessage_builder{Priority: 1}.Build()}
		msg2 := &ReceiveContext{message: testpb.TestMessage_builder{Priority: 5}.Build()}
		msg3 := &ReceiveContext{message: testpb.TestMessage_builder{Priority: 2}.Build()}

		require.NoError(t, enqueueContext(mailbox, msg1))
		require.NoError(t, enqueueContext(mailbox, msg2))
		require.NoError(t, enqueueContext(mailbox, msg3))

		// let us start dequeuing the mailbox
		actual := dequeueContext(mailbox)
		msg, ok := actual.Message().(*testpb.TestMessage)
		require.True(t, ok)
		require.EqualValues(t, 1, msg.GetPriority())
		require.EqualValues(t, 2, mailbox.Len())

		actual = dequeueContext(mailbox)
		msg, ok = actual.Message().(*testpb.TestMessage)
		require.True(t, ok)
		require.EqualValues(t, 2, msg.GetPriority())
		require.EqualValues(t, 1, mailbox.Len())

		actual = dequeueContext(mailbox)
		msg, ok = actual.Message().(*testpb.TestMessage)
		require.True(t, ok)
		require.EqualValues(t, 5, msg.GetPriority())
		require.True(t, mailbox.IsEmpty())
	})
	t.Run("With dequeue when queue is empty", func(t *testing.T) {
		priorityFunc := func(msg1, msg2 any) bool {
			p1, ok := msg1.(*testpb.TestMessage)
			require.True(t, ok)
			p2, ok := msg2.(*testpb.TestMessage)
			require.True(t, ok)
			return p1.GetPriority() <= p2.GetPriority()
		}

		// create an instance of the mailbox
		mailbox := NewUnboundedPriorityMailBox(priorityFunc)
		msg1 := &ReceiveContext{message: testpb.TestMessage_builder{Priority: 1}.Build()}
		msg2 := &ReceiveContext{message: testpb.TestMessage_builder{Priority: 5}.Build()}
		msg3 := &ReceiveContext{message: testpb.TestMessage_builder{Priority: 2}.Build()}

		require.NoError(t, enqueueContext(mailbox, msg1))
		require.NoError(t, enqueueContext(mailbox, msg2))
		require.NoError(t, enqueueContext(mailbox, msg3))

		actual := dequeueContext(mailbox)
		require.NotNil(t, actual)
		actual = dequeueContext(mailbox)
		require.NotNil(t, actual)
		actual = dequeueContext(mailbox)
		require.NotNil(t, actual)
		require.True(t, mailbox.IsEmpty())
		actual = dequeueContext(mailbox)
		require.Nil(t, actual)
	})
}
