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
	"unsafe"

	"golang.org/x/sys/cpu"
)

// mailboxSegmentSlots is the number of messages one segment of the default
// mailbox holds. A segment of 32 slots takes 1536 bytes with cache lines of 128
// bytes and 1408 with cache lines of 64, a small size class either way, so the
// runtime serves a new one from the per-P cache rather than from the heap lock
// that a larger segment would take on every allocation.
const mailboxSegmentSlots = 32

// mailboxFirstSegmentSlots is the number of slots in an actor's first segment.
// Most actors never hold more than a few messages at once, and a short-lived
// actor may receive a single one, so the first segment is small: 8 slots make a
// third of the allocation of a full segment, which a workload that spawns an
// actor per message would otherwise pay for every actor.
// An actor whose backlog outgrows it links full segments from then on; the
// first segment is recycled like any other once the consumer finishes it.
const mailboxFirstSegmentSlots = 8

// mailboxSpareSegments is the number of drained segments an UnboundedMailbox
// keeps for reuse. A backlog deeper than two segments drains several at once,
// and a single spare let all but one of them go to the garbage collector, so
// an actor under steady load allocated a segment every few dozen messages. 32
// spares cover a backlog of a thousand messages, and bound the memory an actor
// keeps after its backlog has passed: 32 segments, 48 KiB. Must be a power
// of two: the ring's counters wrap at 2^32, and the slot index they are
// reduced to stays consistent across the wrap only when the length divides it.
const mailboxSpareSegments = 32

// mailboxYieldSegments is how many segments the consumer must be behind for a
// producer that links a segment to give up its processor once (see
// UnboundedMailbox.link). It is the number of spares: at that backlog every
// spare is linked, so each further link allocates a segment the garbage
// collector frees later, and the mailbox of an actor whose senders outrun it
// grows for as long as they do.
const mailboxYieldSegments = mailboxSpareSegments

// mailboxGenerationShift splits a segment cursor: the bits above it hold the
// segment's reuse generation, the bits below it the slots claimed in that
// generation.
const mailboxGenerationShift = 32

// cacheLineSize is the size of a cache line on the target architecture.
const cacheLineSize = unsafe.Sizeof(cpu.CacheLinePad{})

// mailboxSpinLimit bounds how long a producer spins on loads while another
// producer links the next segment before it yields its processor once.
const mailboxSpinLimit = 1 << 12

// CacheLinePadding prevents false sharing between CPU cache lines
type CacheLinePadding [64]byte

// mailboxSlotState is the publication state of one mailbox slot.
type mailboxSlotState uint32

const (
	// slotEmpty marks a slot that holds no message: never written in the
	// current generation, or already read by the consumer.
	slotEmpty mailboxSlotState = iota
	// slotReady marks a slot whose message the producer has finished writing.
	slotReady
	// slotAbandoned marks a slot claimed by a producer that found the segment
	// reused under it. The producer retries elsewhere and the consumer skips
	// the slot.
	slotAbandoned
)

// mailboxSlot holds one message of an UnboundedMailbox.
type mailboxSlot struct {
	// state publishes the slot. The producer stores slotReady after writing
	// the message, and the consumer reads it only after loading that.
	state atomic.Uint32
	// envelope is the message.
	envelope Envelope
}

// mailboxSegment is one fixed-size block of an UnboundedMailbox. Producers
// claim slots with a fetch-and-add on cursor, which always succeeds, so many
// senders to one actor never retry each other's claims.
//
// A segment is reused rather than left to the garbage collector. Reuse bumps
// the generation in the high bits of cursor, so a producer that loaded the
// segment before it was reused sees a different generation on its claim and
// retries; it marks the slot it claimed in the new generation slotAbandoned,
// so the consumer does not wait for it.
type mailboxSegment struct {
	// cursor holds the generation in its high 32 bits and the number of slots
	// claimed in this generation in its low 32 bits.
	cursor atomic.Uint64
	// the pad keeps the producers' fetch-and-add off the line that holds next
	// and the first slots.
	_ cpu.CacheLinePad
	// next is the segment that follows this one once it is full. The first
	// producer whose claim past the end matches the generation links it.
	next atomic.Pointer[mailboxSegment]
	// linked is one more than the last generation in which a producer took on
	// linking next, zero before any. It makes that producer unique per
	// generation without tying the duty to one index, which a claim made
	// under an older generation may have consumed. Generations wrap, so it is
	// compared with linkedInGeneration, not with the ordering of its values.
	linked atomic.Uint64
	// sequence numbers the segments in the order they were linked: zero for
	// an actor's first segment, and one more than its predecessor's for a
	// linked one, whether new or a spare. The difference between the tail's
	// and the head's is how many segments the consumer is behind (see
	// segmentsBehind). The producer that links a segment writes it before it
	// publishes the segment. The producer that links the next one reads it,
	// and so does the consumer when it moves to the segment, to publish it as
	// the head's (see mailboxSpareRing.head).
	sequence atomic.Uint64
	// slots holds the messages in claim order. It is the storage allocated
	// with the segment by newMailboxSegment: mailboxFirstSegmentSlots for an
	// actor's first segment, mailboxSegmentSlots for every later one.
	slots []mailboxSlot
}

