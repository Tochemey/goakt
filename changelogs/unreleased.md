## Performance

- **A `Tell` to an actor with a custom mailbox wakes it as cheaply as on the default mailbox.** A `Tell` from a message handler schedules an idle actor on the sending worker, which runs it as soon as the handler returns. Only actors on the default mailbox got this; a `Tell` to an actor spawned with `WithMailbox` woke another worker for each message, as an `Ask` does. It now takes the same path whatever the mailbox. Streams use it too, since their stages run on `BoundedMailbox` and `UnboundedMailbox`. On an Apple M1, a round trip between two actors on `UnboundedMailbox` goes from about 660 to about 260 nanoseconds, the time the default mailbox takes. An actor that floods another one on `UnboundedMailbox` from a single message handler is about 2% slower, 82 nanoseconds per message instead of 80.
- **`BoundedMailbox` no longer allocates per message, and a `Tell` to it takes about half the time.** It stores each message in its ring as values, as the default mailbox does, where it used to keep one `ReceiveContext` of 144 bytes per message. On an Apple M1, a `Tell` goes from about 74 to about 39 nanoseconds, a `Tell` from several goroutines from about 92 to about 32, a round trip between two actors from about 780 to about 240, and an `Ask` from about 715 to about 657. In exchange the ring takes 64 bytes per message of capacity when the mailbox is created, instead of 24. With `Ask` calls spread over 1,024 actors that each have a mailbox of 1,024 messages, an `Ask` is about 5% slower.

## Behavior Changes

- **On a busy system, a custom mailbox now trades tail latency for throughput, as the default mailbox does.** An actor woken by a `Tell` from a handler runs next on the same worker, ahead of actors that were already waiting. With 256 requests in flight through chains of actors and every worker busy, `UnboundedMailbox` handles about 48% more requests and the median latency goes from about 390 to about 27 microseconds, but the 99th percentile goes from about 0.5 to about 4 milliseconds.
- **A handler that waits for room in a full `BoundedMailbox` first gives up the actor it woke.** The actor whose mailbox is full may be queued on the very worker the waiting handler occupies. `Tell`, `Ask` and `Forward` now pass it to another worker before they wait. The send still blocks until there is room.
- **`BoundedMailbox.Enqueue` returns `ErrMailboxDisposed` after `Dispose`.** It used to return the error of the queue library it was built on.
- **`BoundedMailbox.Dequeue` reuses the `ReceiveContext` it returns.** It is valid until the next `Dequeue`. This only concerns code that calls `Dequeue` itself.
- **The smallest `BoundedMailbox` holds two messages.** A capacity of one is rounded up to two.

## Dependencies

- `github.com/Workiva/go-datastructures` is no longer a dependency. Only `BoundedMailbox` used it.
