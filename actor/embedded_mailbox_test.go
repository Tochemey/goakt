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
	"context"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/tochemey/goakt/v4/internal/pause"
	"github.com/tochemey/goakt/v4/log"
	"github.com/tochemey/goakt/v4/test/data/testpb"
)

// TestEmbeddedMailboxFIFOOrder verifies that messages come out in the order they
// were enqueued, across more than one segment, and that each dequeue returns
// the very context that was put in.
func TestEmbeddedMailboxFIFOOrder(t *testing.T) {
	mailbox := newEmbeddedMailbox()
	require.True(t, mailbox.IsEmpty())

	const count = 2*mailboxSegmentSlots + 5
	in := make([]*ReceiveContext, count)
	for i := range count {
		in[i] = embeddedMailboxMessage(i)
		require.NoError(t, mailbox.Enqueue(in[i]))
	}

	require.False(t, mailbox.IsEmpty())
	require.Equal(t, int64(count), mailbox.Len())

	for i := range count {
		out := mailbox.Dequeue()
		require.Same(t, in[i], out)
		require.Equal(t, i, out.Message())
	}

	require.Nil(t, mailbox.Dequeue())
	require.True(t, mailbox.IsEmpty())
	require.Zero(t, mailbox.Len())
	mailbox.Dispose()
}

// TestEmbeddedMailboxValuesAndContextsKeepOrder verifies that messages stored as
// values and messages enqueued in a context share one queue: they come out in
// the order they went in, a value message in the actor's turn context and an
// enqueued one in its own context.
func TestEmbeddedMailboxValuesAndContextsKeepOrder(t *testing.T) {
	mailbox := newEmbeddedMailbox()
	self := (*PID)(mailbox)
	sender := &PID{}
	ctx := context.WithValue(context.Background(), mailboxTestCtxKey{}, "v")

	enqueued := embeddedMailboxMessage("enqueued")
	mailbox.put(ctx, sender, "first")
	require.NoError(t, mailbox.Enqueue(enqueued))
	mailbox.put(context.Background(), nil, "third")

	first := mailbox.Dequeue()
	require.Same(t, &mailbox.embedded.context, first)
	require.Equal(t, "first", first.Message())
	require.Same(t, sender, first.Sender())
	require.Same(t, self, first.Self())
	require.Equal(t, "v", first.Context().Value(mailboxTestCtxKey{}))

	require.Same(t, enqueued, mailbox.Dequeue())

	third := mailbox.Dequeue()
	require.Same(t, &mailbox.embedded.context, third)
	require.Equal(t, "third", third.Message())
	require.Nil(t, third.sender)
	require.Same(t, self, third.Self())

	require.Nil(t, mailbox.Dequeue())
}

// TestEmbeddedMailboxRecyclesHeldContext verifies the release protocol of an
// enqueued context: the mailbox holds it after returning it and recycles it on
// the next dequeue, an empty one included, while a value message leaves no
// context behind.
func TestEmbeddedMailboxRecyclesHeldContext(t *testing.T) {
	mailbox := newEmbeddedMailbox()

	held := embeddedMailboxMessage("held")
	require.NoError(t, mailbox.Enqueue(held))
	require.Same(t, held, mailbox.Dequeue())
	require.Same(t, held, mailbox.embedded.held)

	require.Nil(t, mailbox.Dequeue())
	require.Nil(t, mailbox.embedded.held)
	require.Nil(t, held.Message(), "the held context must be reset when it is recycled")

	mailbox.put(context.Background(), nil, "value")
	require.NotNil(t, mailbox.Dequeue())
	require.Nil(t, mailbox.embedded.held, "a value message must leave no context to recycle")
}

// TestEmbeddedMailboxTakeClearsTheSlot verifies that a dequeued slot keeps no
// reference to its message, its sender, its context or its ReceiveContext, so
// a segment kept for reuse does not keep old messages alive.
func TestEmbeddedMailboxTakeClearsTheSlot(t *testing.T) {
	mailbox := newEmbeddedMailbox()
	mailbox.put(context.WithValue(context.Background(), mailboxTestCtxKey{}, "v"), &PID{}, "value")
	require.NoError(t, mailbox.Enqueue(embeddedMailboxMessage("enqueued")))
	segment := mailbox.mailboxHead.Load()

	require.Equal(t, "value", mailbox.Dequeue().Message())
	require.Equal(t, "enqueued", mailbox.Dequeue().Message())

	for i := range 2 {
		slot := &segment.slots[i]
		require.Equal(t, uint32(slotEmpty), slot.state.Load(), "slot %d", i)
		require.Nil(t, slot.ctx, "slot %d", i)
		require.Nil(t, slot.message, "slot %d", i)
		require.Nil(t, slot.sender, "slot %d", i)
		require.Nil(t, slot.received, "slot %d", i)
	}
}

// TestEmbeddedMailboxAllocatesFirstSegmentOnFirstMessage verifies that a new
// mailbox holds no segment until a message arrives, and that it reports the
// message before its consumer has dequeued anything.
func TestEmbeddedMailboxAllocatesFirstSegmentOnFirstMessage(t *testing.T) {
	mailbox := newEmbeddedMailbox()
	require.Nil(t, mailbox.mailboxHead.Load())
	require.Nil(t, mailbox.mailboxTail.Load())
	require.True(t, mailbox.IsEmpty())
	require.Zero(t, mailbox.Len())
	require.Nil(t, mailbox.Dequeue())

	mailbox.put(context.Background(), nil, "first")
	require.NotNil(t, mailbox.mailboxTail.Load())
	require.Same(t, mailbox.mailboxTail.Load(), mailbox.mailboxHead.Load(), "the first segment is both head and tail")
	require.False(t, mailbox.IsEmpty())
	require.Equal(t, int64(1), mailbox.Len())
	require.Equal(t, "first", mailbox.Dequeue().Message())
}

