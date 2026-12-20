# Unreleased

## Performance

- **A busy actor keeps its worker while nothing else waits for it.** A turn that has handled its throughput budget of messages used to put the actor back on its worker's queue and wake a parked worker to steal it, even when no other actor was waiting, and the worker then took the same actor straight back. The turn now yields only when another actor or grain is waiting for the worker, in its run-next slot, on its queue or on the shared queue; otherwise it goes on with a new budget. Fairness is unchanged: an actor that waits is still served after at most one budget. On an Apple M1, `BenchmarkTell` goes from about 27 to about 32 million messages per second, and the run uses about a quarter less CPU.
- **`Ask` from outside an actor no longer allocates.** `actor.Ask` and the handler of an ask that arrives over remoting took a reply channel from the pool and never gave it back, so every such ask allocated a channel: 2 allocations and 128 bytes. They now return the channel once the reply is in hand and the timeout was stopped before it fired, the rule `PID.Ask` already followed; a timed-out or cancelled ask still abandons its channel, so a late reply reaches no later ask. On an Apple M1, `BenchmarkAsk` goes from 128 to 0 bytes per request and from about 1.40 to about 1.52 million requests per second.

## Behavior Changes

- **The default mailbox slows a sender that outruns the actor.** A sender that gets more than 32 segments, about a thousand messages, ahead of the actor now gives up its processor once for each further segment it fills, every 32 messages. An actor of similar speed catches up, so the mailbox reuses the segments it keeps instead of allocating new ones. The send still never waits for the actor, and the mailbox is still unbounded: an actor much slower than its senders accumulates messages as before.
  - On an Apple M1, `BenchmarkTell` goes from 13 to 0 bytes allocated per message and from about 570 MB to about 30 MB of memory, at about 35 million messages per second. The benchmark's CPU use rises from about 2.0 to between 2.1 and 2.4 cores, because each such pause wakes a thread.
  - Several senders flooding one actor at once are slowed without the mailbox being contained: `BenchmarkTellParallel`, eight senders to one actor, is 1 to 3% slower.
  - An actor that tells itself, or unstashes, more than about a thousand messages in one handler is paused as well, although it cannot catch up meanwhile: an actor telling itself millions of messages from one handler runs about 17% slower.

An actor still handles one message at a time, and message ordering, settings, errors and event delivery are unchanged.
