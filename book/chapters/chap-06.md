# 6. Mailboxes

## Contents

- [What you will learn](#what-you-will-learn)
- [6.1 The contract](#61-the-contract)
  - [What a mailbox stores](#what-a-mailbox-stores)
- [6.2 The default mailbox](#62-the-default-mailbox)
  - [Claiming and publishing a slot](#claiming-and-publishing-a-slot)
  - [Reusing segments](#reusing-segments)
  - [Generations and stale claims](#generations-and-stale-claims)
- [6.3 Choosing a mailbox](#63-choosing-a-mailbox)
- [6.4 Bounded mailboxes](#64-bounded-mailboxes)
  - [BoundedMailbox: blocking](#boundedmailbox-blocking)
  - [NonBlockingBoundedMailbox: dropping](#nonblockingboundedmailbox-dropping)
- [6.5 Priority mailboxes](#65-priority-mailboxes)
- [6.6 The fair mailbox](#66-the-fair-mailbox)
- [6.7 The segmented mailbox](#67-the-segmented-mailbox)
- [6.8 Stops, restarts and other nodes](#68-stops-restarts-and-other-nodes)
- [6.9 Writing your own mailbox](#69-writing-your-own-mailbox)
- [Guarantees](#guarantees)
- [Implementation details (may change)](#implementation-details-may-change)
- [Behaviours to know](#behaviours-to-know)

## What you will learn

- What the `Mailbox` interface promises, and the stronger contract the dispatcher relies on ([Chapter 7](chap-07.md)).
- How the default mailbox works: a lock-free multi-producer, single-consumer queue of reusable segments that a send fills without allocating.
- How each of the mailboxes is built and what it costs: bounded or not, blocking or dropping, FIFO, priority or fair.
- What a mailbox stores, an `Envelope`, and how it becomes the `ReceiveContext` ([Chapter 8, §8.1](chap-08.md#81-one-object-per-message)) the handler sees.
- What happens to a mailbox when its actor stops, restarts ([Chapter 9, §9.6](chap-09.md#96-the-restart-itself)), or is placed on another node ([Chapter 21, §21.1](chap-21.md#211-placement-with-spawnon)).
- What you must get right to write a mailbox of your own.

## 6.1 The contract

`Mailbox` has five methods (`actor/mailbox.go`): `Enqueue`, `Dequeue`, `IsEmpty`, `Len` and `Dispose`. Its comment asks for "a thread-safe FIFO", but the priority and fair mailboxes are not FIFO, so read that as "the order the mailbox defines".

Only user messages go through the mailbox. `PID.doReceive` sends control messages (`PoisonPill`, `Panicking`, `PausePassivation`, `ResumePassivation`, `PanicSignal`, `Terminated`, `SendDeadletter`) to the separate system queue instead (`isControlMessage` in `actor/pid.go`), which a turn serves first ([Chapter 7, §7.4](chap-07.md#74-the-system-queue)). The async request and response messages used by reentrancy ([Chapter 8, §8.5](chap-08.md#85-reentrancy-requests-that-do-not-block)) stay in the mailbox, so they keep their place relative to user messages.

The two sides of the mailbox run on different goroutines:

- **Producers** are whoever sends. A local `Tell` ([Chapter 5, §5.1](chap-05.md#51-three-ways-to-send)) goes through `PID.deliverTell` in `actor/pid.go`, and every other delivery (an `Ask`, a remote message, an unstashed one ([Chapter 8, §8.4](chap-08.md#84-the-stash))) through `PID.doReceive`. Both put the message in an `Envelope`, call `Enqueue` and run on the sender's goroutine; they differ in where they schedule an idle actor ([Chapter 7, §7.5](chap-07.md#75-the-ready-queue)).
- **The consumer** is the actor's turn. `PID.runTurn` calls `Dequeue` until it is empty or the throughput budget is spent, and `PID.finishOrReclaim` calls `IsEmpty` before releasing the actor (`actor/pid.go`). Successive turns may run on different worker goroutines, but never two at once: the dispatch state hands the actor from one worker to the next ([Chapter 7, §7.2](chap-07.md#72-the-dispatch-state)).

Reading those call sites gives the contract a mailbox has to meet. The interface comment states only the first point:

1. **One consumer at a time, many producers.** Every built-in mailbox is used this way (MPSC).
2. **`Dequeue` reports false when empty, and does not block.** `BoundedMailbox` documents its non-blocking `Dequeue` as what the dispatcher requires.
3. **Once `Enqueue` returns, `IsEmpty` must report the message until it is dequeued.** The producer enqueues first and only then tries to schedule the actor. If that attempt loses because a turn is still running, the message is picked up only because `finishOrReclaim` resets the dispatch state *and then* checks `IsEmpty`. A mailbox whose `IsEmpty` could miss a completed enqueue would leave that message stranded until the next send.
4. **An `Enqueue` error drops the message.** The send (`PID.deliverTell` or `PID.doReceive`) logs the error, and `PID.refuse` reports the message as a dead letter ([Chapter 5, §5.4](chap-05.md#54-dead-letters)) and repays its remote credit share ([Chapter 15, §15.8](chap-15.md#158-flow-control)). The sender is not told: `Tell` has already returned nil, and an `Ask` waits until it times out.

```mermaid
sequenceDiagram
    participant P as Producer
    participant M as Mailbox
    participant S as Dispatch state
    participant T as Turn (worker)
    P->>M: Enqueue(msg)
    P->>S: TrySchedule
    Note over S,T: the turn is still Processing, so TrySchedule loses
    T->>M: Dequeue finds nothing
    T->>S: reset to Idle
    T->>M: IsEmpty
    M-->>T: false (msg is there)
    T->>S: TrySchedule, then TakeForProcessing
    T->>M: Dequeue returns msg
```

Together with the single consumer, a FIFO mailbox gives the ordering guarantee users rely on: **messages from one sender to one receiver are handled in the order they were sent**. Nothing is promised across senders. The guarantee is the mailbox's, so it holds for the FIFO mailboxes only; the priority and fair mailboxes define their own order ([§6.5](#65-priority-mailboxes) and [§6.6](#66-the-fair-mailbox)), and control messages overtake user messages ([Chapter 7, §7.4](chap-07.md#74-the-system-queue)).

`Len` is not on the hot path. The `actor.mailbox.size` metric ([Chapter 12, §12.4](chap-12.md#124-opentelemetry-instruments)) is computed from two counters the actor keeps, one written by producers and one by the turn, on separate cache lines (`PID.observedMailboxSize` in `actor/pid.go`); they are maintained only when metrics are enabled. The interface comment warns that `Len` of the default mailbox walks its segments, and that the walk is longest when the mailbox is saturated.

### What a mailbox stores

A mailbox stores `Envelope` values (`actor/envelope.go`): the message, its sender and the context it was sent with. `Enqueue` takes one and `Dequeue` returns it. The handler never sees it. When the turn takes an envelope out, it fills a `ReceiveContext` from it and gives that to the handler (`ReceiveContext.open` in `actor/receive_context.go`; [Chapter 8, §8.1](chap-08.md#81-one-object-per-message)).

- **An envelope is four words**, because the compiler keeps a struct of up to four words in registers and copies a larger one through memory. The message takes two, the sender one and the context one: a pointer to the `context.Context`, nil for `context.Background`. A send with `context.Background` therefore allocates nothing, and a send with any other context allocates 16 bytes for the copy the pointer refers to (`contextPointer` and `allocateContext`).
- **What only some messages carry travels behind the message.** An `Ask` has a reply channel and a deadline, an async request a correlation ID and a reply address, a remote message a credit share. The runtime puts these in a pooled `routedMessage` around the payload (`actor/routed_message.go`). `Envelope.Message` looks through it, so a mailbox that ranks messages sees the payload.
- **The mailbox owns an envelope from `Enqueue` until `Dequeue` returns it, and not after.** `ReceiveContext.open` recycles the `routedMessage`, so a mailbox must not keep an envelope it has handed over, or read its message.

### One path for every mailbox

`Mailbox` is the only mailbox interface. The built-in mailboxes implement it and so does a user's own. The PID holds one in a field and does not know which kind it is: every send ends in `Mailbox.Enqueue` and every turn starts a message with `Mailbox.Dequeue` (`PID.deliverTell`, `PID.doReceive` and `PID.runTurn` in `actor/pid.go`). What a message costs beyond that depends on the mailbox alone. Akka's dispatcher works the same way: it calls one `enqueue(receiver, envelope)` on the queue the actor has, and registers the actor for execution.

A control message does not reach the mailbox. `PID.deliverTell` leaves it, and any message sent while the actor system is stopping, to `PID.doReceive`, which puts it on the system queue ([Chapter 7, §7.4](chap-07.md#74-the-system-queue)).

## 6.2 The default mailbox

An actor spawned without `WithMailbox` gets an `UnboundedMailbox` (`actor/unbounded_mailbox.go`). `newPID` allocates it together with the PID, which takes less memory than two allocations (`newPIDWithDefaultMailbox` in `actor/pid.go`). It is an ordinary mailbox all the same: `WithMailbox(NewUnboundedMailbox())` gives an actor the same queue, only allocated apart.

It is a multi-producer, single-consumer FIFO queue, but not a linked list. It stores messages in the slots of fixed-size **segments** of 32 (`mailboxSegmentSlots`), in the manner of the segmented array queues of JCTools and .NET's `ConcurrentQueue`. A full segment takes 1536 bytes with 128-byte cache lines, as on arm64, and 1408 with 64-byte ones, a small size class, so the runtime serves a new one from the per-P cache rather than the heap lock a larger segment would take (comment of `mailboxSegmentSlots`). The first segment an actor allocates is smaller, 8 slots (`mailboxFirstSegmentSlots`), a third of that: most actors never hold more than a few messages, and a workload that spawns an actor per message would otherwise pay for a full segment every time. A segment carries its own capacity. A segment allocated after the first is full-size, but the first one is recycled like any other, so a later link may reuse it with its 8 slots (`newMailboxSegment`). All names in this section are in `actor/unbounded_mailbox.go` unless another file is named.

A slot holds the envelope itself (`mailboxSlot`), so a send allocates no node. Every message travels this way, a `Tell`, an `Ask`, a remote message or a stash replay, so there is one queue and one order. Grains have their own copy of this design ([Chapter 14, §14.2](chap-14.md#142-mailboxes)).

The producers' `tail` and the consumer's fields (`mailboxConsumer`) are on separate cache lines. `tail` comes first on purpose: with the consumer's fields first, `BenchmarkTell` took a quarter longer on an Apple M1 for the same instructions.

### Claiming and publishing a slot

A slot has three states (`mailboxSlotState`): `slotEmpty`, `slotReady` and `slotAbandoned`.

- **Claim.** A producer claims the next slot of the tail segment with a fetch-and-add on the segment's `cursor`, which always succeeds, so many senders to one actor never retry each other's claims. It writes the slot and publishes it by storing `slotReady` (`UnboundedMailbox.claim` and `UnboundedMailbox.claimIn`).
- **Grow.** The first producer whose claim lands past the end of a full segment, under the segment's current generation, links the next one, a spare if there is one, and makes it the tail. The other producers past the end wait for that link (`UnboundedMailbox.claimLink`, `UnboundedMailbox.link` and `UnboundedMailbox.awaitLink`).
- **First segment.** It is allocated with the first message, as both head and tail, so an actor that never receives a message holds no segment. Messages that arrive before its first turn are all found from the first segment on (`UnboundedMailbox.firstSegment`).
- **Dequeue.** The consumer reads the slot at its read index. An empty slot means the mailbox is empty; an abandoned one is skipped; a ready one is emptied and returned. At the end of a segment it moves to the next one (`UnboundedMailbox.Dequeue`).
- **IsEmpty** loads slot states from the read index on, and nothing else, so a worker that has just given the actor up may call it while the next owner dequeues (`UnboundedMailbox.IsEmpty`).

Between a claim and its publication the slot is claimed but empty. During that window `Dequeue` and `IsEmpty` see an empty mailbox, and a rewind is refused. Contract point 3 still holds, because the window closes before the send returns, and the producer schedules the actor only after that.

Together these keep the mailbox FIFO. A claim succeeds only in the current tail, slots are claimed in increasing order within a segment, and segments are read in the order they were linked, so the claim order is the delivery order: a producer's messages come out in the order it sent them, and a message whose send returned comes out before any message sent after that. The consumer never reads past a claimed slot whose message is not yet written; it stops there, and skips only abandoned slots, which hold no message.

### Reusing segments

Segments are reused rather than left to the garbage collector, in two ways.

```mermaid
stateDiagram-v2
    [*] --> Tail: the first message, a link, or the spares
    Tail --> Tail: rewind, generation + 1
    Tail --> Drained: a successor is linked and the consumer reads every slot
    Drained --> Spare: recycle, generation + 1
    Drained --> Collected: the spare ring is full
    Spare --> Tail: the next link takes it, oldest first
```

- **Rewinding.** When the consumer has read every slot claimed in its segment, it restarts the segment at slot 0 with a compare-and-swap on the cursor, which succeeds only if no producer has claimed a slot since. An actor whose backlog never exceeds one segment keeps reusing it (`UnboundedMailbox.rewind`).
- **Senders that outrun the actor.** Every segment carries a `sequence`, zero for the first and one more than its predecessor's for a linked one, whether new or a spare. The producer that links a segment writes it, and the distance from the head's to the one it has just linked is how many segments the consumer is behind (`UnboundedMailbox.segmentsBehind`). The producer does not read the head's from the head segment: the mailbox's head pointer shares a cache line with what the turn writes for every message. The consumer instead publishes the sequence of its head on the spare ring each time it moves to the next segment (`mailboxSpareRing.head`, stored in `UnboundedMailbox.Dequeue`), next to the counters a linking producer already reads to take a spare; the ring is therefore allocated the first time the consumer moves past a segment (`UnboundedMailbox.spareRing`). At `mailboxYieldSegments`, which is the number of spares, 32 segments or about a thousand messages, that producer gives up its processor once with `runtime.Gosched` (`UnboundedMailbox.link`). Whichever producer links takes the pause, whoever it is. That includes the actor's own turn when it tells itself or replays its stash past the spares (`PID.unstashAll` in `actor/stash.go`), although nothing catches up while it pauses: an actor telling itself millions of messages from one handler runs about a sixth slower for it. Telling those producers apart needs a check on every send, which cost the two-actor exchange half a percent when it was tried; pausing only when the consumer had moved since the previous link avoided that check but made eight senders flooding one actor slower and no longer slowed a sender for a blocked actor. At that backlog every spare is linked, so each further link allocates a segment for the garbage collector, and the mailbox of an actor whose senders outrun it grows until they stop: a goroutine telling one actor in a loop took the process to several hundred megabytes. The pause costs such a sender one pass through the Go scheduler per 32 messages, enough for an actor of comparable speed to catch up, so the segments in use stay the spares. It is not a wait for the actor. It ends when the scheduler resumes the goroutine, whatever the actor has done, so a send never blocks on a slow or stopped actor and the mailbox stays unbounded. It comes after the new tail is published, so no other producer waits for the one that pauses, and it touches nothing the consumer owns: the single consumer and the FIFO order are as before (`TestUnboundedMailboxSendersOutrunningTheActor` in `actor/unbounded_mailbox_test.go`). The count is a snapshot: a consumer that has moved on since the producer linked makes it too large by the segments finished meanwhile.
- **The spares.** A segment the consumer has finished is pushed onto a ring of spares, up to `mailboxSpareSegments` (32), and the next links take them oldest first (`UnboundedMailbox.recycle`, `UnboundedMailbox.offerSpare` and `UnboundedMailbox.takeSpare`). There is one pusher, the consumer, and one popper, the producer whose link publishes the tail the next link fills, so the ring needs no compare-and-swap. A single spare let a backlog deeper than two segments drop all but one of the segments it drained, so a busy actor allocated a segment every few dozen messages; the ring keeps an actor under steady load off the garbage collector and bounds what it retains to 32 segments, 48 KiB (`mailboxSpareSegments`; `TestUnboundedMailboxKeepsSeveralSpares` and `TestUnboundedMailboxSteadyBacklogAllocatesNothing` in `actor/unbounded_mailbox_test.go`). The ring itself is allocated by the consumer the first time it offers a spare, so an actor whose backlog never exceeds one segment pays only a pointer for it. A segment that is still the tail is not recycled: its successor is linked but not yet published as the tail, and producers that land past its end are still waiting on it. A segment the full ring has no room for is left to the garbage collector.

### Generations and stale claims

Reuse is made safe by a **generation** in the high 32 bits of the cursor (`mailboxGenerationShift`), which both kinds of reuse increment. A producer reads the generation before it claims. If the claim comes back with another generation, the segment was reused in between: the producer marks the slot it claimed in the new generation `slotAbandoned`, so the consumer skips it instead of waiting for it, and tries again (`UnboundedMailbox.claimIn`). A producer waiting for the link of a full segment also stops waiting when the generation changes, since the segment may have become the tail again (`UnboundedMailbox.awaitLink`).

The generation alone is not enough. A producer may load the tail, stall while the consumer finishes that segment and keeps it as the spare, and only then read the generation, which is the spare's new one: its claim would match, and its message would land in a segment that is not linked into the queue. So after reading the generation, a producer checks that the segment is still the tail, and loads the tail again if not (`UnboundedMailbox.claimIn`). A segment that passes the check is either the tail of the generation read, or is reused before the claim, which the generation check catches; one that is linked past before the claim is full, so the claim lands past its end.

A stale claim also consumes an index of the new generation, and that index can be the first one past the end: the stalled producer's claim lands after the segment was rewound and filled again, or in a spare that comes back to the queue with claims past its end. So the link is not the duty of whoever lands on the first index past the end, which may be a stale claim that only retries. It is taken by the first producer past the end whose claim matches the generation, with a compare-and-swap on the segment's `linked` marker, which holds one more than the last generation linked (`UnboundedMailbox.claimLink`). A generation is 32 bits and wraps, so the marker is compared with the generation by modular distance, as sequence numbers are, not by order (`linkedInGeneration`; `TestUnboundedMailboxLinksAfterGenerationWrap` in `actor/unbounded_mailbox_test.go`). A claim that matches the generation past the end means the segment holds more claims than slots, so it can be neither rewound, which needs every claim read, nor recycled, which needs it linked: the winner links the tail it claimed in. Tying the duty to the first index past the end wedged the mailbox, because the producers past the end waited for a link the stale claim never made (`TestUnboundedMailboxStaleClaimOnTheLinkingIndex` and `TestUnboundedMailboxLinksPastASpareFullOfStaleClaims` in `actor/unbounded_mailbox_test.go`).

### The linked queue

Two places need many queues that are mostly empty: the stash of an actor ([Chapter 8, §8.4](chap-08.md#84-the-stash)) and the per-sender queues of the fair mailbox ([§6.6](#66-the-fair-mailbox)). They use `linkedQueue` (`actor/linked_queue.go`), which holds one node when it is empty. It is Vyukov's node-based multi-producer, single-consumer queue: a producer swaps its node in as the tail and links the previous tail to it. It is not a `Mailbox` and cannot be passed to `WithMailbox`. Its nodes come from sharded rings of spares and go back to the ring they came from (`envelopeNodeRings` in `actor/envelope_node.go`; `spareRing` in `actor/spare_ring.go`). They are not in a `sync.Pool`, because one goroutine takes a node and another gives it back, and a `sync.Pool` then moves it between processors for nearly every message.

## 6.3 Choosing a mailbox

| Mailbox | Capacity | When full | Order | Producer cost | `Dispose` |
|---|---|---|---|---|---|
| `UnboundedMailbox`, the default | unbounded, 32-slot segments | n/a | FIFO | one atomic add, a new segment every 32 messages unless a spare exists; a sender more than 32 segments ahead of the actor yields its processor once per segment | no-op |
| `UnboundedSegmentedMailbox` | another name for `UnboundedMailbox` ([§6.7](#67-the-segmented-mailbox)) | | | | |
| `UnboundedFairMailbox` | unbounded | n/a | FIFO per sender, round-robin across senders | map lookup per message | no-op |
| `UnboundedPriorityMailBox` | unbounded | n/a | priority; ties unspecified | mutex and heap push | no-op |
| `UnboundedStablePriorityMailbox` | unbounded | n/a | priority; ties in arrival order | lock-free push | no-op |
| `BoundedMailbox` | rounded up to a power of two | **blocks a local sender**; a remote message gets `ErrMailboxFull` and is dead-lettered ([Chapter 5, §5.4](chap-05.md#54-dead-letters)) | FIFO | spin until a slot frees (local); retry a lost slot race, refuse a full ring (remote) | every later send fails |
| `NonBlockingBoundedMailbox` | rounded up to a power of two, at least 2 | `ErrMailboxFull`, message dead-lettered | FIFO | lock-free | no-op |
| `BoundedPriorityMailbox` | exactly `capacity` | `ErrMailboxFull`, message dead-lettered | priority; ties unspecified | lock-free | no-op |
| `BoundedStablePriorityMailbox` | exactly `capacity` | `ErrMailboxFull`, message dead-lettered | priority; ties in arrival order | lock-free | no-op |

Every mailbox is passed as a value to `WithMailbox`, or to `WithFuncMailbox` for function actors (`actor/func_actor.go`; spawning is in [Chapter 4, §4.1](chap-04.md#41-the-spawn-entry-points)). Each actor needs its own instance: two actors sharing one would be two consumers on a single-consumer queue.

## 6.4 Bounded mailboxes

### BoundedMailbox: blocking

`BoundedMailbox` is a fixed ring of slots after Dmitry Vyukov's bounded queue, like `NonBlockingBoundedMailbox` below, written in GoAkt (`actor/bounded_mailbox.go`). Every slot carries a position. A producer claims a slot with a compare-and-swap on `enqueuePos` when the slot's position equals its own, writes the message, and publishes it by storing the position plus one (`BoundedMailbox.claim`). The consumer reads the slot, then hands it to the producer that comes one lap later (`BoundedMailbox.Dequeue`).

A slot holds the envelope, so nothing is allocated per message. A slot is 64 bytes, one cache line, so the ring costs 64 bytes per message of capacity from the moment it is created (`boundedSlot`).

- **The capacity is rounded up to a power of two**, with a minimum of two. `NewBoundedMailbox(10)` holds 16 messages.
- **A producer that loses a slot yields before it retries.** Retrying at once makes many senders fight over `enqueuePos`, and a send then takes several times longer.
- **A full mailbox blocks a local sender.** The send loops with `runtime.Gosched()` until a slot frees (`BoundedMailbox.claim`). The sender's goroutine stays busy for that whole time. When the sender is another actor, that goroutine is a dispatcher worker, and it is not available to run any actor, including, possibly, the one it is waiting for. Before it waits, `claim` therefore asks the envelope's sender for the worker running its turn (`PID.currentWorker`), and hands the actor in that worker's run-next slot to another worker: the slot may hold the very actor whose mailbox is full. A forwarded message carries its first sender and not the forwarding actor, so what a `Forward` holds up waits for the dispatcher's watchdog instead ([Chapter 7, §7.5](chap-07.md#75-the-ready-queue)).
- **`Dispose` is final.** After it, every send fails with `ErrMailboxDisposed`, those already waiting for room included.

**Remote messages** never wait. A message that arrived over remoting, by tell or by ask, is marked as remote (`Envelope.fromRemote`, called by `actorSystem.handleRemoteTellHeld` and `actorSystem.handleRemoteAsk` in `actor/actor_system.go`). A stashed or forwarded message loses the mark (`envelopeOf` in `actor/envelope.go`), since an actor's own turn enqueues it. Such a message retries a slot race lost to another producer like any other, and returns `ErrMailboxFull` only when the slot is taken and the length is at the capacity. `PID.refuse` dead-letters the message and repays its credit share ([Chapter 15, §15.8](chap-15.md#158-flow-control)); a refused ask is answered by its own timeout, as on a `NonBlockingBoundedMailbox`. The reason is the producer: for a remote message it is the connection's inbound dispatcher (the read goroutine or its drainer), and a send that spun there would stop the lane for every receiver sharing it, asks and keepalives included, until the slow actor's mailbox drained. The mark is not `remoteHold`: a chunked message or a lease-less path delivers without a hold.

`Dequeue` never waits. A slot that a producer has claimed and not yet published counts in `Len` while `Dequeue` still finds nothing; the turn retries, as for `NonBlockingBoundedMailbox` below.

### NonBlockingBoundedMailbox: dropping

`NonBlockingBoundedMailbox` is Dmitry Vyukov's bounded queue, written in GoAkt (`actor/non_blocking_bounded_mailbox.go`). Every cell carries a sequence number. A producer claims a cell by advancing `enqueuePos` with a compare-and-swap when the cell's sequence equals the position, then stores the message and publishes it by advancing the sequence. When the cell still holds an unconsumed message, the sequence is behind the position, and `Enqueue` returns `ErrMailboxFull` instead of waiting. The consumer does the mirror image (`NonBlockingBoundedMailbox.Dequeue`).

The capacity is rounded up to a power of two, with a floor of two, so a position maps to a cell with a mask (`nextPowerOfTwo`). `Len` is the difference between the two positions, and `IsEmpty` is `Len() == 0`. A producer that has claimed a cell but not yet published it counts in `Len` while `Dequeue` still finds nothing. The turn then sees "not empty" and "nothing to take" at the same time; `finishOrReclaim` keeps the actor scheduled, and the turn retries until the message is published or its budget runs out.

## 6.5 Priority mailboxes

A `PriorityFunc` is `func(msg1, msg2 any) bool`, and returning true means `msg1` goes first (`priorityHeap.less` in `actor/priority_heap.go`). In the three intake-based mailboxes it is called on the consumer's goroutine, during `Dequeue`, for every comparison the heap makes. In `UnboundedPriorityMailBox` it also runs on the sender's goroutine, because `Enqueue` pushes into the heap under the mutex. It receives every message that enters the mailbox, including the reentrancy messages from [§6.1](#61-the-contract), so it must handle types it does not know.

All four hold their messages in a `priorityHeap`, a binary heap of envelopes (`actor/priority_heap.go`). It sifts a typed slice rather than going through `container/heap`, which would box every message into an interface, so a message costs an allocation only when the slice grows. There are two designs around it:

- **UnboundedPriorityMailBox** pushes into the heap under a mutex (`UnboundedPriorityMailBox.Enqueue` and `UnboundedPriorityMailBox.Dequeue` in `actor/unbounded_priority_mailbox.go`). A binary heap is not stable, so messages the function ranks equally come out in no particular order. Its comment says so, and recommends the stable variant when ties must keep their order.
- **The other three** split producers from the heap. Producers enqueue in an `UnboundedMailbox`, the *intake*. `Dequeue` moves the messages waiting there to a heap only the consumer touches, in the order they arrived, and takes the first one out (`priorityHeap.take`). It moves no more messages than the length counted when it started, so producers that keep sending cannot hold it there. Producers never contend with the consumer.

The heap gives each message an increasing sequence number, and the stable variants use it to break ties (`priorityHeap.less`). Deciding a tie takes two calls to the priority function, one in each direction.

The bounded variants admit a message by incrementing the length first and undoing it if that exceeds the capacity (`BoundedPriorityMailbox.Enqueue` in `actor/bounded_priority_mailbox.go`). Unlike the ring-based mailboxes, their capacity is exact. `UnboundedStablePriorityMailbox` and the bounded variants all increment the length before the message enters the intake, so briefly `IsEmpty` is false while the intake is still empty. That is the same harmless retry as in [§6.4](#64-bounded-mailboxes).

Priority is decided only among messages already in the mailbox when the turn takes one: a high-priority message that arrives later still has to wait for the message being handled.

## 6.6 The fair mailbox

`UnboundedFairMailbox` gives every sender its own sub-queue and serves the senders in turn, so a chatty sender cannot starve the others (`actor/unbounded_fair_mailbox.go`):

- The sender key is the sender's ID (`deriveSenderKey`). Every package-level `actor.Tell` and `actor.Ask` comes from NoSender, so all of them share one sub-queue.
- Each sub-queue is a `linkedQueue` ([§6.2](#the-linked-queue)). A sender becomes *active*, and joins a lock-free queue of active senders, when a producer enqueues a message and finds it inactive (`UnboundedFairMailbox.Enqueue`).
- `Dequeue` takes the next active sender, pops one of its messages, and puts the sender back at the end of the active queue if it has more (`UnboundedFairMailbox.finalizeSender`).

`finalizeSender` handles the race where a sender's last message is taken just as a new one arrives. It marks the sender inactive, then checks the pending count again, and re-activates it if a message slipped in between. A sender also stays active when `Dequeue` finds a message that its producer is still linking, or nothing would bring the actor back to it (`TestUnboundedFairMailboxKeepsASenderWithAMessageBeingLinked` in `actor/unbounded_fair_mailbox_test.go`).

`IsEmpty` and `Len` read one total counter, which producers increment before the sender is activated, so `IsEmpty` can be false for a moment while `Dequeue` has no active sender and finds nothing; the turn retries, as in [§6.4](#64-bounded-mailboxes).

Nothing removes a sender's sub-queue, so the mailbox keeps one per distinct sender for as long as it lives. An idle sub-queue holds no message. The type's comment warns about this (`UnboundedFairMailbox`).

## 6.7 The segmented mailbox

`UnboundedSegmentedMailbox` is another name for `UnboundedMailbox`, and `NewUnboundedSegmentedMailbox` returns one (`actor/unbounded_segmented_mailbox.go`). It was a queue of its own until the default mailbox took over its design, and the name stays for the code that asks for it.

## 6.8 Stops, restarts and other nodes

**Stop.** Every stop ends in `PID.reset` (`actor/pid.go`), through `PID.doStop`. A turn hands out user messages only while the actor can handle them: running, not stopping, not suspended, and with no failure awaiting a supervision decision ([Chapter 9, §9.2](chap-09.md#92-from-a-failure-to-a-decision); `PID.handlesUserMessages`). A stopping actor therefore leaves its queued messages in the mailbox. On a terminal stop they are abandoned with the PID, and none of them becomes a dead letter; `reset` zeroes the two counters behind `actor.mailbox.size` and disposes of the mailbox. Remote messages among them hold flow-control credit, which `reset` returns to their peers through the actor's hold registry ([Chapter 17, §17.9](chap-17.md#179-the-remote-hold-registry)).

**Restart.** A restart reuses the same PID and the same mailbox ([Chapter 4, §4.7](chap-04.md#47-looking-up-killing-and-restarting-by-name)), and keeps the messages in it:

- The message in flight when the restart begins finishes on the old incarnation. The turn then stops handing out user messages, as for any stop, and `restartSubtree` waits until no worker holds the actor before it re-initializes it (`actor/pid.go`).
- When the stop belongs to a restart, `reset` does not dispose of the mailbox and keeps the two counters behind `actor.mailbox.size`. That matters for `BoundedMailbox`, whose `Dispose` is final (`actor/bounded_mailbox.go`).
- The new incarnation handles the queued messages after its `PostStart`.

A `Tell` sent while the actor is down for the restart returns `ErrDead`, because the actor is not running (`PID.tell` in `actor/pid.go`).

**Other nodes.** A mailbox is a Go value and does not travel ([Chapter 17, §17.6](chap-17.md#176-actor-lifecycle-and-query-handlers) for the remote spawn handler; [Chapter 21, §21.3](chap-21.md#213-what-relocates) for relocation). The remote spawn request has no field for it (`RemoteSpawnRequest` in `protos/internal/remoting.proto`), and neither has the record relocation rebuilds an actor from (`actorSystem.wireSpawnOptions` in `actor/spawn.go`). An actor that `SpawnOn` places on another node, that `Spawn` creates there through `WithHostAndPort`, or that relocation re-creates after its node left, runs on the default mailbox, whatever `WithMailbox` said.

## 6.9 Writing your own mailbox

A custom mailbox is passed to `WithMailbox` like the built-in ones. From [§6.1](#61-the-contract), it must:

1. Accept concurrent `Enqueue` calls and assume one `Dequeue` caller at a time, possibly a different goroutine each turn. Publish its state with atomics or a lock, never with plain fields shared across turns.
2. Report false from `Dequeue` when empty, without blocking.
3. Never let `IsEmpty` return true for a message whose `Enqueue` has returned and that has not been dequeued.
4. Return every envelope it was given once, as it is, and keep nothing of it afterwards: the runtime recycles what it refers to.
5. Treat an `Enqueue` error as "drop this message": the actor turns it into a dead letter.
6. Make `Dispose` safe to call on every stop, including the one inside a restart, after which the same mailbox is used again.

## Guarantees

| Statement | Enforced by |
|---|---|
| The default spawn uses an `UnboundedMailbox`; `WithMailbox` replaces it | `TestUnboundedMailboxDefaultSpawnUsesIt` in `actor/unbounded_mailbox_test.go` |
| The default mailbox is FIFO across segments and with many concurrent producers, whatever kinds of message are mixed | `TestUnboundedMailboxFIFOOrder`, `TestUnboundedMailboxConcurrentProducers` and `TestUnboundedMailboxTellsAndAsksKeepOrder` in `actor/unbounded_mailbox_test.go` |
| A slot that has been read keeps no reference to its message | `TestUnboundedMailboxTakeClearsTheSlot` in `actor/unbounded_mailbox_test.go` |
| An envelope sent with `context.Background` allocates nothing, and one sent with another context allocates once | `TestEnvelope` in `actor/envelope_test.go` |
| The fields producers read are a cache line away from those the consumer writes, and an actor with its default mailbox fits the 576-byte size class | `TestUnboundedMailboxSeparatesProducersFromTheConsumer` in `actor/unbounded_mailbox_test.go` |
| The first segment appears with the first message, and messages that fill several segments before the first turn all come out | `TestUnboundedMailboxAllocatesFirstSegmentOnFirstMessage`, `TestUnboundedMailboxBacklogBeforeFirstTurn` and `TestUnboundedMailboxFirstSegmentRaceKeepsWinner` in `actor/unbounded_mailbox_test.go` |
| The first segment holds 8 slots, a linked one 32, and a full segment fits the 1536-byte size class and a first segment the 512-byte class | `TestUnboundedMailboxReusesSpareSegment` and `TestUnboundedMailboxSegmentFitsTheSizeClass` in `actor/unbounded_mailbox_test.go` |
| A drained segment is rewound, never past a claimed slot; a finished one becomes the spare the next link takes, unless it is still the tail | `TestUnboundedMailboxRewindsDrainedSegment`, `TestUnboundedMailboxDoesNotRewindPastAClaim`, `TestUnboundedMailboxReusesSpareSegment` and `TestUnboundedMailboxRecycleSkipsSegmentStillTail` in `actor/unbounded_mailbox_test.go` |
| A claim under a stale generation is abandoned and skipped, and a producer waiting on a reused segment stops waiting | `TestUnboundedMailboxStaleClaimIsAbandoned`, `TestUnboundedMailboxStaleClaimPastTheEnd` and `TestUnboundedMailboxAwaitLinkReturns` in `actor/unbounded_mailbox_test.go` |
| A producer claims nothing in a segment that is no longer the tail, such as the spare, even when it read the spare's current generation | `TestUnboundedMailboxClaimRefusesSegmentNoLongerTail` in `actor/unbounded_mailbox_test.go` |
| The default mailbox keeps several spare segments, never more than 32, and a steady backlog allocates nothing | `TestUnboundedMailboxKeepsSeveralSpares`, `TestUnboundedMailboxDropsSparesBeyondTheCap` and `TestUnboundedMailboxSteadyBacklogAllocatesNothing` in `actor/unbounded_mailbox_test.go` |
| Segments are numbered in link order, a reused spare included, and the distance from the head counts the segments the consumer is behind | `TestUnboundedMailboxSegmentsBehind` in `actor/unbounded_mailbox_test.go` |
| A producer gives up its processor once it links past the spares, and not while they cover the backlog | `TestUnboundedMailboxPausesPastTheSpares` in `actor/unbounded_mailbox_test.go` |
| Senders that link past the spares never wait for a blocked actor, and once it runs again, with the senders still telling, the actor handles one message at a time, each sender's in order, and all of them | `TestUnboundedMailboxSendersOutrunningTheActor` in `actor/unbounded_mailbox_test.go` |
| A stale claim on the linking index does not wedge the mailbox, and one producer per generation links | `TestUnboundedMailboxStaleClaimOnTheLinkingIndex`, `TestUnboundedMailboxLinksPastASpareFullOfStaleClaims`, `TestUnboundedMailboxLinksPastADelayedLinker` and `TestUnboundedMailboxClaimLink` in `actor/unbounded_mailbox_test.go` |
| The link marker is compared by modular distance, so a segment still links after its generation wraps to zero | `TestUnboundedMailboxLinkedInGeneration` and `TestUnboundedMailboxLinksAfterGenerationWrap` in `actor/unbounded_mailbox_test.go` |
| `NonBlockingBoundedMailbox` rounds its capacity to a power of two and returns `ErrMailboxFull` when full | `TestNonBlockingBoundedMailbox` in `actor/non_blocking_bounded_mailbox_test.go` |
| The bounded priority mailboxes return `ErrMailboxFull` when full | `TestBoundedPriorityMailbox` in `actor/bounded_priority_mailbox_test.go` |
| The stable priority mailboxes keep arrival order among equal priorities, and the heap keeps nothing of a message that has left | `TestUnboundedStablePriorityMailbox` in `actor/unbounded_stable_priority_mailbox_test.go`; `TestBoundedStablePriorityMailbox` in `actor/bounded_stable_priority_mailbox_test.go`; `TestPriorityHeap` in `actor/priority_heap_test.go` |
| The fair mailbox keeps each sender's order and starves no sender | `TestUnboundedFairMailboxPreservesPerSenderOrdering` and `TestUnboundedFairMailboxNoStarvation` in `actor/unbounded_fair_mailbox_test.go` |
| A restart keeps the mailbox: queued messages reach the new incarnation, and a `BoundedMailbox` still accepts messages | `TestRestartKeepsMailbox` in `actor/pid_test.go` |
| A full `BoundedMailbox` refuses a remote message with `ErrMailboxFull` and never refuses one while it has room; a local sender still blocks | `TestBoundedMailboxEnqueueRemoteMessage`, `TestBoundedMailboxEnqueueRemoteUnderContention` and `TestBoundedMailboxEnqueueBlocksLocalSender` in `actor/bounded_mailbox_test.go` |
| A `BoundedMailbox` allocates nothing per message and loses nothing under concurrent producers; `Dispose` releases waiting senders | `TestBoundedMailboxStoresTheEnvelope`, `TestBoundedMailboxConcurrentProducers` and `TestBoundedMailboxDisposeUnblocksSenders` in `actor/bounded_mailbox_test.go` |
| A send from a turn hands the actor in the worker's run-next slot off before it waits for room in a full `BoundedMailbox`, and only then | `TestBoundedMailboxEnqueueFromATurn` in `actor/bounded_mailbox_test.go`; `TestSendFromATurnHandsOffBeforeWaitingForRoom` in `actor/pid_test.go` |
| The overflow of a remote tell or ask is dead-lettered, and a full `BoundedMailbox` does not stall the connection's lane | `TestDoReceiveRefusesRemoteOverflowOnBoundedMailbox` in `actor/pid_test.go`; `TestHandleRemoteAskRefusesOverflowOnBoundedMailbox` in `actor/actor_system_test.go`; `TestRemoteTellFullBoundedMailboxKeepsLaneAlive` in `actor/remote_server_test.go` |

## Implementation details (may change)

- The default mailbox: its 8-slot first segment and 32-slot segments, rewinding, the ring of 32 spares, the generation scheme, the spin limit of a producer waiting for a link (`mailboxSpinLimit`), and its place in the PID's allocation.
- What an `Envelope` holds besides its `Message`, and its size.
- The lock-free intake in front of the priority heaps.

## Behaviours to know

| Behaviour | Source |
|---|---|
| An actor on the default mailbox holds no segment until its first message, which allocates an 8-slot one. A backlog that outgrows it links full segments. The consumer recycles every segment it finishes, the first one included, and keeps up to 32 as spares, so an actor retains at most about 48 KiB after a backlog has passed | `mailboxFirstSegmentSlots`, `mailboxSegmentSlots` and `mailboxSpareSegments` in `actor/unbounded_mailbox.go` |
| A message refused by a full bounded mailbox becomes a dead letter ([Chapter 5, §5.4](chap-05.md#54-dead-letters)); `Tell` still returns nil | `PID.deliverTell`, `PID.doReceive` and `PID.refuse` in `actor/pid.go` |
| `BoundedMailbox` blocks a local sender, and a sending actor's worker with it | `BoundedMailbox.claim` in `actor/bounded_mailbox.go` |
| A full `BoundedMailbox` refuses a remote message with `ErrMailboxFull` instead of blocking the connection's inbound dispatcher; the overflow is dead-lettered, its credit repaid, and an ask to a sibling on the same lane still answers; a remote message is never refused while the mailbox has room, whatever the contention; a local sender still blocks | `BoundedMailbox.claim` in `actor/bounded_mailbox.go`; `PID.refuse` in `actor/pid.go`; `playground/issue-1453` |
| `BoundedMailbox` and `NonBlockingBoundedMailbox` round the capacity up to a power of two | `NewBoundedMailbox` in `actor/bounded_mailbox.go`; `nextPowerOfTwo` in `actor/non_blocking_bounded_mailbox.go` |
| `NonBlockingBoundedMailbox` reports full when the cell at the producer's position still holds a message the consumer has taken but not yet released, so it can refuse a message while the consumer is mid-`Dequeue` | `NonBlockingBoundedMailbox.Enqueue` in `actor/non_blocking_bounded_mailbox.go` |
| Messages queued when an actor stops are abandoned, not dead-lettered; a restart keeps them. User messages also wait, without being lost, while the actor is suspended or a failure awaits a supervision decision | `PID.handlesUserMessages` and `PID.reset` in `actor/pid.go` |
| `WithMailbox` has no effect on an actor placed on another node or relocated ([Chapter 21, §21.1](chap-21.md#211-placement-with-spawnon)) | `actorSystem.SpawnOn` in `actor/spawn.go` |
| The fair mailbox keeps a sub-queue per distinct sender for its whole life | `UnboundedFairMailbox.Enqueue` in `actor/unbounded_fair_mailbox.go` |
| A priority function sees the reentrancy messages too | `isControlMessage` in `actor/pid.go` |
