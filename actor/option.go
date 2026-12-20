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
	"reflect"
	"strings"
	"time"

	"github.com/tochemey/goakt/v4/extension"
	"github.com/tochemey/goakt/v4/hash"
	"github.com/tochemey/goakt/v4/internal/metric"
	"github.com/tochemey/goakt/v4/internal/types"
	"github.com/tochemey/goakt/v4/internal/xsync"
	"github.com/tochemey/goakt/v4/log"
	"github.com/tochemey/goakt/v4/remote"
	"github.com/tochemey/goakt/v4/supervisor"
	"github.com/tochemey/goakt/v4/tls"
)

// Option is the interface that applies a configuration option.
type Option interface {
	// Apply sets the Option value of a config.
	Apply(sys *actorSystem)
}

// enforce compilation error
var _ Option = OptionFunc(nil)

// OptionFunc implements the Option interface.
type OptionFunc func(*actorSystem)

func (f OptionFunc) Apply(c *actorSystem) {
	f(c)
}

// WithLogger sets the actor system custom logger.
// Pass nil to disable logging (equivalent to WithLoggingDisabled).
func WithLogger(logger log.Logger) Option {
	return OptionFunc(
		func(a *actorSystem) {
			if logger != nil {
				a.logger = logger
			} else {
				a.logger = log.DiscardLogger
			}
		},
	)
}

// WithLoggingDisabled disables all logging for the actor system.
// Uses a no-op logger that discards all messages with minimal overhead.
// Recommended for production when logging is not needed, or for benchmarks.
func WithLoggingDisabled() Option {
	return OptionFunc(
		func(a *actorSystem) {
			a.logger = log.DiscardLogger
		},
	)
}

// WithActorInitMaxRetries sets the number of times to retry an actor init process
func WithActorInitMaxRetries(value int) Option {
	return OptionFunc(
		func(a *actorSystem) {
			if value > 0 {
				a.actorInitMaxRetries = value
			}
		},
	)
}

// WithRemote enables remoting on the actor system
func WithRemote(config *remote.Config) Option {
	return OptionFunc(func(a *actorSystem) {
		if config != nil {
			a.remotingEnabled.Store(true)
			a.remoteConfig = config
		}
	})
}

// WithCluster enables the cluster mode
func WithCluster(config *ClusterConfig) Option {
	return OptionFunc(
		func(a *actorSystem) {
			if config != nil {
				a.clusterEnabled.Store(true)
				a.clusterConfig = config
			}
		},
	)
}

// WithShutdownTimeout sets the shutdown timeout
// The timeout needs to be considerable reasonable based upon the total number of actors
// the system will probably needs. The graceful timeout is shared amongst all actors and children
// actors created in the system to graceful shutdown via a cancellation context.
func WithShutdownTimeout(timeout time.Duration) Option {
	return OptionFunc(
		func(a *actorSystem) {
			if timeout > 0 {
				a.shutdownTimeout = timeout
			}
		},
	)
}

// WithRemoteWatchTimeout sets the deadline applied to remote PID.Watch and
// PID.UnWatch round-trip RPCs.
//
// When PID.Watch or PID.UnWatch targets an actor on a remote node, the local
// caller blocks until the receiving node acknowledges the registration. The
// configured timeout bounds that wait so a slow or unreachable peer cannot
// stall the caller indefinitely. On timeout the RPC error is logged at debug
// level; for PID.Watch the local registration is not recorded, for PID.UnWatch
// the local registration has already been dropped before the RPC was issued.
//
// A non-positive value leaves the existing setting unchanged. Defaults to
// DefaultRemoteWatchTimeout.
func WithRemoteWatchTimeout(timeout time.Duration) Option {
	return OptionFunc(
		func(a *actorSystem) {
			if timeout > 0 {
				a.remoteWatchTimeout = timeout
			}
		},
	)
}

// WithPartitionHasher sets the partition hasher.
//
// Deprecated: use ClusterConfig.WithPartitionHasher on the cluster config
// passed to WithCluster instead. When both are set, the cluster config
// hasher takes precedence.
func WithPartitionHasher(hasher hash.Hasher) Option {
	return OptionFunc(
		func(a *actorSystem) {
			if hasher != nil {
				a.partitionHasher = hasher
			}
		},
	)
}

