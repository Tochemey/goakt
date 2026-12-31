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
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tochemey/goakt/v4/test/data/testpb"
)

func TestUnboundedStablePriorityMailbox(t *testing.T) {
	t.Run("With priority ordering", func(t *testing.T) {
		mailbox := NewUnboundedStablePriorityMailbox(highestPriority)
		require.NoError(t, enqueueContext(mailbox, &ReceiveContext{message: testpb.TestMessage_builder{Priority: 1}.Build()}))
		require.NoError(t, enqueueContext(mailbox, &ReceiveContext{message: testpb.TestMessage_builder{Priority: 5}.Build()}))
		require.NoError(t, enqueueContext(mailbox, &ReceiveContext{message: testpb.TestMessage_builder{Priority: 2}.Build()}))
		require.EqualValues(t, 3, mailbox.Len())

		require.EqualValues(t, 5, dequeueContext(mailbox).Message().(*testpb.TestMessage).GetPriority())
		require.EqualValues(t, 2, dequeueContext(mailbox).Message().(*testpb.TestMessage).GetPriority())
		require.EqualValues(t, 1, dequeueContext(mailbox).Message().(*testpb.TestMessage).GetPriority())
		require.True(t, mailbox.IsEmpty())
	})

	t.Run("With FIFO ordering among equal priorities", func(t *testing.T) {
		mailbox := NewUnboundedStablePriorityMailbox(highestPriority)

		low1 := &ReceiveContext{message: testpb.TestMessage_builder{Priority: 1}.Build()}
		low2 := &ReceiveContext{message: testpb.TestMessage_builder{Priority: 1}.Build()}
		low3 := &ReceiveContext{message: testpb.TestMessage_builder{Priority: 1}.Build()}
		high1 := &ReceiveContext{message: testpb.TestMessage_builder{Priority: 5}.Build()}
		high2 := &ReceiveContext{message: testpb.TestMessage_builder{Priority: 5}.Build()}

		require.NoError(t, enqueueContext(mailbox, low1))
		require.NoError(t, enqueueContext(mailbox, low2))
		require.NoError(t, enqueueContext(mailbox, high1))
		require.NoError(t, enqueueContext(mailbox, low3))
		require.NoError(t, enqueueContext(mailbox, high2))

		// higher priority first, arrival order preserved within each priority
		require.Same(t, high1.message, dequeueContext(mailbox).Message())
		require.Same(t, high2.message, dequeueContext(mailbox).Message())
		require.Same(t, low1.message, dequeueContext(mailbox).Message())
		require.Same(t, low2.message, dequeueContext(mailbox).Message())
		require.Same(t, low3.message, dequeueContext(mailbox).Message())
		require.True(t, mailbox.IsEmpty())
	})

	t.Run("With empty mailbox returning nil", func(t *testing.T) {
		mailbox := NewUnboundedStablePriorityMailbox(highestPriority)
		require.Nil(t, dequeueContext(mailbox))
		require.Zero(t, mailbox.Len())
		mailbox.Dispose()
	})

	t.Run("With concurrent producers losing no message", func(t *testing.T) {
		mailbox := NewUnboundedStablePriorityMailbox(highestPriority)
		const (
			producers   = 8
			perProducer = 1000
		)

		var wg sync.WaitGroup
		wg.Add(producers)
		for range producers {
			go func() {
				defer wg.Done()
				for range perProducer {
					require.NoError(t, enqueueContext(mailbox, &ReceiveContext{message: testpb.TestMessage_builder{Priority: 1}.Build()}))
				}
			}()
		}
		wg.Wait()

		require.EqualValues(t, producers*perProducer, mailbox.Len())

		count := 0
		for dequeueContext(mailbox) != nil {
			count++
		}

		require.Equal(t, producers*perProducer, count)
		require.True(t, mailbox.IsEmpty())
	})
}

func BenchmarkUnboundedStablePriorityMailbox(b *testing.B) {
	benchmarkMailboxThroughput(b, NewUnboundedStablePriorityMailbox(highestPriority))
}