// TestEmbeddedMailboxBacklogBeforeFirstTurn verifies that messages that fill
// several segments before the consumer's first dequeue all come out, from the
// first segment on.
func TestEmbeddedMailboxBacklogBeforeFirstTurn(t *testing.T) {
	mailbox := newEmbeddedMailbox()
	const count = 3*mailboxSegmentSlots + 1
	for i := range count {
		mailbox.put(context.Background(), nil, i)
	}

	require.NotSame(t, mailbox.mailboxHead.Load(), mailbox.mailboxTail.Load())
	require.Equal(t, int64(count), mailbox.Len())
	for i := range count {
		require.Equal(t, i, mailbox.Dequeue().Message())
	}

	require.Nil(t, mailbox.Dequeue())
}

// TestEmbeddedMailboxFirstSegmentRaceKeepsWinner verifies that a producer that
// loses the race to install the first segment waits for the winner to publish
// the tail and uses the winner's segment.
func TestEmbeddedMailboxFirstSegmentRaceKeepsWinner(t *testing.T) {
	mailbox := newEmbeddedMailbox()
	winner := new(mailboxSegment)
	mailbox.mailboxHead.Store(winner)

	got := make(chan *mailboxSegment, 1)
	go func() { got <- mailbox.firstSegment() }()

	pause.For(10 * time.Millisecond)
	require.Empty(t, got, "the loser must wait for the winner's tail")
	mailbox.mailboxTail.Store(winner)

	select {
	case segment := <-got:
		require.Same(t, winner, segment)
	case <-time.After(time.Second):
		t.Fatal("the loser never saw the published tail")
	}

	require.Same(t, winner, mailbox.mailboxHead.Load())
}

// TestEmbeddedMailboxRewindsDrainedSegment verifies that a segment the consumer
// has drained is reused from its first slot under a new generation instead of
// being followed by a new one, also when it was drained exactly at its end.
func TestEmbeddedMailboxRewindsDrainedSegment(t *testing.T) {
	for _, count := range []int{1, mailboxFirstSegmentSlots} {
		mailbox := newEmbeddedMailbox()
		for i := range count {
			mailbox.put(context.Background(), nil, i)
		}

		segment := mailbox.mailboxTail.Load()
		generation := embeddedMailboxGeneration(segment)
		for i := range count {
			require.Equal(t, i, mailbox.Dequeue().Message())
		}

		require.Nil(t, mailbox.Dequeue())
		require.Equal(t, generation+1, embeddedMailboxGeneration(segment), "count=%d", count)
		require.Zero(t, mailbox.embedded.read.Load())

		mailbox.put(context.Background(), nil, "again")
		require.Same(t, segment, mailbox.mailboxTail.Load(), "count=%d: the drained segment must be reused", count)
		require.Nil(t, segment.next.Load())
		require.Equal(t, "again", mailbox.Dequeue().Message())
	}
}

// TestEmbeddedMailboxDoesNotRewindPastAClaim verifies that the consumer leaves
// a segment alone while a producer has claimed a slot it has not published, and
// returns the message once it is published.
func TestEmbeddedMailboxDoesNotRewindPastAClaim(t *testing.T) {
	mailbox := newEmbeddedMailbox()
	mailbox.put(context.Background(), nil, "first")
	require.Equal(t, "first", mailbox.Dequeue().Message())
	segment := mailbox.mailboxTail.Load()
	generation := embeddedMailboxGeneration(segment)

	mailbox.put(context.Background(), nil, "second")
	require.Equal(t, "second", mailbox.Dequeue().Message())

	slot := mailbox.claim()
	require.Nil(t, mailbox.Dequeue())
	require.True(t, mailbox.IsEmpty(), "a claimed slot that is not published holds no message yet")
	require.Equal(t, generation, embeddedMailboxGeneration(segment), "a claimed slot must stop the rewind")

	slot.message = "late"
	slot.state.Store(uint32(slotReady))
	require.False(t, mailbox.IsEmpty())
	require.Equal(t, "late", mailbox.Dequeue().Message())
}

// TestEmbeddedMailboxReusesSpareSegment verifies that a backlog longer than one
// segment links further segments, that each segment the consumer finishes is
// kept as the spare, and that the next link takes the spare instead of
// allocating.
func TestEmbeddedMailboxReusesSpareSegment(t *testing.T) {
	mailbox := newEmbeddedMailbox()
	const count = mailboxFirstSegmentSlots + 1
	for i := range count {
		mailbox.put(context.Background(), nil, i)
	}

	first := mailbox.mailboxHead.Load()
	second := mailbox.mailboxTail.Load()
	require.NotSame(t, first, second)
	require.Same(t, second, first.next.Load(), "the last message must have linked a second segment")
	require.Len(t, first.slots, mailboxFirstSegmentSlots, "the first segment is small")
	require.Len(t, second.slots, mailboxSegmentSlots, "a linked segment is full-size")

	for i := range count {
		require.Equal(t, i, mailbox.Dequeue().Message())
	}

	require.Same(t, second, mailbox.mailboxHead.Load())
	require.Same(t, first, firstSpare(mailbox), "the finished segment must become the spare")
	require.Nil(t, first.next.Load())

	// one message is in the second segment's first slot: fill it and overflow
	for i := range mailboxSegmentSlots {
		mailbox.put(context.Background(), nil, i)
	}

	require.Same(t, first, second.next.Load(), "the link must take the spare")
	require.Same(t, first, mailbox.mailboxTail.Load())
	require.Nil(t, firstSpare(mailbox))

	for i := range mailboxSegmentSlots {
		require.Equal(t, i, mailbox.Dequeue().Message())
	}

	require.Nil(t, mailbox.Dequeue())
}