// WithActorInitTimeout sets the system-wide init timeout. It bounds the retries of an
// actor's PreStart hook: a failed PreStart is retried, up to WithActorInitMaxRetries
// attempts, only while the timeout has not elapsed. It does not interrupt a PreStart
// attempt in progress, and the context PreStart receives carries no deadline from it.
// WithInitTimeout overrides it for a single actor.
func WithActorInitTimeout(timeout time.Duration) Option {
	return OptionFunc(
		func(a *actorSystem) {
			if timeout > 0 {
				a.actorInitTimeout = timeout
			}
		},
	)
}

// WithAskTimeout sets the system-wide timeout applied to internal
// request/response (Ask) round-trips, such as querying the deadletter actor
// or a remote peer's topic actor. It is also the default deadline used by the
// remote Ask server when a request does not carry its own timeout.
//
// A non-positive value leaves the existing setting unchanged. Defaults to
// DefaultAskTimeout.
func WithAskTimeout(timeout time.Duration) Option {
	return OptionFunc(
		func(a *actorSystem) {
			if timeout > 0 {
				a.askTimeout = timeout
			}
		},
	)
}

// WithCoordinatedShutdown registers internal and user-defined tasks to be executed during the shutdown process.
// The defined tasks will be executed in the same order of insertion.
// A failing hook is handled by its recovery strategy: under ShouldFail, the default, the remaining
// hooks are skipped. A hook failure never stops the shutdown itself: the actor system still stops,
// and Stop returns the hook errors.
func WithCoordinatedShutdown(hooks ...ShutdownHook) Option {
	return OptionFunc(func(system *actorSystem) {
		system.shutdownHooks = append(system.shutdownHooks, hooks...)
	})
}

// WithTLS configures TLS settings for both the Server and Client.
// Ensure that both the Server and Client are configured with the same
// root Certificate Authority (CA) to enable successful handshake and
// mutual authentication.
//
// In cluster mode, all nodes must share the same root CA to establish
// secure communication and complete handshakes successfully.
//
// Deprecated: use remote.WithTLS on the remote.Config passed to WithRemote
// instead. When both are set, the remote config TLS settings take precedence.
func WithTLS(info *tls.Info) Option {
	return OptionFunc(func(system *actorSystem) {
		system.tlsInfo = info
	})
}

// WithPubSub enables the pub-sub (publish-subscribe) mode for the actor system.
//
// In pub-sub mode, actors can subscribe to one or more named topics and receive
// messages that are published to those topics. This is useful for implementing
// decoupled communication patterns where the publisher does not need to know
// the identity or number of subscribers.
//
// When this option is applied during system initialization, internal mechanisms
// for managing topic subscriptions and broadcasting messages to subscribers
// will be activated.
//
// Example:
//
//	system := NewActorSystem(WithPubSub())
//
// Returns an Option that configures the actor system accordingly.
func WithPubSub() Option {
	return OptionFunc(func(system *actorSystem) {
		system.pubsubEnabled.Store(true)
	})
}

// WithMessageRetention sets how long the pub/sub topic actor remembers a
// delivered message's identifier in order to suppress duplicate deliveries.
//
// The topic actor tracks recently delivered messages to avoid handing the same
// message to a subscriber twice. Each entry expires after the retention window,
// which keeps the tracking state bounded under sustained publishing instead of
// growing for the lifetime of the actor system. A duplicate that arrives after
// the window has elapsed may be redelivered, which is acceptable under
// at-least-once delivery.
//
// A non-positive duration is ignored and the default (see DefaultMessageRetention)
// is retained.
//
// Example:
//
//	system := NewActorSystem("sys", WithPubSub(), WithMessageRetention(5*time.Minute))
//
// Returns an Option that configures the actor system accordingly.
func WithMessageRetention(retention time.Duration) Option {
	return OptionFunc(func(system *actorSystem) {
		if retention > 0 {
			system.messageRetention = retention
		}
	})
}

