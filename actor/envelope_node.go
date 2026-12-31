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
	"unsafe"
)

// envelopeNodeRings holds the nodes no linkedQueue is using. The goroutine that takes
// a node and the one that gives it back differ for nearly every message, and a
// sync.Pool then moves the node from one processor to the other each time. The rings
// are made with the first linkedQueue, because most programs never use one.
var envelopeNodeRings = sync.OnceValue(func() []spareRing[envelopeNode] {
	rings := make([]spareRing[envelopeNode], contextShardCount)
	for i := range rings {
		rings[i].init()
	}

	return rings
})

// envelopeNodeRingCounter spreads the queues over the rings.
var envelopeNodeRingCounter atomic.Uint32

// envelopeNode holds one message of a linkedQueue.
type envelopeNode struct {
	// next links the node to the one behind it. It is accessed atomically.
	next unsafe.Pointer // *envelopeNode
	// envelope is the message.
	envelope Envelope
	// home is the ring the node goes back to. The consumer finds it here and not in
	// the queue, where it would share a cache line with what producers write.
	home *spareRing[envelopeNode]
}

// nextEnvelopeNodeRing returns the ring a new linkedQueue takes its nodes from.
func nextEnvelopeNodeRing() *spareRing[envelopeNode] {
	rings := envelopeNodeRings()
	return &rings[envelopeNodeRingCounter.Add(1)%uint32(len(rings))]
}