// TestEmbeddedMailboxRecycleSkipsSegmentStillTail verifies that the consumer
// does not reuse a segment while it is still the tail, the window in which the
// producer linking its successor has not published the new tail.
func TestEmbeddedMailboxRecycleSkipsSegmentStillTail(t *testing.T) {
	mailbox := newEmbeddedMailbox()
	full := newMailboxSegment(mailboxSegmentSlots)
	full.cursor.Store(mailboxSegmentSlots + 1)
	full.next.Store(newMailboxSegment(mailboxSegmentSlots))
	mailbox.mailboxTail.Store(full)

	mailbox.recycle(full)
	require.Nil(t, firstSpare(mailbox))
	require.Zero(t, embeddedMailboxGeneration(full))
	require.NotNil(t, full.next.Load())

	mailbox.mailboxTail.Store(full.next.Load())
	mailbox.recycle(full)
	require.Same(t, full, firstSpare(mailbox))
	require.Equal(t, uint64(1), embeddedMailboxGeneration(full))
	require.Zero(t, cursorClaims(full.cursor.Load()))
	require.Nil(t, full.next.Load())
}

// TestEmbeddedMailboxIsEmptyAfterReadingAFullSegment verifies that a mailbox
// whose consumer has read every slot of its only segment reports empty before
// the next Dequeue rewinds that segment, and not empty once a message links
// the next segment.
func TestEmbeddedMailboxIsEmptyAfterReadingAFullSegment(t *testing.T) {
	mailbox := newEmbeddedMailbox()
	for i := range mailboxFirstSegmentSlots {
		mailbox.put(context.Background(), nil, i)
	}

	for i := range mailboxFirstSegmentSlots {
		require.Equal(t, i, mailbox.Dequeue().Message())
	}

	require.EqualValues(t, mailboxFirstSegmentSlots, mailbox.embedded.read.Load())
	require.True(t, mailbox.IsEmpty(), "a fully read segment holds no message")

	mailbox.put(context.Background(), nil, "next")
	require.NotNil(t, mailbox.mailboxHead.Load().next.Load(), "the message must link the next segment")
	require.False(t, mailbox.IsEmpty())
	require.Equal(t, "next", mailbox.Dequeue().Message())
}

// TestEmbeddedMailboxStaleClaimIsAbandoned verifies the generation check: a
// producer whose claim lands after the segment was reused marks the slot it
// claimed abandoned and retries, and the consumer skips that slot.
func TestEmbeddedMailboxStaleClaimIsAbandoned(t *testing.T) {
	mailbox := newEmbeddedMailbox()
	mailbox.put(context.Background(), nil, "first")
	segment := mailbox.mailboxTail.Load()
	stale := embeddedMailboxGeneration(segment)

	require.Equal(t, "first", mailbox.Dequeue().Message())
	require.Nil(t, mailbox.Dequeue())
	require.Equal(t, stale+1, embeddedMailboxGeneration(segment))

	require.Nil(t, mailbox.claimIn(segment, stale), "a claim under a stale generation must be retried")
	require.Equal(t, uint32(slotAbandoned), segment.slots[0].state.Load())
	require.True(t, mailbox.IsEmpty(), "an abandoned slot holds no message")

	mailbox.put(context.Background(), nil, "after")
	require.False(t, mailbox.IsEmpty())
	require.Equal(t, "after", mailbox.Dequeue().Message())
	require.Equal(t, uint32(slotEmpty), segment.slots[0].state.Load(), "the consumer must clear the abandoned slot")
	require.Nil(t, mailbox.Dequeue())
}

// TestEmbeddedMailboxClaimRefusesSegmentNoLongerTail verifies that a producer
// that loaded a segment as the tail, stalled while the consumer finished it and
// kept it as the spare, and then read the spare's new generation, claims
// nothing in it: the spare is not linked into the queue, so a message written
// there would be delivered late or not at all.
func TestEmbeddedMailboxClaimRefusesSegmentNoLongerTail(t *testing.T) {
	mailbox := newEmbeddedMailbox()
	for i := range mailboxSegmentSlots + 1 {
		mailbox.put(context.Background(), nil, i)
	}

	// the stalled producer loaded the first segment while it was the tail
	stale := mailbox.mailboxHead.Load()
	for i := range mailboxSegmentSlots + 1 {
		require.Equal(t, i, mailbox.Dequeue().Message())
	}

	require.Same(t, stale, firstSpare(mailbox), "the finished segment must be the spare")
	cursor := stale.cursor.Load()

	require.Nil(t, mailbox.claimIn(stale, embeddedMailboxGeneration(stale)), "a claim in a segment that is no longer the tail must be retried")
	require.Equal(t, cursor, stale.cursor.Load(), "the spare must not be claimed in")
	for i := range stale.slots {
		require.Equal(t, uint32(slotEmpty), stale.slots[i].state.Load())
	}

	mailbox.put(context.Background(), nil, "next")
	require.Equal(t, "next", mailbox.Dequeue().Message())
}