// mailboxSpareRing is a ring of drained segments. The consumer pushes at push,
// the producer linking a segment pops at pop. Links are serialized, since each
// one publishes the tail the next one fills, so the ring has one pusher and
// one popper and needs no compare-and-swap. It is empty when the two counters
// are equal and full when they are mailboxSpareSegments apart.
type mailboxSpareRing struct {
	segments [mailboxSpareSegments]atomic.Pointer[mailboxSegment]
	push     atomic.Uint32
	pop      atomic.Uint32
	// head is the sequence of the segment the consumer reads. The consumer
	// stores it each time it moves to the next segment, and a producer that
	// links reads it to count the segments the consumer is behind (see
	// segmentsBehind). It is kept here, next to the counters that producer
	// already reads to take a spare, so counting the backlog reads no cache
	// line a link did not read before. mailboxConsumer.head is not read for it:
	// it shares a cache line with what the turn writes for every message.
	head atomic.Uint64
}

// UnboundedMailbox is a lock-free multi-producer, single-consumer (MPSC) FIFO
// mailbox with no capacity limit. It is the mailbox an actor has when it is
// spawned without WithMailbox.
//
// Many producer goroutines may call Enqueue concurrently; exactly one
// consumer goroutine calls Dequeue. Ordering is FIFO with respect to
// arrival. A send never waits for the actor and is never refused: if producers
// outpace the consumer, memory grows without limit. Apply higher-level
// backpressure if needed.
//
// Messages are stored as values in fixed-size segments, in the manner of the
// segmented array queues of JCTools (MpscUnboundedXaddArrayQueue) and .NET
// (ConcurrentQueue): a send writes into a slot instead of allocating a node.
// The first segment is allocated on the first message, so an actor that never
// receives one pays nothing for it. A segment the consumer has drained is
// rewound in place, so an actor whose backlog never exceeds one segment keeps
// reusing it. A longer backlog links further segments, and each one the
// consumer finishes becomes a spare that a later link reuses.
//
// Construct it with NewUnboundedMailbox.
type UnboundedMailbox struct {
	// tail is the segment producers claim slots in, nil until the first message.
	// Producers read it on every send and replace it when they link a segment.
	//
	// It comes before the consumer's fields on purpose: with those first,
	// BenchmarkTell took a quarter longer on an Apple M1, for the same instructions.
	tail atomic.Pointer[mailboxSegment]
	// The pad puts the consumer's fields on another cache line than tail.
	_ [cacheLineSize - unsafe.Sizeof(uintptr(0))]byte
	mailboxConsumer
}

// mailboxConsumer is the part of an UnboundedMailbox that Dequeue works on.
type mailboxConsumer struct {
	// head is the segment the consumer reads, nil until the first message. The
	// first producer sets it and only the consumer moves it afterwards. It is
	// atomic because IsEmpty may run on a worker that has just given the actor
	// up while the next owner reads.
	head atomic.Pointer[mailboxSegment]
	// spares holds the drained segments kept for the producers that link. The
	// consumer allocates it the first time it moves past a segment, so an actor
	// whose backlog never exceeds one segment pays only the pointer.
	spares atomic.Pointer[mailboxSpareRing]
	// read is the index of the next slot to read in the head segment. Only the
	// consumer writes it; it is atomic for the same reason as head.
	read atomic.Uint32
}

// enforces compilation error
var _ Mailbox = (*UnboundedMailbox)(nil)

// NewUnboundedMailbox returns a new, empty UnboundedMailbox.
func NewUnboundedMailbox() *UnboundedMailbox {
	// The consumer's fields come last, so what follows them keeps the next object off
	// their line.
	padded := new(struct {
		mailbox UnboundedMailbox
		_       [cacheLineSize - unsafe.Sizeof(mailboxConsumer{})]byte
	})
	return &padded.mailbox
}

