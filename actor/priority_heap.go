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

import "sync/atomic"

// priorityItem is a message in a priorityHeap with its place in the order the
// messages arrived in.
type priorityItem struct {
	envelope Envelope
	sequence uint64
}

// priorityHeap is the binary heap behind the priority mailboxes. It is ordered by
// priorityFunc and, when stable, by order of arrival between messages of equal
// priority.
//
// It holds the messages themselves and sifts a typed slice, not through
// container/heap, which would box every message into an interface. A push therefore
// allocates only when the slice has to grow.
type priorityHeap struct {
	items        []priorityItem
	priorityFunc PriorityFunc
	// stable makes messages of equal priority leave in the order they arrived.
	stable bool
	// sequence is the number the next message gets.
	sequence uint64
}

// push adds msg to the heap.
func (x *priorityHeap) push(msg Envelope) {
	item := priorityItem{envelope: msg, sequence: x.sequence}
	x.sequence++
	x.items = append(x.items, item)
	x.up(&item)
}

// pop removes the message of the highest priority and returns it. ok is false when
// the heap is empty.
func (x *priorityHeap) pop() (msg Envelope, ok bool) {
	last := len(x.items) - 1
	if last < 0 {
		return Envelope{}, false
	}

	msg = x.items[0].envelope
	item := x.items[last]
	// a message that has left must be collectable
	x.items[last] = priorityItem{}
	x.items = x.items[:last]
	if last > 0 {
		x.down(&item)
	}

	return msg, true
}

// take is the Dequeue of a mailbox whose senders put their messages in intake. It
// moves those waiting there to the heap, in the order they arrived, and removes the
// message of the highest priority. ok is false when there is none.
//
// length is the number of messages in the two together. It bounds the work, so that
// producers that keep sending cannot hold the consumer here.
func (x *priorityHeap) take(intake *UnboundedMailbox, length *int64) (msg Envelope, ok bool) {
	for range atomic.LoadInt64(length) - int64(len(x.items)) {
		waiting, published := intake.Dequeue()
		if !published {
			break
		}

		x.push(waiting)
	}

	if msg, ok = x.pop(); ok {
		atomic.AddInt64(length, -1)
	}

	return msg, ok
}

// less reports whether first leaves before second.
func (x *priorityHeap) less(first, second *priorityItem) bool {
	if x.priorityFunc(first.envelope.Message(), second.envelope.Message()) {
		return true
	}

	if !x.stable || x.priorityFunc(second.envelope.Message(), first.envelope.Message()) {
		return false
	}

	return first.sequence < second.sequence
}

// up places item, for which the last slot is free, below the first message on the
// way to the root that leaves before it. Those it passes move down one level each,
// which writes half as much as swapping item with every one of them.
func (x *priorityHeap) up(item *priorityItem) {
	index := len(x.items) - 1
	for index > 0 {
		parent := (index - 1) / 2
		if !x.less(item, &x.items[parent]) {
			break
		}

		x.items[index] = x.items[parent]
		index = parent
	}

	x.items[index] = *item
}

// down places item, for which the root is free, above the first messages on the way
// down that it leaves before. Those it passes move up one level each.
func (x *priorityHeap) down(item *priorityItem) {
	index := 0
	for {
		child := 2*index + 1
		if child >= len(x.items) {
			break
		}

		if right := child + 1; right < len(x.items) && x.less(&x.items[right], &x.items[child]) {
			child = right
		}

		if !x.less(&x.items[child], item) {
			break
		}

		x.items[index] = x.items[child]
		index = child
	}

	x.items[index] = *item
}
