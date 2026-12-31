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
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestPriorityHeap verifies the order messages leave in, that the heap keeps no
// reference to one that has left, and that taking stops filling it where it should.
func TestPriorityHeap(t *testing.T) {
	type job struct{ priority, arrival int }
	higher := func(first, second any) bool { return first.(job).priority > second.(job).priority }

	jobs := make([]job, 500)
	for i := range jobs {
		jobs[i] = job{priority: i * 7919 % 101 % 10, arrival: i}
	}

	drain := func(heap *priorityHeap) []job {
		var left []job
		for msg, ok := heap.pop(); ok; msg, ok = heap.pop() {
			left = append(left, msg.message.(job))
		}

		return left
	}

	t.Run("stable", func(t *testing.T) {
		heap := &priorityHeap{priorityFunc: higher, stable: true}
		for _, job := range jobs {
			heap.push(Envelope{message: job})
		}

		expected := slices.Clone(jobs)
		slices.SortStableFunc(expected, func(first, second job) int { return second.priority - first.priority })
		require.Equal(t, expected, drain(heap))
	})

	t.Run("not stable", func(t *testing.T) {
		heap := &priorityHeap{priorityFunc: higher}
		for _, job := range jobs {
			heap.push(Envelope{message: job})
		}

		left := drain(heap)
		require.ElementsMatch(t, jobs, left)
		require.True(t, slices.IsSortedFunc(left, func(first, second job) int { return second.priority - first.priority }))
	})

	t.Run("keeps nothing of a message that has left", func(t *testing.T) {
		heap := &priorityHeap{priorityFunc: higher}
		_, ok := heap.pop()
		require.False(t, ok)

		heap.push(Envelope{message: job{priority: 1}})
		heap.push(Envelope{message: job{priority: 2}})
		drain(heap)
		require.Equal(t, []priorityItem{{}, {}}, heap.items[:2])
	})

	t.Run("take moves no more messages than the length counts", func(t *testing.T) {
		heap := &priorityHeap{priorityFunc: higher}
		intake := NewUnboundedMailbox()
		for _, job := range jobs[:5] {
			require.NoError(t, intake.Enqueue(Envelope{message: job}))
		}

		length := int64(3)
		_, ok := heap.take(intake, &length)
		require.True(t, ok)
		require.EqualValues(t, 2, length)
		require.Len(t, heap.items, 2)
		require.EqualValues(t, 2, intake.Len())

		// a message counted but not published yet ends the move
		length = 5
		_, ok = heap.take(intake, &length)
		require.True(t, ok)
		require.EqualValues(t, 4, length)
		require.Len(t, heap.items, 3)
		require.True(t, intake.IsEmpty())
	})

	t.Run("take finds nothing", func(t *testing.T) {
		length := int64(0)
		heap := &priorityHeap{priorityFunc: higher}
		_, ok := heap.take(NewUnboundedMailbox(), &length)
		require.False(t, ok)
		require.Zero(t, length)
	})
}