// Enqueue appends msg to the tail of the mailbox. Safe to call
// concurrently from multiple producers. Always returns nil; the error
// is present to satisfy the Mailbox interface.
func (x *UnboundedMailbox) Enqueue(msg Envelope) error {
	slot := x.claim()
	slot.envelope = msg
	slot.state.Store(uint32(slotReady))
	return nil
}

// Dequeue removes and returns the next message; ok is false when the mailbox is
// empty. Must be called from a single consumer goroutine.
func (x *UnboundedMailbox) Dequeue() (msg Envelope, ok bool) {
	segment := x.head.Load()
	if segment == nil {
		return Envelope{}, false
	}

	for {
		read := x.read.Load()
		if read < uint32(len(segment.slots)) {
			slot := &segment.slots[read]
			switch mailboxSlotState(slot.state.Load()) {
			case slotEmpty:
				x.rewind(segment, read)
				return Envelope{}, false
			case slotAbandoned:
				slot.state.Store(uint32(slotEmpty))
				x.read.Store(read + 1)
				continue
			}

			msg = slot.envelope
			slot.envelope = Envelope{}
			slot.state.Store(uint32(slotEmpty))
			x.read.Store(read + 1)
			return msg, true
		}

		next := segment.next.Load()
		if next == nil {
			x.rewind(segment, read)
			return Envelope{}, false
		}

		x.head.Store(next)
		x.read.Store(0)
		x.spareRing().head.Store(next.sequence.Load())
		x.recycle(segment)
		segment = next
	}
}

// Len returns an approximate number of messages currently in the mailbox.
// Racy with producers and the consumer; use only outside hot paths.
func (x *UnboundedMailbox) Len() int64 {
	segment := x.head.Load()
	if segment == nil {
		return 0
	}

	var count int64
	read := uint64(x.read.Load())
	for segment != nil {
		claimed := min(cursorClaims(segment.cursor.Load()), uint64(len(segment.slots)))
		if claimed > read {
			count += int64(claimed - read)
		}

		segment, read = segment.next.Load(), 0
	}

	return count
}

// IsEmpty reports whether the mailbox currently holds no message ready to be
// read. The result is a racy snapshot. It only loads, so a worker that has just
// given the actor up may call it while the next owner dequeues.
func (x *UnboundedMailbox) IsEmpty() bool {
	segment := x.head.Load()
	if segment == nil {
		return true
	}

	read := x.read.Load()
	for segment != nil {
		for ; read < uint32(len(segment.slots)); read++ {
			switch mailboxSlotState(segment.slots[read].state.Load()) {
			case slotEmpty:
				return true
			case slotReady:
				return false
			}
		}

		segment, read = segment.next.Load(), 0
	}

	return true
}

// Dispose is a no-op for UnboundedMailbox; present for interface compliance.
func (x *UnboundedMailbox) Dispose() {}

// claim reserves the next slot for the calling producer, linking a new
// segment when the tail is full. The caller writes the slot and publishes it
// by storing slotReady.
func (x *UnboundedMailbox) claim() *mailboxSlot {
	for {
		segment := x.tail.Load()
		if segment == nil {
			segment = x.firstSegment()
		}

		if slot := x.claimIn(segment, cursorGeneration(segment.cursor.Load())); slot != nil {
			return slot
		}
	}
}

// claimIn claims one slot of segment for a producer that loaded segment as the
// tail and then read generation from its cursor. It returns nil when the caller
// must load the tail and try again: the segment is no longer the tail, it was
// full and has been extended since, or it was reused between the producer's
// read of generation and its claim.
//
// The tail check comes after the read of generation. A producer may load the
// tail, stall while the consumer finishes the segment and keeps it as the
// spare, and only then read the spare's new generation: its claim would match
// and land in a segment that is not linked into the queue. A segment that is
// still the tail after the read is either the tail of the generation read, or
// was reused since, which the generation check below catches.
func (x *UnboundedMailbox) claimIn(segment *mailboxSegment, generation uint64) *mailboxSlot {
	if x.tail.Load() != segment {
		return nil
	}

	claimed := segment.cursor.Add(1) - 1
	index := cursorClaims(claimed)

	// The segment was reused before the claim: the slot belongs to the new
	// generation, whose consumer must not wait for it.
	if cursorGeneration(claimed) != generation {
		if index < uint64(len(segment.slots)) {
			segment.slots[index].state.Store(uint32(slotAbandoned))
		}
		return nil
	}

	switch {
	case index < uint64(len(segment.slots)):
		return &segment.slots[index]
	case x.claimLink(segment, generation):
		x.link(segment)
	default:
		x.awaitLink(segment, generation)
	}

	return nil
}

