## Breaking Changes

- **`Mailbox` takes and returns an `Envelope` instead of a `*ReceiveContext`.** This only concerns applications that have a mailbox of their own. An `Envelope` holds a message with its sender and context; a mailbox stores it and returns it as it is, and reads the message with `Message()` if it has to. Handlers still receive a `ReceiveContext`. The two methods become:

  ```go
  Enqueue(msg Envelope) error
  Dequeue() (msg Envelope, ok bool) // ok is false when the mailbox is empty
  ```

## Performance

- **An actor sends and processes messages the same way whatever its mailbox.** The path the default mailbox had to itself now serves every mailbox, a mailbox of your own included. A `Tell` from a message handler schedules an idle actor on the sending worker, which runs it as soon as the handler returns, where a `Tell` to an actor spawned with `WithMailbox` used to wake another worker for each message, as an `Ask` does. Streams use it too, since their stages run on `BoundedMailbox` and `UnboundedMailbox`.
- **`UnboundedMailbox` is now the default mailbox itself, and `UnboundedSegmentedMailbox` is another name for it.** Passing either to `WithMailbox` used to select another, slower queue. On an Apple M1, a `Tell` to them goes from about 85 and about 115 to about 30 nanoseconds.
- **A `Tell` to most other mailboxes is faster too, and allocates nothing.** On an Apple M1, in nanoseconds: `BoundedMailbox` from about 84 to about 35, `NonBlockingBoundedMailbox` from about 54 to about 26, `UnboundedPriorityMailBox` from about 267 to about 170 and `BoundedPriorityMailbox` from about 138 to about 100. The two stable priority mailboxes take the same time as before, and `UnboundedFairMailbox` about 4% longer. `BoundedMailbox`, `UnboundedSegmentedMailbox` and `UnboundedPriorityMailBox` used to leave about 144 bytes per message to the garbage collector.
- **`BoundedMailbox` takes 64 bytes per message of capacity when it is created, instead of 24.** It stores its messages there and allocates nothing afterwards. The bounded priority mailboxes no longer allocate for their whole capacity up front; they grow with the backlog.
- **A `Tell` with a context other than `context.Background()` allocates 16 bytes.** It used to allocate nothing on the default mailbox, unless the context could be cancelled.

## Bug Fixes

- **An actor could stay queued for ever while workers slept.** When several message handlers waited for room in a full `BoundedMailbox`, the actor that had to empty it could be left on the queue of one of the waiting workers, with nobody woken to take it, even though other workers were idle. A worker that finds work now looks for actors still waiting on any worker's queue and wakes another worker for them.
- **An `Ask` could get the reply to another one.** When a handler called `Stash` and then `Response` for the same `Ask`, the stashed message could reply again once it was unstashed. The asker had gone by then, and its reply channel could already serve another `Ask`, which received that reply without an error.

## Behavior Changes

- **`Response` does nothing for an `Ask` the handler has stashed.** A stashed `Ask` is answered when it is handled again after the unstash, as a forwarded one is answered by the actor it was forwarded to. A handler that wants to answer at once must call `Response` and not stash the message.
- **On a busy system, a custom mailbox now trades tail latency for throughput, as the default mailbox does.** An actor woken by a `Tell` from a handler runs next on the same worker, ahead of actors that were already waiting. With 256 requests in flight through chains of actors and every worker busy, `UnboundedMailbox` handles about 48% more requests and the median latency goes from about 390 to about 27 microseconds, but the 99th percentile goes from about 0.5 to about 4 milliseconds.
- **A handler that waits for room in a full `BoundedMailbox` first gives up the actor it woke.** The actor whose mailbox is full may be queued on the very worker the waiting handler occupies. `Tell` and `Ask` now pass it to another worker before they wait. The send still blocks until there is room.
- **`BoundedMailbox.Enqueue` returns `ErrMailboxDisposed` after `Dispose`.** It used to return the error of the queue library it was built on.
- **The smallest `BoundedMailbox` holds two messages.** A capacity of one is rounded up to two.

## Dependencies

- `github.com/Workiva/go-datastructures` is no longer a dependency. Only `BoundedMailbox` used it.
