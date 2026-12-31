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

// spareRingCapacity is the number of objects a spareRing holds. Must be a power of
// two: the cursors index the cells with a bitmask.
const spareRingCapacity = 512

// poolSpinLimit bounds the CAS retries a ring operation performs under
// contention before falling back (heap allocation on get, GC drop on
// put). The fallback is cheap, so the pool never spins unboundedly on a
// hot ring.
const poolSpinLimit = 4

// spareCell is one slot of a spareRing. seq is the sequence
// number that tells an arriving cursor whether the cell is empty or
// full; value is the pooled object and is valid only while seq marks the
// cell full. value is written before the seq store that publishes it and
// read after the seq load that observes it, so the plain field is
// ordered by the atomic.
type spareCell[T any] struct {
	seq   atomic.Uint64
	value *T
}

// spareRing is a bounded multi-producer multi-consumer ring of spare
// objects (Vyukov's array-based MPMC queue). Per-cell sequence
// numbers make the ring ABA-safe without version-tagged pointers: a
// cursor's CAS can only claim a cell whose sequence matches the
// cursor's own position, so a stalled operation that resumes after the
// ring has wrapped fails its CAS instead of corrupting the ring.
type spareRing[T any] struct {
	// enqueuePos is the position of the next put; cells[enqueuePos&mask]
	// is where the next spare object is stored.
	enqueuePos atomic.Uint64
	_          CacheLinePadding

	// dequeuePos is the position of the next get. Padded away from
	// enqueuePos so getters and putters do not false-share a line.
	dequeuePos atomic.Uint64
	_          CacheLinePadding

	// cells is the ring storage. Length is a power of two.
	cells [spareRingCapacity]spareCell[T]
}

// init marks every cell empty. It must run before the first pop or push.
func (x *spareRing[T]) init() {
	for i := range x.cells {
		x.cells[i].seq.Store(uint64(i))
	}
}

// pop removes and returns one object, or nil when the ring is empty
// or the spin budget is exhausted under contention. Safe for concurrent
// callers.
func (x *spareRing[T]) pop() *T {
	pos := x.dequeuePos.Load()

	for range poolSpinLimit {
		cell := &x.cells[pos&(spareRingCapacity-1)]
		seq := cell.seq.Load()
		diff := int64(seq) - int64(pos+1)

		switch {
		case diff == 0:
			if x.dequeuePos.CompareAndSwap(pos, pos+1) {
				value := cell.value
				cell.value = nil
				cell.seq.Store(pos + spareRingCapacity)
				return value
			}

			pos = x.dequeuePos.Load()
		case diff < 0:
			return nil
		default:
			pos = x.dequeuePos.Load()
		}
	}

	return nil
}

// push stores value into the ring, silently dropping it when the ring is
// full or the spin budget is exhausted under contention. Safe for
// concurrent callers.
func (x *spareRing[T]) push(value *T) {
	pos := x.enqueuePos.Load()

	for range poolSpinLimit {
		cell := &x.cells[pos&(spareRingCapacity-1)]
		seq := cell.seq.Load()
		diff := int64(seq) - int64(pos)

		switch {
		case diff == 0:
			if x.enqueuePos.CompareAndSwap(pos, pos+1) {
				cell.value = value
				cell.seq.Store(pos + 1)
				return
			}

			pos = x.enqueuePos.Load()
		case diff < 0:
			return
		default:
			pos = x.enqueuePos.Load()
		}
	}
}