// WithoutRelocation returns an Option that disables actor relocation in the cluster.
//
// When this option is set, the actor system will not attempt to relocate actors
// from a node that leaves the cluster. This applies even if individual actors
// are configured to support relocation.
//
// Instead of migrating to a healthy node, actors hosted on the departing node
// will be terminated, and any associated in-memory state will be lost permanently.
//
// This is useful in scenarios where actor state is ephemeral, externally managed,
// or where graceful degradation is preferred over relocation overhead.
func WithoutRelocation() Option {
	return OptionFunc(func(system *actorSystem) {
		system.relocationEnabled.Store(false)
	})
}

// WithExtensions registers one or more Extensions with the ActorSystem during initialization.
//
// This function allows you to inject pluggable components that implement the Extension interface,
// enabling additional functionality such as event sourcing, metrics collection, or tracing.
//
// Registered extensions will be accessible from any actor's message context, allowing them
// to be used transparently across the system.
//
// Example:
//
//	system := NewActorSystem(
//	    WithExtensions(
//	        NewEventSourcingExtension(),
//	        NewMetricsExtension(),
//	    ),
//	)
//
// Each extension must have a unique ID to avoid collisions in the system registry.
//
// Parameters:
//   - extensions: One or more Extension instances to be registered.
//
// Returns:
//   - Option: A configuration option used when constructing the ActorSystem.
func WithExtensions(extensions ...extension.Extension) Option {
	return OptionFunc(func(system *actorSystem) {
		if system.extensions == nil {
			system.extensions = xsync.NewMap[string, extension.Extension]()
		}
		for _, ext := range extensions {
			system.extensions.Set(ext.ID(), ext)
		}
	})
}

// WithEvictionStrategy configures the actor system to use the specified eviction strategy
// and sets the interval at which the eviction engine runs.
//
// The eviction strategy defines how the system passivates (deactivates) actors
// when the number of active actors exceeds the configured limit. It determines
// which actors to remove from memory based on their usage patterns (e.g., LRU, LFU, MRU).
//
// The `interval` parameter controls how frequently the eviction engine evaluates
// and passivates actors. A shorter interval results in more aggressive cleanup,
// while a longer interval conserves resources but may retain inactive actors longer.
// A zero or negative interval falls back to DefaultEvictionInterval.
//
// If the provided strategy is nil, no changes are applied.
//
// Example:
//
//	strategy := NewEvictionStrategy(1000, LRU)
//	system := NewActorSystem(WithEvictionStrategy(strategy, 5*time.Second))
func WithEvictionStrategy(strategy *EvictionStrategy, interval time.Duration) Option {
	return OptionFunc(func(system *actorSystem) {
		if strategy == nil {
			return
		}

		if interval <= 0 {
			interval = DefaultEvictionInterval
		}

		system.evictionStrategy = strategy
		system.evictionInterval = interval
	})
}

// MetricsOption tunes how the metrics enabled by WithMetrics are reported.
//
// The interface is closed: its only method is unexported, so the set of
// supported tunings is the one this package ships.
type MetricsOption interface {
	// apply writes the tuning into the actor system being constructed.
	apply(system *actorSystem)
}

// enforce compilation error
var _ MetricsOption = metricsOptionFunc(nil)

// metricsOptionFunc implements the MetricsOption interface.
type metricsOptionFunc func(*actorSystem)

// apply writes the tuning into the actor system being constructed.
func (f metricsOptionFunc) apply(system *actorSystem) {
	f(system)
}

// WithLowCardinalityMetrics reports the per-actor instruments once per actor
// kind instead of once per actor.
//
// By default every per-actor instrument produces one time series per live
// actor, identified by the attributes actor.system, actor.name, actor.kind and
// actor.address. That is precise, but the number of series grows with the actor
// population, which becomes expensive to store and query once a system runs
// thousands of actors.
//
// With this option the metrics callback aggregates the live actors of each kind
// and reports one observation per kind, carrying only actor.system and
// actor.kind. The per-actor attributes actor.name and actor.address are dropped,
// so an individual actor can no longer be singled out in a dashboard or an
// alert; what is bought in exchange is a series count that depends on how many
// actor kinds the system declares, not on how many actors it runs.
//
// The counters are summed across the kind. The two time gauges cannot be
// summed: actor.uptime is reported as the maximum, the age of the oldest live
// actor of the kind, and actor.last.received.duration as the minimum, the time
// since the kind last processed a message. actor.deadletters.count keeps its
// message.type breakdown, summed per kind and message type.
//
// The system-level instruments and the actor lifecycle counters are already
// reported per system and per kind, so they are identical in both modes.
//
// Example:
//
//	system := NewActorSystem(
//	    WithLogger(logger),
//	    WithMetrics(WithLowCardinalityMetrics()),
//	)
func WithLowCardinalityMetrics() MetricsOption {
	return metricsOptionFunc(func(system *actorSystem) {
		system.metricLowCardinality = true
	})
}