// firstSegment installs the mailbox's first segment on the first message, as
// both its head and its tail. The head is set first, so the consumer finds
// every segment from the first one on, however many producers have filled
// before its first turn. A producer that loses the race waits for the winner to
// publish the tail and uses it.
func (x *UnboundedMailbox) firstSegment() *mailboxSegment {
	segment := newMailboxSegment(mailboxFirstSegmentSlots)
	if x.head.CompareAndSwap(nil, segment) {
		x.tail.Store(segment)
		return segment
	}

	for spins := 0; ; spins++ {
		if tail := x.tail.Load(); tail != nil {
			return tail
		}

		if spins == mailboxSpinLimit {
			runtime.Gosched()
			spins = 0
		}
	}
}

// claimLink reports whether the caller links the segment after full: it must
// be the first producer of generation to claim past the end of full. The
// caller's claim matched generation, so full holds more claims than slots in
// it. A segment in that state can be neither rewound, which needs every claim
// read, nor recycled, which needs it linked, so the winner links the tail of
// generation.
//
// The duty is not tied to the first index past the end. A producer that read
// an older generation and claimed after full was rewound into a new one takes
// any index, that one included, and only retries; a segment taken as the spare
// may also come back with such claims past its end. Either way the producers
// whose claims match the generation would otherwise wait for a link nobody
// makes.
func (x *UnboundedMailbox) claimLink(full *mailboxSegment, generation uint64) bool {
	for {
		linked := full.linked.Load()
		if linkedInGeneration(linked, generation) {
			return false
		}

		if full.linked.CompareAndSwap(linked, generation+1) {
			return true
		}
	}
}

// link appends a segment after full, a spare when there is one, and makes it
// the tail. Only the producer that won claimLink for the generation calls it,
// so no two producers link the same segment.
//
// Once the segment is the tail, a producer that finds the consumer
// mailboxYieldSegments or more behind gives up its processor once, with
// runtime.Gosched. A sender that outruns the actor, such as a goroutine
// telling in a loop, otherwise fills segments faster than the actor empties
// them: the spares run out, every link allocates, and the backlog grows until
// the sender stops. The pause costs such a sender one pass through the Go
// scheduler per segment, which is enough for an actor of comparable speed to
// catch up, so the segments in use stay close to the spares.
//
// The pause is not a wait for the actor. It ends when the scheduler resumes
// the goroutine, whatever the actor has done, so a send never blocks on a
// slow or stopped actor and the mailbox stays unbounded. It comes after the
// new tail is published, so no other producer waits for the one that pauses.
// It touches nothing the consumer owns: the actor is still run by one worker
// at a time, and messages keep their order.
//
// The pause is taken by whichever producer links, whoever it is. That
// includes the actor's own turn when it tells itself or replays its stash
// past the spares, although nothing catches up while it pauses: an actor
// telling itself millions of messages from one handler runs about a sixth
// slower for it. Telling those producers apart needs a check on every send,
// which cost the two-actor exchange half a percent when it was tried.
func (x *UnboundedMailbox) link(full *mailboxSegment) {
	next := x.takeSpare()
	if next == nil {
		next = newMailboxSegment(mailboxSegmentSlots)
	}

	sequence := full.sequence.Load() + 1
	next.sequence.Store(sequence)
	full.next.Store(next)
	x.tail.Store(next)

	if x.segmentsBehind(sequence) >= mailboxYieldSegments {
		runtime.Gosched()
	}
}

// segmentsBehind returns how many segments lie between the head, which the
// consumer reads, and the segment numbered tail, which a producer has just
// linked. It is zero while the consumer reads the tail. A linking producer
// calls it. The head's sequence is the one the consumer last published on the
// spare ring, zero before it has finished its first segment; a consumer that
// has moved on since only makes the result too large by the segments it
// finished meanwhile, and one that has already passed the linked segment
// makes it negative.
func (x *UnboundedMailbox) segmentsBehind(tail uint64) int64 {
	ring := x.spares.Load()
	if ring == nil {
		return int64(tail)
	}

	return int64(tail - ring.head.Load())
}

// awaitLink waits while the producer that won claimLink links the segment after full.
// It returns once the tail has moved on, or once full has been reused under a new
// generation, which makes the caller's view of it stale.
func (x *UnboundedMailbox) awaitLink(full *mailboxSegment, generation uint64) {
	for spins := 0; x.tail.Load() == full && cursorGeneration(full.cursor.Load()) == generation; spins++ {
		if spins == mailboxSpinLimit {
			runtime.Gosched()
			spins = 0
		}
	}
}

