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
	"sync/atomic"
)

// PriorityFunc defines the priority function that will help
// determines the priority of two messages
type PriorityFunc func(msg1, msg2 any) bool

// UnboundedPriorityMailBox is an unbounded priority queue, a binary heap. A heap is
// not stable: messages the priority function ranks equally come out in no particular
// order. Use UnboundedStablePriorityMailbox when equal priorities must keep their
// arrival order.
type UnboundedPriorityMailBox struct {
	heap   priorityHeap
	lock   sync.Mutex
	length int64
}

// enforce compilation error
var _ Mailbox = (*UnboundedPriorityMailBox)(nil)

// NewUnboundedPriorityMailBox creates an instance of UnboundedPriorityMailBox
func NewUnboundedPriorityMailBox(priorityFunc PriorityFunc) *UnboundedPriorityMailBox {
	return &UnboundedPriorityMailBox{heap: priorityHeap{priorityFunc: priorityFunc}}
}

// Enqueue places the given value in the mailbox. It always returns nil.
func (q *UnboundedPriorityMailBox) Enqueue(msg Envelope) error {
	q.lock.Lock()
	q.heap.push(msg)
	q.lock.Unlock()
	atomic.AddInt64(&q.length, 1)
	return nil
}

// Dequeue returns the message of the highest priority; ok is false when the mailbox
// is empty.
func (q *UnboundedPriorityMailBox) Dequeue() (msg Envelope, ok bool) {
	// to avoid overflow
	if q.IsEmpty() {
		return Envelope{}, false
	}
	q.lock.Lock()
	msg, ok = q.heap.pop()
	q.lock.Unlock()
	atomic.AddInt64(&q.length, -1)
	return msg, ok
}

// IsEmpty returns true when the mailbox is empty
func (q *UnboundedPriorityMailBox) IsEmpty() bool {
	return q.Len() == 0
}

// Len returns mailbox length
func (q *UnboundedPriorityMailBox) Len() int64 {
	return atomic.LoadInt64(&q.length)
}

// Dispose will dispose of this queue and free any blocked threads
// in the Enqueue and/or Dequeue methods.
func (q *UnboundedPriorityMailBox) Dispose() {}