// WithMetrics enables OpenTelemetry metrics collection for the ActorSystem.
//
// This option wires goakt's internal metric provider so that runtime metrics
// for the actor system can be recorded. Metrics are not exported unless the
// OpenTelemetry metrics SDK is initialized and a MeterProvider/exporter is
// configured.
//
// Initialize the SDK before starting the system:
//
//	https://opentelemetry.io/docs/languages/go/getting-started/#initialize-the-opentelemetry-sdk
//
// Called without arguments, the per-actor instruments are reported once per
// live actor. Pass WithLowCardinalityMetrics to report them once per actor kind
// instead, which caps the number of exported time series.
//
// Example:
//
//	system := NewActorSystem(
//	    WithLogger(logger),
//	    WithMetrics(),
//	)
//
// Returns an Option that enables metrics instrumentation during system construction.
func WithMetrics(opts ...MetricsOption) Option {
	return OptionFunc(func(system *actorSystem) {
		system.metricProvider = metric.NewProvider()

		for _, opt := range opts {
			opt.apply(system)
		}
	})
}

// WithThroughputBudget sets the dispatcher's per-turn message budget: the maximum number
// of messages a worker processes from a single actor before yielding control back
// to the scheduler so that other ready actors can run.
//
// The budget bounds a turn only while another actor or grain is waiting for the
// worker. With none waiting, a turn whose budget is spent goes on with a new
// one instead of yielding and being taken straight back, so a hot actor on an
// otherwise idle system pays no scheduling cost per budget.
//
// The default is 32, which favors fairness and predictable tail latency across
// many actors. Raising the value amortizes per-turn scheduling overhead and keeps
// CPU caches warm on hot actors, improving aggregate throughput at the cost of
// fairness — a busy actor can hold a worker longer before peers get a turn.
//
// How to choose a value:
//
//   - 8 to 16: Latency-critical systems with many small actors where tail latency
//     dominates (e.g., request/response routing, control planes).
//   - 32 (default): Balanced setting suitable for most mixed workloads.
//   - 64: Safe upgrade for throughput-oriented systems. Typically yields ~5-15%
//     higher aggregate throughput on message-heavy workloads with negligible
//     fairness cost.
//   - 128: Heavy ingest and aggregation workloads (log pipelines, event firehoses,
//     batch processors) where per-message work is short and scheduling overhead
//     is the bottleneck.
//   - 256 and above: Only useful for synthetic benchmarks or pathological
//     single-hot-actor workloads. Throughput gains flatten beyond this point,
//     and tail latencies grow noticeably.
//
// Performance intuition:
//
//   - Each turn pays a fixed bookkeeping cost (ready-queue pop, atomic state
//     transitions, possible reschedule push). A larger budget spreads that cost
//     over more messages.
//   - Processing the same actor back-to-back keeps its mailbox, state, and
//     receive code paths hot in L1/L2 caches. This is often the larger win over
//     pure scheduling amortization.
//   - Past a certain point, the system becomes processing-bound rather than
//     scheduling-bound and the curve flattens.
//
// Guarantees that are NOT affected by this option:
//
//   - Per-actor FIFO message ordering is preserved. A yield is a pause, not a
//     reorder: unread messages remain at the head of the mailbox and are
//     processed in order on the next turn.
//   - Single-threaded execution per actor is preserved. Only one worker ever
//     processes a given actor at a time, regardless of the budget value.
//   - System messages and user messages continue to be interleaved within a turn
//     according to the existing policy; only the total number of messages served
//     per turn changes.
//
// Validation:
//
// Values less than or equal to zero are ignored and the default is retained.
//
// Example:
//
//	system, err := NewActorSystem("my-system",
//	    WithLogger(logger),
//	    WithThroughputBudget(64), // prefer aggregate throughput over strict fairness
//	)
func WithThroughputBudget(n int) Option {
	return OptionFunc(func(system *actorSystem) {
		if n > 0 {
			system.dispatcherThroughput = n
		}
	})
}