// TestEmbeddedMailboxStaleClaimPastTheEnd verifies that a stale claim past the
// end of a reused segment marks nothing, since the slot does not exist, and
// links nothing, since the segment it read is gone.
func TestEmbeddedMailboxStaleClaimPastTheEnd(t *testing.T) {
	mailbox := newEmbeddedMailbox()
	segment := newMailboxSegment(mailboxSegmentSlots)
	segment.cursor.Store(1<<mailboxGenerationShift | mailboxSegmentSlots)
	mailbox.mailboxTail.Store(segment)

	require.Nil(t, mailbox.claimIn(segment, 0))
	for i := range segment.slots {
		require.Equal(t, uint32(slotEmpty), segment.slots[i].state.Load())
	}

	require.Nil(t, segment.next.Load(), "a stale claim must not link")
	require.Same(t, segment, mailbox.mailboxTail.Load())
}

// TestEmbeddedMailboxStaleClaimOnTheLinkingIndex verifies the schedule that
// wedged the mailbox: a producer reads the generation, stalls while the
// segment is drained, rewound and filled again, and then claims the first
// index past the end under the new generation. Its claim is stale, so it only
// retries; the next producer must link the segment instead of waiting for
// that claim to do it.
func TestEmbeddedMailboxStaleClaimOnTheLinkingIndex(t *testing.T) {
	mailbox := newEmbeddedMailbox()
	mailbox.put(context.Background(), nil, "first")

	segment := mailbox.mailboxTail.Load()
	stale := embeddedMailboxGeneration(segment)

	require.Equal(t, "first", mailbox.Dequeue().Message())
	require.Nil(t, mailbox.Dequeue())
	require.Equal(t, stale+1, embeddedMailboxGeneration(segment), "the drained segment must be rewound")

	for i := range mailboxFirstSegmentSlots {
		mailbox.put(context.Background(), nil, i)
	}

	require.Nil(t, mailbox.claimIn(segment, stale))
	require.EqualValues(t, mailboxFirstSegmentSlots+1, cursorClaims(segment.cursor.Load()), "the stale claim must take the first index past the end")
	require.Nil(t, segment.next.Load(), "a stale claim must not link")

	requirePutReturns(t, mailbox, "after")
	require.NotSame(t, segment, mailbox.mailboxTail.Load(), "the next producer must link the segment")

	for i := range mailboxFirstSegmentSlots {
		require.Equal(t, i, mailbox.Dequeue().Message())
	}

	require.Equal(t, "after", mailbox.Dequeue().Message())
	require.Nil(t, mailbox.Dequeue())
}

// TestEmbeddedMailboxLinksPastADelayedLinker verifies that the first producer
// to claim past the end does not have to be the one that links: a producer
// that claimed the first index past the end and has not linked yet does not
// hold up the next one, which links, and the delayed producer then only
// retries.
func TestEmbeddedMailboxLinksPastADelayedLinker(t *testing.T) {
	mailbox := newEmbeddedMailbox()
	for i := range mailboxFirstSegmentSlots {
		mailbox.put(context.Background(), nil, i)
	}

	segment := mailbox.mailboxTail.Load()
	generation := embeddedMailboxGeneration(segment)

	// the delayed producer has claimed the first index past the end
	segment.cursor.Add(1)

	requirePutReturns(t, mailbox, "after")
	require.False(t, mailbox.claimLink(segment, generation), "the delayed producer must not link a second time")

	for i := range mailboxFirstSegmentSlots {
		require.Equal(t, i, mailbox.Dequeue().Message())
	}

	require.Equal(t, "after", mailbox.Dequeue().Message())
}

// TestEmbeddedMailboxLinksPastASpareFullOfStaleClaims verifies that a spare
// segment linked in with every slot already claimed by stale producers, which
// stalled across its recycling and abandoned their slots, is linked past by
// the first producer that claims in it, and that the consumer skips it.
func TestEmbeddedMailboxLinksPastASpareFullOfStaleClaims(t *testing.T) {
	mailbox := newEmbeddedMailbox()
	for i := range mailboxSegmentSlots + 1 {
		mailbox.put(context.Background(), nil, i)
	}

	for i := range mailboxSegmentSlots + 1 {
		require.Equal(t, i, mailbox.Dequeue().Message())
	}

	spare := firstSpare(mailbox)
	require.NotNil(t, spare, "the finished segment must be the spare")

	// stale producers claimed every slot of the spare and one past its end
	spare.cursor.Add(uint64(len(spare.slots)) + 1)
	for i := range spare.slots {
		spare.slots[i].state.Store(uint32(slotAbandoned))
	}

	// fill the tail, so the next message links the spare and then claims in it
	for i := range mailboxSegmentSlots - 1 {
		mailbox.put(context.Background(), nil, i)
	}

	requirePutReturns(t, mailbox, "after")
	require.Same(t, spare, mailbox.mailboxHead.Load().next.Load(), "the spare must be linked first")
	require.NotSame(t, spare, mailbox.mailboxTail.Load(), "the spare must be linked past")

	for i := range mailboxSegmentSlots - 1 {
		require.Equal(t, i, mailbox.Dequeue().Message())
	}

	require.Equal(t, "after", mailbox.Dequeue().Message(), "the consumer must skip the abandoned spare")
	require.Nil(t, mailbox.Dequeue())
}

