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
	"sync/atomic"
)

// contextShardCapacity is the number of spares one shard of a sharded pool holds
// (see contextShardCount). It bounds the memory the pool keeps, not throughput: an
// empty shard falls back to an allocation and a full one drops the object.
const contextShardCapacity = spareRingCapacity

// contextShardCount is the number of shards of grainContextPool and of
// envelopeNodeRings. It is at least twice GOMAXPROCS, floored at 8, capped at 128
// and a power of two for bitmask indexing, so that concurrently active actors
// spread over the shards instead of contending on one.
var contextShardCount = func() uint32 {
	n := uint32(8)

	for n < uint32(2*runtime.GOMAXPROCS(0)) && n < 128 {
		n <<= 1
	}

	return n
}()

// contextPool recycles the contexts of control messages and of PostStart, which
// wait in the PID as a ReceiveContext. A user message does not use it: it waits in
// the mailbox as an Envelope, and its turn fills worker.turnContext.
//
// It is not a sync.Pool: a spawn takes the context on one processor and the actor's
// first turn returns it on another, which made a spawn 3% slower with one.
var contextPool = func() *spareRing[ReceiveContext] {
	ring := new(spareRing[ReceiveContext])
	ring.init()
	return ring
}()

// getContext returns an empty ReceiveContext, from the pool when it has one.
func getContext() *ReceiveContext {
	if ctx := contextPool.pop(); ctx != nil {
		return ctx
	}

	return new(ReceiveContext)
}

// recycleContext clears ctx and returns it to the pool. The next link is cleared so
// that the system queue can link it again. The caller must not use ctx afterwards.
func recycleContext(ctx *ReceiveContext) {
	ctx.reset()
	atomic.StorePointer(&ctx.next, nil)
	contextPool.push(ctx)
}