// WithDispatcherPoolSize sets the size of the dispatcher's worker pool: the
// number of goroutines that run actor and grain turns. It bounds how many
// actors and grains handle a message at the same time.
//
// The default is max(GOMAXPROCS, 2): one worker per OS thread, which is right
// for handlers that compute and yield. A handler that blocks, on a database
// call, an HTTP request or another synchronous wait, holds its worker for the
// whole wait, so with the default no more than GOMAXPROCS actors and grains
// make progress at once whatever their number: on a two-CPU container, two.
// A larger pool lets that many blocking handlers wait at the same time, at
// the cost of one parked goroutine each, which is cheap in memory.
//
// The cost is in dispatch: every actor and grain in the system shares the
// pool, and producers scan the pool for a parked worker on each wake, so a
// pool much larger than GOMAXPROCS slows message processing for handlers
// that do not block. Measured on the benchmark suite with 256 workers on
// 8 CPUs, request/reply throughput drops by about 40% and grain tells by 10
// to 25%, while the per-actor heap is unchanged. Raise the pool only when
// handlers wait in their turn, and size it to the waiting you need.
//
// How to choose a value:
//
//   - Default: handlers that do not block, or systems where PipeTo moves the
//     waiting off the turn.
//   - The number of concurrent blocking calls the system should sustain: for
//     handlers that call a database or a service synchronously and must keep
//     the message in its turn, as a grain does to handle one message at a
//     time. Size it like a connection pool, for example 64 to 512, from the
//     latency of the call and the throughput wanted (workers is about
//     throughput times latency).
//
// Guarantees that are NOT affected by this option:
//
//   - Single-threaded execution per actor and per grain is preserved. Only
//     one worker ever processes a given actor or grain at a time, whatever
//     the pool size.
//   - Per-actor FIFO message ordering is preserved.
//
// Validation:
//
// Values less than or equal to zero are ignored and the default is retained.
// A value of one is raised to two, the floor of the default: with a single
// worker, a handler that waits on another actor inside its turn would hold
// the only worker able to answer it.
//
// Example:
//
//	system, err := NewActorSystem("my-system",
//	    WithLogger(logger),
//	    WithDispatcherPoolSize(256), // grains that wait on the database in their turn
//	)
func WithDispatcherPoolSize(n int) Option {
	return OptionFunc(func(system *actorSystem) {
		if n > 0 {
			system.dispatcherWorkers = n
		}
	})
}

// WithDispatcherPool declares a dispatcher: a named pool of workers, next to
// the default one, that runs the turns of the actors and grains assigned to
// it. An actor is assigned with the spawn option WithDispatcher(name), a grain
// with the grain option WithGrainDispatcher(name); everything else runs on
// the default dispatcher. The group a dispatcher serves is exactly the set of
// actors and grains spawned with its name, as in Akka, where dispatchers are
// configured by name and each actor's Props names the one it runs on.
//
// The usual reason for a dedicated dispatcher is work that blocks. A handler
// that waits in its turn, on a database call or a synchronous request, holds
// its worker for the whole wait. On the default dispatcher, GOMAXPROCS such
// handlers stall every actor and grain of the system. On a dispatcher of their
// own they hold only its workers, and the default one keeps answering. This is
// Akka's guidance for blocking actors and what Erlang's dirty schedulers do
// for long-running native calls. A dedicated dispatcher also isolates a group
// that must not be starved by, or must not starve, the rest of the system.
//
// Size a dispatcher for blocking work like a connection pool, from the number
// of waits it should sustain at once: workers is about the throughput wanted
// times the latency of the blocking call. The workers are a fixed set of
// goroutines, parked when idle, which is cheap in memory. Several dispatchers
// may be declared, each under its own name; declaring a name twice keeps the
// last size.
//
// Validation:
//
// A blank name or a size less than or equal to zero is ignored. A size of one
// is raised to two, the floor of the default dispatcher: with a single worker,
// a handler that waits on another actor of the same dispatcher inside its turn
// would hold the only worker able to answer it.
//
// The name of an actor's or grain's dispatcher travels with its wire record,
// so an actor relocated or spawned on another node of the cluster is
// assigned to the dispatcher of that name there, and fails with
// ErrDispatcherNotFound when that node did not declare it. Declare the same
// dispatchers on every node.
//
// Example:
//
//	system, err := NewActorSystem("orders",
//	    WithLogger(logger),
//	    WithDispatcherPool("db", 64), // the actors and grains that wait on the database in their turn
//	    WithGrainDefaultOptions(&Account{}, WithGrainDispatcher("db")),
//	)
//
//	pid, err := system.Spawn(ctx, "ledger", &ledger{}, WithDispatcher("db"))
func WithDispatcherPool(name string, workers int) Option {
	return OptionFunc(func(system *actorSystem) {
		name = strings.TrimSpace(name)
		if name == "" || workers <= 0 {
			return
		}

		if system.dispatcherPools == nil {
			system.dispatcherPools = make(map[string]int)
		}

		system.dispatcherPools[name] = workers
	})
}

