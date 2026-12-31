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

// Mailbox defines the actor mailbox.
// Any implementation should be a thread-safe FIFO
//
// It keeps the envelopes it is given and returns each one once. An envelope belongs
// to the actor from the moment Dequeue returns it: the runtime recycles what it
// refers to, so the mailbox must not keep it or read its message afterwards.
type Mailbox interface {
	// Enqueue pushes a message into the mailbox. This returns an error
	// when the box is full. Many senders may call it at the same time.
	Enqueue(msg Envelope) error
	// Dequeue fetches the next message from the mailbox. It must not block:
	// ok is false when the mailbox is empty. Only one goroutine calls it at a
	// time.
	Dequeue() (msg Envelope, ok bool)
	// IsEmpty returns true when the mailbox is empty
	IsEmpty() bool
	// Len returns the size of the mailbox.
	//
	// The cost and the accuracy of Len are implementation defined. On
	// UnboundedMailbox, the default, it is an approximation that walks the
	// segments. The walk is longest exactly when the mailbox is saturated, so it
	// must never be polled. The metrics collector does not call it: actor.mailbox.size is
	// maintained by the actor itself.
	Len() int64
	// Dispose will dispose of this queue and free any blocked threads
	// in the Enqueue and/or Dequeue methods.
	Dispose()
}
