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
	"testing"

	"github.com/stretchr/testify/require"
)

// TestSpareRing verifies that a ring gives back what was put in it, in order, and
// drops what does not fit.
func TestSpareRing(t *testing.T) {
	ring := new(spareRing[int])
	ring.init()
	require.Nil(t, ring.pop())

	values := make([]int, spareRingCapacity+1)
	for i := range values {
		ring.push(&values[i])
	}

	for i := range spareRingCapacity {
		require.Same(t, &values[i], ring.pop())
	}

	require.Nil(t, ring.pop(), "the value pushed on a full ring is dropped")
}

// TestSpareRingConcurrentUse verifies that no object is ever handed out twice at the
// same time.
func TestSpareRingConcurrentUse(t *testing.T) {
	ring := new(spareRing[sync.Mutex])
	ring.init()

	var users sync.WaitGroup
	for range 4 {
		users.Go(func() {
			for range 5000 {
				spare := ring.pop()
				if spare == nil {
					spare = new(sync.Mutex)
				}

				if !spare.TryLock() {
					t.Error("the object is in use elsewhere")
					return
				}

				spare.Unlock()
				ring.push(spare)
			}
		})
	}

	users.Wait()
}