// WithGrainDefaultOptions declares the grain options every grain of kind T is
// configured with, unless a GrainOf call for that grain says otherwise.
//
// Without it, the options are properties of the GrainOf call: a bare
// AskGrain or TellGrain that finds the grain passivated reactivates it with
// the package defaults, an unbounded mailbox and the default idle timeout,
// whatever an earlier GrainOf said, and a grain activated on another node,
// by relocation or a remote activation, gets the default idle timeout. The
// only safe pattern is then to call GrainOf with the full option list
// before every send, which costs an activation round trip for a grain on
// another node.
//
// With the defaults declared once per kind, a bare send is safe, and GrainOf
// is only needed for a grain that must be placed or activated with other
// options than its kind's. Each kind gets its own declaration:
//
//	system, err := NewActorSystem("orders",
//	    WithGrainDefaultOptions[*UserGrain](
//	        WithGrainMailboxCapacity(2),
//	        WithGrainDeactivateAfter(5*time.Minute),
//	    ),
//	    WithGrainDefaultOptions[*OrderGrain](
//	        WithGrainMailboxCapacity(64),
//	        WithGrainDeactivateAfter(time.Hour),
//	        WithGrainEagerRelocation(),
//	    ),
//	)
//
// The defaults apply wherever a grain of the kind is configured: under the
// options of a GrainOf call, under the options a registry record carries,
// and alone for a bare send that creates the grain. The kind is derived
// from T as GrainOf derives it; T must be a pointer to a struct, anything
// else is ignored. Declaring the same kind twice keeps the last declaration.
func WithGrainDefaultOptions[T Grain](opts ...GrainOption) Option {
	return OptionFunc(func(system *actorSystem) {
		rtype := reflect.TypeFor[T]()
		if rtype.Kind() != reflect.Pointer || rtype.Elem().Kind() != reflect.Struct {
			return
		}

		var prototype T
		if system.grainDefaultOptions == nil {
			system.grainDefaultOptions = make(map[string][]GrainOption)
		}

		system.grainDefaultOptions[types.Name(prototype)] = opts
	})
}

// WithDefaultSupervisor configures the ActorSystem-wide supervisor used for actors that
// are spawned without an explicit supervisor.
//
// This option lets you enforce a consistent supervision strategy across the system.
// It is applied at ActorSystem construction time and becomes the fallback supervisor
// for any actor whose spawn configuration does not specify a supervisor.
//
// Precedence:
//   - If an actor is spawned with an explicitly configured supervisor, that supervisor
//     is used.
//   - Otherwise, the ActorSystem's default supervisor (configured by this option) is used.
//   - If supervisor is nil, this option makes no change and the built-in default supervisor
//     remains in effect.
func WithDefaultSupervisor(supervisor *supervisor.Supervisor) Option {
	return OptionFunc(func(system *actorSystem) {
		if supervisor != nil {
			system.defaultSupervisor = supervisor
		}
	})
}
