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
	"errors"
	"sync"
	"sync/atomic"

	gerrors "github.com/tochemey/goakt/v4/errors"
)

// stashState holds the messages an actor has set aside.
type stashState struct {
	box    *linkedQueue
	locker sync.Mutex
	// size is the number of messages in box, for StashSize, which runs on any
	// goroutine.
	size atomic.Int64
}

// push adds msg to the stash. It counts the message first, so that a pop on another
// goroutine never makes the size negative.
func (x *stashState) push(msg Envelope) {
	x.size.Add(1)
	x.box.Enqueue(msg)
}

// pop removes and returns the oldest stashed message; ok is false when there is
// none.
func (x *stashState) pop() (msg Envelope, ok bool) {
	if msg, ok = x.box.Dequeue(); ok {
		x.size.Add(-1)
	}

	return msg, ok
}

// stash adds the current message to the stash buffer.
func (pid *PID) stash(ctx *ReceiveContext) error {
	state := pid.stashState.Load()
	if state == nil || state.box == nil {
		return gerrors.ErrStashBufferNotSet
	}

	state.push(envelopeOf(ctx.ctx, ctx))
	return nil
}

// unstash pops the oldest stashed message and re-enters it into the
// main mailbox.
func (pid *PID) unstash() error {
	state := pid.stashState.Load()
	if state == nil || state.box == nil {
		return gerrors.ErrStashBufferNotSet
	}

	state.locker.Lock()
	msg, ok := state.pop()
	state.locker.Unlock()

	if !ok {
		return errors.New("stash buffer may be closed")
	}

	pid.doReceive(msg)
	return nil
}

// unstashAll re-enters every stashed message into the main mailbox, oldest
// first. Re-entering goes through doReceive, so the messages are appended
// behind whatever the mailbox already holds.
func (pid *PID) unstashAll() error {
	state := pid.stashState.Load()
	if state == nil || state.box == nil {
		return gerrors.ErrStashBufferNotSet
	}

	state.locker.Lock()
	for !state.box.IsEmpty() {
		if msg, ok := state.pop(); ok {
			pid.doReceive(msg)
		}
	}
	state.locker.Unlock()
	return nil
}

// replayStash moves every stashed message into the mailbox, oldest first,
// without scheduling a turn. A restart calls it between the stop of the old
// incarnation and the init of the new one: no worker holds the actor and no
// turn can run, so nothing stashes again mid-replay and the messages keep
// their order, ahead of anything sent to the new incarnation. Going through
// the mailbox directly rather than doReceive leaves the scheduling to
// firePostStart, once PostStart is armed. A message the mailbox refuses is
// dead-lettered, as doReceive does.
func (pid *PID) replayStash() {
	state := pid.stashState.Load()
	if state == nil || state.box == nil {
		return
	}

	state.locker.Lock()
	defer state.locker.Unlock()

	for msg, ok := state.pop(); ok; msg, ok = state.pop() {
		if err := pid.mailbox.Enqueue(msg); err != nil {
			pid.getLogger().Warn(err)
			pid.refuse(msg, err)
			continue
		}

		if pid.metricsEnabled {
			pid.mailboxEnqueued.Add(1)
		}
	}
}

// abandonStash drops every stashed message. A terminal stop calls it so the
// messages a dead incarnation set aside do not reach an actor restarted
// later under the same name. The buffer stays usable: Stash works again once
// the actor runs. Nothing is dead-lettered, as nothing is for the messages a
// terminal stop leaves in the mailbox.
func (pid *PID) abandonStash() {
	state := pid.stashState.Load()
	if state == nil || state.box == nil {
		return
	}

	state.locker.Lock()
	defer state.locker.Unlock()

	for msg, ok := state.pop(); ok; msg, ok = state.pop() {
		msg.discard()
	}
}
