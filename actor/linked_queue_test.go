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
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestLinkedQueue verifies that the messages come back in order, that a node keeps
// no reference to the message it held, and that it serves again.
func TestLinkedQueue(t *testing.T) {
	queue := newLinkedQueue()
	require.True(t, queue.IsEmpty())

	_, ok := queue.Dequeue()
	require.False(t, ok)

	first, second := Envelope{message: "first", sender: &PID{}}, Envelope{message: "second"}
	queue.Enqueue(first)
	queue.Enqueue(second)
	require.False(t, queue.IsEmpty())

	for _, expected := range []Envelope{first, second} {
		msg, ok := queue.Dequeue()
		require.True(t, ok)
		require.Equal(t, expected, msg)
	}

	require.True(t, queue.IsEmpty())

	node := queue.nodes.pop()
	require.NotNil(t, node, "a node goes back once its message has left")
	require.Equal(t, Envelope{}, node.envelope)
	queue.nodes.push(node)

	require.Zero(t, testing.AllocsPerRun(1000, func() {
		queue.Enqueue(first)
		_, _ = queue.Dequeue()
	}))
}

// TestLinkedQueueProducers verifies that a consumer racing with several producers
// receives every message, each producer's in the order it sent them.
func TestLinkedQueueProducers(t *testing.T) {
	const producers, perProducer = 4, 1000
	type numbered struct{ producer, number int }

	queue := newLinkedQueue()
	var producing sync.WaitGroup
	for producer := range producers {
		producing.Go(func() {
			for number := range perProducer {
				queue.Enqueue(Envelope{message: numbered{producer, number}})
			}
		})
	}

	var next [producers]int
	for range producers * perProducer {
		msg, ok := queue.Dequeue()
		for ; !ok; msg, ok = queue.Dequeue() {
			runtime.Gosched()
		}

		received := msg.message.(numbered)
		require.Equal(t, next[received.producer], received.number)
		next[received.producer]++
	}

	producing.Wait()
	require.True(t, queue.IsEmpty())
}