// TestEmbeddedMailboxClaimLink verifies that one producer per generation takes
// on linking, that a producer of an older generation, whose segment was linked
// and reused since, never does, and that the generation after the last one,
// which wraps to zero, links again.
func TestEmbeddedMailboxClaimLink(t *testing.T) {
	const lastGeneration = 1<<mailboxGenerationShift - 1

	mailbox := newEmbeddedMailbox()
	segment := new(mailboxSegment)

	require.True(t, mailbox.claimLink(segment, 0))
	require.False(t, mailbox.claimLink(segment, 0), "a second producer of the generation must wait")

	require.True(t, mailbox.claimLink(segment, 3), "a later generation links again")
	require.False(t, mailbox.claimLink(segment, 1), "an older generation must not link")
	require.False(t, mailbox.claimLink(segment, 3))

	wrapping := new(mailboxSegment)
	require.True(t, mailbox.claimLink(wrapping, lastGeneration), "the last generation links")
	require.True(t, mailbox.claimLink(wrapping, 0), "the generation after the last one, which wraps to zero, links")
	require.False(t, mailbox.claimLink(wrapping, lastGeneration), "the last generation is older than the wrapped one")
	require.False(t, mailbox.claimLink(wrapping, 0))
}

// TestEmbeddedMailboxLinkedInGeneration verifies the modular comparison of the
// link marker with a generation, at the wrap in particular.
func TestEmbeddedMailboxLinkedInGeneration(t *testing.T) {
	const lastGeneration = 1<<mailboxGenerationShift - 1

	require.False(t, linkedInGeneration(0, 0), "a segment never linked has no link in any generation")
	require.False(t, linkedInGeneration(0, lastGeneration))
	require.True(t, linkedInGeneration(1, 0), "a link in the generation itself")
	require.True(t, linkedInGeneration(6, 2), "a link in a later generation")
	require.False(t, linkedInGeneration(6, 7), "no link in a later generation yet")
	require.False(t, linkedInGeneration(lastGeneration+1, 0), "the wrapped generation is newer than the last one")
	require.True(t, linkedInGeneration(1, lastGeneration), "the last generation is older than the wrapped one")
	require.False(t, linkedInGeneration(1, 1<<31), "up to half the range ahead is newer")
	require.True(t, linkedInGeneration(1, 1<<31+1), "further ahead reads as just under half the range behind, which no producer is")
}

// TestEmbeddedMailboxLinksAfterGenerationWrap verifies that a segment whose
// generation wraps from the last one to zero is still linked when it fills:
// the link marker of the last generation must not read as a link in every
// generation after the wrap.
func TestEmbeddedMailboxLinksAfterGenerationWrap(t *testing.T) {
	mailbox := newEmbeddedMailbox()
	mailbox.put(context.Background(), nil, 0)
	segment := mailbox.mailboxTail.Load()
	require.Equal(t, 0, mailbox.Dequeue().Message())
	require.Nil(t, mailbox.Dequeue())

	// the segment has been reused into the last generation
	segment.cursor.Store((1<<mailboxGenerationShift - 1) << mailboxGenerationShift)
	for i := range mailboxSegmentSlots + 1 {
		mailbox.put(context.Background(), nil, i)
	}

	require.NotSame(t, segment, mailbox.mailboxTail.Load(), "the segment must be linked in the last generation")
	for i := range mailboxSegmentSlots + 1 {
		require.Equal(t, i, mailbox.Dequeue().Message())
	}

	require.Same(t, segment, firstSpare(mailbox), "the finished segment must be the spare")
	require.Zero(t, embeddedMailboxGeneration(segment), "recycling must wrap the generation to zero")

	// fill the tail, so the spare is linked back in, then fill the spare; the
	// tail holds what did not fit in the small first segment
	const inTail = mailboxSegmentSlots + 1 - mailboxFirstSegmentSlots
	for i := range mailboxSegmentSlots - inTail {
		mailbox.put(context.Background(), nil, i)
	}

	for i := range len(segment.slots) {
		mailbox.put(context.Background(), nil, i)
	}

	require.Same(t, segment, mailbox.mailboxTail.Load())
	requirePutReturns(t, mailbox, "after the wrap")
	require.NotSame(t, segment, mailbox.mailboxTail.Load(), "the segment must be linked in the wrapped generation")

	for i := range mailboxSegmentSlots - inTail {
		require.Equal(t, i, mailbox.Dequeue().Message())
	}

	for i := range len(segment.slots) {
		require.Equal(t, i, mailbox.Dequeue().Message())
	}

	require.Equal(t, "after the wrap", mailbox.Dequeue().Message())
	require.Nil(t, mailbox.Dequeue())
}

// TestEmbeddedMailboxSegmentFitsTheSizeClass verifies that a full segment,
// allocated with its storage, still fits the 2 KiB allocation size class
// mailboxSegmentSlots is chosen for, and a first segment the 640-byte class
// mailboxFirstSegmentSlots is chosen for.
func TestEmbeddedMailboxSegmentFitsTheSizeClass(t *testing.T) {
	header := unsafe.Sizeof(mailboxSegment{})
	slot := unsafe.Sizeof(mailboxSlot{})
	require.LessOrEqual(t, header+mailboxSegmentSlots*slot, uintptr(2048))
	require.LessOrEqual(t, header+mailboxFirstSegmentSlots*slot, uintptr(640))
	require.Len(t, newMailboxSegment(mailboxFirstSegmentSlots).slots, mailboxFirstSegmentSlots)
	require.Len(t, newMailboxSegment(mailboxSegmentSlots).slots, mailboxSegmentSlots)
	require.Len(t, newMailboxSegment(3).slots, mailboxSegmentSlots, "any other capacity is a full segment")
}

