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
	"sync/atomic"
)

// UnboundedStablePriorityMailbox is a priority mailbox that preserves FIFO
// ordering among messages of equal priority.
//
// Producers enqueue through a lock-free intake, so Enqueue is O(1), allocation
// free, and never contends with the consumer. The single consumer drains the
// intake into a binary heap before each dequeue, assigns each drained message a
// monotonic sequence in arrival order, and uses that sequence to break ties
// between messages the priority function ranks equally. The mailbox is
// unbounded: the heap grows with the backlog.
type UnboundedStablePriorityMailbox struct {
	// intake holds the messages the consumer has not moved to heap yet.
	intake UnboundedMailbox
	heap   priorityHeap
	length int64
}

// enforce compilation error
var _ Mailbox = (*UnboundedStablePriorityMailbox)(nil)

// NewUnboundedStablePriorityMailbox creates an instance of
// UnboundedStablePriorityMailbox ordered by the given priority function.
func NewUnboundedStablePriorityMailbox(priorityFunc PriorityFunc) *UnboundedStablePriorityMailbox {
	return &UnboundedStablePriorityMailbox{
		heap: priorityHeap{priorityFunc: priorityFunc, stable: true},
	}
}

// Enqueue places the given message in the mailbox. It is lock-free, allocation
// free, and always returns nil.
func (q *UnboundedStablePriorityMailbox) Enqueue(msg Envelope) error {
	atomic.AddInt64(&q.length, 1)
	return q.intake.Enqueue(msg)
}

// Dequeue returns the highest-priority message, breaking ties by arrival
// order; ok is false when the mailbox is empty. It must be called by a single
// consumer.
func (q *UnboundedStablePriorityMailbox) Dequeue() (msg Envelope, ok bool) {
	return q.heap.take(&q.intake, &q.length)
}

// IsEmpty returns true when the mailbox is empty
func (q *UnboundedStablePriorityMailbox) IsEmpty() bool {
	return q.Len() == 0
}

// Len returns mailbox length
func (q *UnboundedStablePriorityMailbox) Len() int64 {
	return atomic.LoadInt64(&q.length)
}

// Dispose will dispose of this queue and free any blocked threads
// in the Enqueue and/or Dequeue methods.
func (q *UnboundedStablePriorityMailbox) Dispose() {}