// rewind restarts segment at its first slot once the consumer has read every
// slot claimed in it. The compare-and-swap succeeds only if no producer has
// claimed a slot since, so the segment is empty and producers continue in it
// under the next generation.
func (x *UnboundedMailbox) rewind(segment *mailboxSegment, read uint32) {
	if read == 0 {
		return
	}

	cursor := segment.cursor.Load()
	if cursorClaims(cursor) != uint64(read) {
		return
	}

	if segment.cursor.CompareAndSwap(cursor, nextGenerationCursor(cursor)) {
		x.read.Store(0)
	}
}

// recycle offers a segment the consumer has left as a spare. A segment that
// is still the tail is left alone: the producer linking its successor has not
// published the new tail yet, and producers still claim slots past its end.
// A segment the spares have no room for is left to the garbage collector.
func (x *UnboundedMailbox) recycle(segment *mailboxSegment) {
	if x.tail.Load() == segment {
		return
	}

	segment.next.Store(nil)
	segment.cursor.Store(nextGenerationCursor(segment.cursor.Load()))
	x.offerSpare(segment)
}

// takeSpare pops the oldest spare segment, or returns nil when there is none.
// Only the producer that links calls it, one link at a time.
func (x *UnboundedMailbox) takeSpare() *mailboxSegment {
	ring := x.spares.Load()
	if ring == nil {
		return nil
	}

	pop := ring.pop.Load()
	if pop == ring.push.Load() {
		return nil
	}

	segment := ring.segments[pop%mailboxSpareSegments].Swap(nil)
	ring.pop.Store(pop + 1)
	return segment
}

// spareRing returns the ring of spares, allocating it on the first call: the
// first time the consumer moves past a segment. Only the consumer calls it.
func (x *UnboundedMailbox) spareRing() *mailboxSpareRing {
	ring := x.spares.Load()
	if ring == nil {
		ring = new(mailboxSpareRing)
		x.spares.Store(ring)
	}

	return ring
}

// offerSpare pushes a drained segment onto the spares and reports whether
// there was room for it. Only the consumer calls it.
func (x *UnboundedMailbox) offerSpare(segment *mailboxSegment) bool {
	ring := x.spareRing()
	push := ring.push.Load()
	if push-ring.pop.Load() == mailboxSpareSegments {
		return false
	}

	ring.segments[push%mailboxSpareSegments].Store(segment)
	ring.push.Store(push + 1)
	return true
}

// linkedInGeneration reports whether linked, a segment's link marker, records
// a link made in generation or in a later one, so that a producer of
// generation must not link. The marker is one more than the generation last
// linked and zero before any link.
//
// A generation is 32 bits and wraps, so the two are compared by their modular
// distance, as sequence numbers are: a generation less than 2^31 behind the
// marker's is older, one less than 2^31 ahead is newer. The producer's
// generation is at most a few behind the marker's, since a producer that
// stalled through 2^31 reuses of one segment is no more plausible than one
// that stalled through the 2^32 it takes to fool the generation check.
func linkedInGeneration(linked, generation uint64) bool {
	if linked == 0 {
		return false
	}

	return int32(uint32(linked-1)-uint32(generation)) >= 0
}

// cursorGeneration returns the reuse generation a segment cursor holds.
func cursorGeneration(cursor uint64) uint64 {
	return cursor >> mailboxGenerationShift
}

// cursorClaims returns the number of slots a segment cursor counts as claimed
// in its generation.
func cursorClaims(cursor uint64) uint64 {
	return cursor & (1<<mailboxGenerationShift - 1)
}

// nextGenerationCursor returns the cursor of a segment reused after cursor: the
// next generation, with no slot claimed.
func nextGenerationCursor(cursor uint64) uint64 {
	return (cursorGeneration(cursor) + 1) << mailboxGenerationShift
}

// newMailboxSegment returns a segment of capacity slots, allocated as one
// object with its storage: mailboxFirstSegmentSlots for an actor's first
// segment, and mailboxSegmentSlots, which any other capacity is rounded to,
// for the segments linked after it.
func newMailboxSegment(capacity int) *mailboxSegment {
	if capacity == mailboxFirstSegmentSlots {
		s := new(struct {
			segment mailboxSegment
			storage [mailboxFirstSegmentSlots]mailboxSlot
		})
		s.segment.slots = s.storage[:]
		return &s.segment
	}

	s := new(struct {
		segment mailboxSegment
		storage [mailboxSegmentSlots]mailboxSlot
	})
	s.segment.slots = s.storage[:]
	return &s.segment
}