// TestEmbeddedMailboxAwaitLinkReturns verifies that a producer waiting for the
// next segment of a full one stops waiting when the tail moves on, and also
// when the segment is reused under a new generation, which would otherwise
// keep it waiting on a segment that became the tail again.
func TestEmbeddedMailboxAwaitLinkReturns(t *testing.T) {
	t.Run("when the tail moves on", func(t *testing.T) {
		mailbox := newEmbeddedMailbox()
		full := new(mailboxSegment)
		mailbox.mailboxTail.Store(full)

		done := make(chan struct{})
		go func() {
			mailbox.awaitLink(full, 0)
			close(done)
		}()

		pause.For(10 * time.Millisecond)
		mailbox.mailboxTail.Store(new(mailboxSegment))
		require.Eventually(t, func() bool {
			select {
			case <-done:
				return true
			default:
				return false
			}
		}, time.Second, time.Millisecond)
	})

	t.Run("when the segment is reused", func(t *testing.T) {
		mailbox := newEmbeddedMailbox()
		full := new(mailboxSegment)
		full.cursor.Store(1 << mailboxGenerationShift)
		mailbox.mailboxTail.Store(full)

		mailbox.awaitLink(full, 0)
		require.Same(t, full, mailbox.mailboxTail.Load())
	})
}

// TestEmbeddedMailboxConcurrentProducers drains the mailbox from a single
// consumer while many producers enqueue into it, half as values and half in
// contexts, and checks that every message arrives exactly once and that each
// producer's messages keep their order. Producers yield now and then, so they
// stall between loading the tail and claiming a slot, and the consumer pauses
// now and then, so the backlog spans segments and segments are rewound,
// recycled and taken as the spare while producers run. Run under the race
// detector.
func TestEmbeddedMailboxConcurrentProducers(t *testing.T) {
	const producers, perProducer = 16, 5000

	mailbox := newEmbeddedMailbox()
	var wg sync.WaitGroup
	wg.Add(producers)

	for p := range producers {
		go func() {
			defer wg.Done()

			for i := range perProducer {
				if i%7 == 0 {
					runtime.Gosched()
				}

				message := [2]int{p, i}
				if p%2 == 0 {
					mailbox.put(context.Background(), nil, message)
					continue
				}

				require.NoError(t, mailbox.Enqueue(embeddedMailboxMessage(message)))
			}
		}()
	}

	next := make([]int, producers)
	received := 0

	for received < producers*perProducer {
		if received%97 == 0 {
			runtime.Gosched()
		}

		ctx := mailbox.Dequeue()
		if ctx == nil {
			runtime.Gosched()
			continue
		}

		id := ctx.Message().([2]int)
		require.Equal(t, next[id[0]], id[1], "producer %d delivered out of order", id[0])
		next[id[0]]++
		received++
	}

	wg.Wait()
	require.Nil(t, mailbox.Dequeue())
	require.True(t, mailbox.IsEmpty())
	require.Zero(t, mailbox.Len())
}

// TestEmbeddedMailboxDefaultSpawnUsesIt verifies that a default-spawned actor
// runs on the embedded mailbox, its Mailbox pointing straight into the PID and
// its first segment appearing with its first message, while an actor given a
// custom mailbox has no default mailbox state and dispatches through the custom
// box instead.
func TestEmbeddedMailboxDefaultSpawnUsesIt(t *testing.T) {
	ctx := context.TODO()
	sys, err := NewActorSystem("testSys", WithLogger(log.DiscardLogger))
	require.NoError(t, err)
	require.NoError(t, sys.Start(ctx))

	pause.For(time.Second)

	t.Cleanup(func() {
		require.NoError(t, sys.Stop(ctx))
	})

	defaultPID, err := sys.Spawn(ctx, "Default", NewMockActor())
	require.NoError(t, err)
	require.NotNil(t, defaultPID.mailbox)
	require.NotNil(t, defaultPID.embedded)
	require.Nil(t, defaultPID.mailboxTail.Load(), "no segment before the first message")

	box, ok := defaultPID.mailbox.(*embeddedMailbox)
	require.True(t, ok, "default spawn must use the embedded mailbox")
	require.Same(t, (*embeddedMailbox)(defaultPID), box)

	require.NoError(t, Tell(ctx, defaultPID, new(testpb.TestSend)))
	require.Eventually(t, func() bool {
		return defaultPID.mailboxTail.Load() != nil && defaultPID.ProcessedCount() > 0
	}, time.Second, time.Millisecond)

	custom := NewUnboundedMailbox()
	customPID, err := sys.Spawn(ctx, "Custom", NewMockActor(), WithMailbox(custom))
	require.NoError(t, err)
	require.Same(t, custom, customPID.mailbox)
	require.Nil(t, customPID.embedded)
	require.Nil(t, customPID.mailboxHead.Load())
	require.Nil(t, customPID.mailboxTail.Load())
}

