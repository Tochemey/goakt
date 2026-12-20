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

	"github.com/tochemey/goakt/v4/internal/timer"
)

// channelPoolSize controls the bounded pool for the error channels used
// by the request paths.
const channelPoolSize = 8192

// errorCh is a channel-based bounded pool for error channels.
var errorCh = make(chan chan error, channelPoolSize)

var timers = timer.NewPool()

// askReplyChannels recycles the reply channels of actor asks. A channel is
// returned only once its ask holds the reply and has stopped its timeout
// before it fired, so a late reply or timeout can never reach the next
// borrower; a reply is written at most once per channel because forwarding
// hands the reply guard over with the channel (see
// ReceiveContext.inheritReplyRoute). That spares every steady-state Ask the
// 128 bytes of a fresh channel.
var askReplyChannels channelPool[any]

// emptyAnyCh is a pre-closed channel returned by BatchAsk for empty message slices.
var emptyAnyCh = func() chan any { ch := make(chan any); close(ch); return ch }()

// channelPool recycles the buffered capacity-1 channels on which a requester
// waits for one value: the reply of an ask, or the acknowledgment of a grain
// tell. T is the channel element type.
//
// It is a sync.Pool, as the ask timers are (see askTimers). The goroutine that
// takes a channel is the one that returns it, which is what a per-processor
// cache serves: requesters on different processors share nothing, and a lone
// requester gets back the channel it just returned. The channels used to sit
// in a ring per shard of the actor or grain asked, where every requester of
// one target met: 64 goroutines asking one actor on 64 cores were 4% slower
// than when each allocated its own channel, and 64 asking one grain a fifth
// slower than with this pool.
type channelPool[T any] struct {
	pool sync.Pool
}

// get returns a channel an earlier requester returned, or a fresh one when
// the pool has none for this processor.
func (x *channelPool[T]) get() chan T {
	if ch, ok := x.pool.Get().(chan T); ok {
		return ch
	}

	return make(chan T, 1)
}

// put drains ch and returns it to the pool. A caller must not return a
// channel that a late write could still reach: the next requester to take it
// would read a value meant for another request.
func (x *channelPool[T]) put(ch chan T) {
	drainChannel(ch)
	x.pool.Put(ch)
}

// getResponseChannel returns a buffered (capacity 1) reply channel for one
// synchronous actor request.
func getResponseChannel() chan any {
	return askReplyChannels.get()
}

// putResponseChannel returns ch to the pool. Only an Ask that has its reply
// in hand and has stopped its timeout before it fired may return a channel
// (see PID.Ask): a channel a late reply or a late timeout could still reach
// is abandoned to the garbage collector instead, so no borrower ever reads a
// value meant for another request.
func putResponseChannel(ch chan any) {
	askReplyChannels.put(ch)
}

// getErrorChannel returns a buffered (capacity 1) error channel from
// the pool, allocating a fresh one on miss. Used by request paths that
// pipe an asynchronous error back to the caller.
func getErrorChannel() chan error {
	select {
	case ch := <-errorCh:
		return ch
	default:
		return make(chan error, 1)
	}
}

// putErrorChannel returns ch to the pool after draining any stale
// error. A full pool drops the excess for GC.
func putErrorChannel(ch chan error) {
	drainErrorChannel(ch)
	select {
	case errorCh <- ch:
	default:
	}
}

// drainErrorChannel non-blockingly empties ch so it can be returned to
// a pool in a clean state.
func drainErrorChannel(ch chan error) {
	drainChannel(ch)
}

// drainChannel non-blockingly empties ch, whatever its element type, so
// it can be returned to a pool in a clean state.
func drainChannel[T any](ch chan T) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}