// TestEmbeddedMailboxKeepsSeveralSpares verifies that every segment a backlog
// deeper than two segments drains is kept, in link order, and that the links
// that follow reuse them oldest first instead of allocating.
func TestEmbeddedMailboxKeepsSeveralSpares(t *testing.T) {
	const segments = 4
	// the first segment is small: this many messages link exactly segments
	const total = mailboxFirstSegmentSlots + (segments-1)*mailboxSegmentSlots
	mailbox := newEmbeddedMailbox()
	for i := range total {
		mailbox.put(context.Background(), nil, i)
	}

	var linked []*mailboxSegment
	for segment := mailbox.mailboxHead.Load(); segment != nil; segment = segment.next.Load() {
		linked = append(linked, segment)
	}
	require.Len(t, linked, segments)

	for i := range total {
		require.Equal(t, i, mailbox.Dequeue().Message())
	}

	last := linked[segments-1]
	require.Same(t, last, mailbox.mailboxHead.Load(), "the last segment stays, rewound")
	require.Same(t, last, mailbox.mailboxTail.Load())
	require.Equal(t, linked[:segments-1], spareSegments(mailbox), "every drained segment must be kept")

	for i := range total {
		mailbox.put(context.Background(), nil, i)
	}

	require.Same(t, linked[0], last.next.Load(), "the first link must take the oldest spare")
	require.Same(t, linked[1], linked[0].next.Load())
	require.Same(t, linked[2], linked[1].next.Load())
	require.Empty(t, spareSegments(mailbox))

	for i := range total {
		require.Equal(t, i, mailbox.Dequeue().Message())
	}

	require.Nil(t, mailbox.Dequeue())
}

// TestEmbeddedMailboxDropsSparesBeyondTheCap verifies that the spares keep at
// most mailboxSpareSegments drained segments and leave the rest to the garbage
// collector.
func TestEmbeddedMailboxDropsSparesBeyondTheCap(t *testing.T) {
	const segments = mailboxSpareSegments + 3
	// the first segment is small: this many messages link exactly segments
	const total = mailboxFirstSegmentSlots + (segments-1)*mailboxSegmentSlots
	mailbox := newEmbeddedMailbox()
	for i := range total {
		mailbox.put(context.Background(), nil, i)
	}

	var linked []*mailboxSegment
	for segment := mailbox.mailboxHead.Load(); segment != nil; segment = segment.next.Load() {
		linked = append(linked, segment)
	}
	require.Len(t, linked, segments)

	for i := range total {
		require.Equal(t, i, mailbox.Dequeue().Message())
	}

	// the last segment stays as the tail; of the others, the first
	// mailboxSpareSegments are kept and the rest dropped
	require.Equal(t, linked[:mailboxSpareSegments], spareSegments(mailbox))
	require.False(t, mailbox.embedded.offerSpare(newMailboxSegment(mailboxSegmentSlots)), "a full ring must refuse")

	require.NotNil(t, mailbox.embedded.takeSpare())
	require.True(t, mailbox.embedded.offerSpare(linked[0]), "a pop must make room")
}

// TestEmbeddedMailboxSteadyBacklogAllocatesNothing verifies that an actor whose
// backlog repeatedly spans several segments allocates no segment once the
// spares hold them, which is what keeps a busy actor off the garbage
// collector.
func TestEmbeddedMailboxSteadyBacklogAllocatesNothing(t *testing.T) {
	const backlog = 100 // what a client keeps in flight in BenchmarkTellPingPong
	mailbox := newEmbeddedMailbox()
	cycle := func() {
		for i := range backlog {
			mailbox.put(context.Background(), nil, i)
		}

		for range backlog {
			mailbox.Dequeue()
		}
	}

	cycle() // links the segments the backlog needs
	require.Zero(t, testing.AllocsPerRun(20, cycle))
}

// TestEmbeddedMailboxSegmentsBehind verifies that segments are numbered in the
// order they are linked, a reused spare taking the next number, and that the
// distance from the head to a linked segment counts the segments the consumer
// has still to finish.
func TestEmbeddedMailboxSegmentsBehind(t *testing.T) {
	const segments = 4
	// the first segment is small: this many messages link exactly segments
	const total = mailboxFirstSegmentSlots + (segments-1)*mailboxSegmentSlots
	mailbox := newEmbeddedMailbox()
	for i := range total {
		mailbox.put(context.Background(), nil, i)
	}

	var linked []*mailboxSegment
	for segment := mailbox.mailboxHead.Load(); segment != nil; segment = segment.next.Load() {
		linked = append(linked, segment)
	}

	require.Len(t, linked, segments)
	for i, segment := range linked {
		require.EqualValues(t, i, segment.sequence.Load())
	}

	tail := mailbox.mailboxTail.Load().sequence.Load()
	require.EqualValues(t, segments-1, mailbox.segmentsBehind(tail), "the consumer has read nothing")

	// the consumer finishes the first segment and starts the second
	for i := range mailboxFirstSegmentSlots + 1 {
		require.Equal(t, i, mailbox.Dequeue().Message())
	}

	require.EqualValues(t, segments-2, mailbox.segmentsBehind(tail))

	for i := mailboxFirstSegmentSlots + 1; i < total; i++ {
		require.Equal(t, i, mailbox.Dequeue().Message())
	}

	require.Nil(t, mailbox.Dequeue())
	require.Zero(t, mailbox.segmentsBehind(tail), "the consumer reads the tail")

	// the next link reuses the oldest spare, the first segment, and numbers it
	// after the tail it follows
	for i := range mailboxSegmentSlots + 1 {
		mailbox.put(context.Background(), nil, i)
	}

	reused := mailbox.mailboxTail.Load()
	require.Same(t, linked[0], reused)
	require.EqualValues(t, segments, reused.sequence.Load())
	require.EqualValues(t, 1, mailbox.segmentsBehind(reused.sequence.Load()))

	// a consumer that has already passed the segment a producer linked reads
	// as not behind
	require.Negative(t, mailbox.segmentsBehind(tail-1))
}

// TestEmbeddedMailboxPausesPastTheSpares verifies that a producer gives up its
// processor as it links a segment once the consumer is behind by more than
// the spares cover, and not while they cover the backlog.
//
// On a single processor a goroutine started by the producer cannot run until
// the producer gives the processor up, so whether it ran tells whether the
// producer paused.
func TestEmbeddedMailboxPausesPastTheSpares(t *testing.T) {
	singleProcessor(t)

	// a collection would also take the processor from the producer
	previous := debug.SetGCPercent(-1)
	t.Cleanup(func() { debug.SetGCPercent(previous) })

	// the first segment is small: this many messages fill the segment numbered
	// one less than mailboxYieldSegments, and one more links the segment at
	// which the consumer, still on the first, is mailboxYieldSegments behind
	const covered = mailboxFirstSegmentSlots + (mailboxYieldSegments-1)*mailboxSegmentSlots
	// past links four segments from there on, so the producer pauses four
	// times. One pause is not enough to see: on every 61st pass the Go
	// scheduler reads its global queue first, where the goroutine that just
	// gave up the processor waits, and resumes it before any other.
	const past = covered + 1 + 3*mailboxSegmentSlots

	paused := func(count int) bool {
		mailbox := newEmbeddedMailbox()

		var ran atomic.Bool
		done := make(chan struct{})
		go func() {
			ran.Store(true)
			close(done)
		}()

		for i := range count {
			mailbox.put(context.Background(), nil, i)
		}

		yielded := ran.Load()
		<-done
		return yielded
	}

	t.Run("a producer pauses once the spares are linked", func(t *testing.T) {
		require.True(t, paused(past))
	})

	t.Run("a producer does not pause while the spares cover the backlog", func(t *testing.T) {
		// The scheduler may also take the processor from a producer that
		// runs for long on a loaded machine, so the producer is given several
		// runs and one clean run is enough.
		clean := false
		for range 10 {
			if !paused(covered) {
				clean = true
				break
			}
		}

		require.True(t, clean)
	})
}

// TestEmbeddedMailboxSendersOutrunningTheActor verifies what holds when
// senders fill more segments than the spares cover: no send waits for the
// actor while it is blocked in a handler, and once it runs again, with the
// senders still telling and pausing as they link, the actor handles one
// message at a time, each sender's messages in the order sent, and every one
// of them.
func TestEmbeddedMailboxSendersOutrunningTheActor(t *testing.T) {
	const senders = 4
	const perPhase = (mailboxYieldSegments + 8) * mailboxSegmentSlots

	sys, ctx := newReentrancySystem(t)

	var (
		inside     atomic.Int32
		overlaps   atomic.Int32
		outOfOrder atomic.Int32
		handled    atomic.Int64
	)

	gate := make(chan struct{})
	// next is written by the handler alone: a second handler running at the
	// same time would also be a data race on it
	next := make([]int, senders)

	pid := spawnReentrancyActor(t, sys, ctx, "outrun", func(rctx *ReceiveContext) {
		id, ok := rctx.Message().([2]int)
		if !ok {
			return
		}

		if inside.Add(1) != 1 {
			overlaps.Add(1)
		}

		// the first message waits here until the first phase has been sent
		<-gate

		if next[id[0]] != id[1] {
			outOfOrder.Add(1)
		}

		next[id[0]]++
		inside.Add(-1)
		handled.Add(1)
	})

	var failed atomic.Int32

	// tell has every sender tell perPhase messages numbered from first, and
	// returns a channel closed once all of them have returned
	tell := func(first int) chan struct{} {
		var wg sync.WaitGroup
		wg.Add(senders)

		for sender := range senders {
			go func() {
				defer wg.Done()

				for i := first; i < first+perPhase; i++ {
					if err := Tell(ctx, pid, [2]int{sender, i}); err != nil {
						failed.Add(1)
					}
				}
			}()
		}

		sent := make(chan struct{})
		go func() {
			wg.Wait()
			close(sent)
		}()

		return sent
	}

	select {
	case <-tell(0):
	case <-time.After(10 * time.Second):
		t.Fatal("a send waited for the blocked actor")
	}

	mailbox := (*embeddedMailbox)(pid)
	tail := mailbox.mailboxTail.Load().sequence.Load()
	require.GreaterOrEqual(t, mailbox.segmentsBehind(tail), int64(mailboxYieldSegments), "the senders must have linked past the spares")

	// the actor runs again while the senders tell the second phase
	close(gate)

	select {
	case <-tell(perPhase):
	case <-time.After(10 * time.Second):
		t.Fatal("a send waited for the actor")
	}

	require.Zero(t, failed.Load())
	require.Eventually(t, func() bool {
		return handled.Load() == 2*senders*perPhase
	}, 10*time.Second, time.Millisecond)

	require.Zero(t, overlaps.Load(), "the actor handled two messages at the same time")
	require.Zero(t, outOfOrder.Load(), "a sender's messages were handled out of order")
	require.True(t, pid.mailbox.IsEmpty())
}
