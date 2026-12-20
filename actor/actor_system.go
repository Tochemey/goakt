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
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/signal"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.opentelemetry.io/otel/attribute"
	otelmetric "go.opentelemetry.io/otel/metric"
	"go.uber.org/atomic"
	"go.uber.org/multierr"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
	"google.golang.org/protobuf/proto"

	"github.com/tochemey/goakt/v4/datacenter"
	"github.com/tochemey/goakt/v4/discovery"
	gerrors "github.com/tochemey/goakt/v4/errors"
	"github.com/tochemey/goakt/v4/eventstream"
	"github.com/tochemey/goakt/v4/extension"
	"github.com/tochemey/goakt/v4/hash"
	"github.com/tochemey/goakt/v4/internal/address"
	"github.com/tochemey/goakt/v4/internal/chain"
	"github.com/tochemey/goakt/v4/internal/cluster"
	"github.com/tochemey/goakt/v4/internal/commands"
	"github.com/tochemey/goakt/v4/internal/datacentercontroller"
	"github.com/tochemey/goakt/v4/internal/internalpb"
	"github.com/tochemey/goakt/v4/internal/locker"
	"github.com/tochemey/goakt/v4/internal/metric"
	inet "github.com/tochemey/goakt/v4/internal/net"
	"github.com/tochemey/goakt/v4/internal/pause"
	"github.com/tochemey/goakt/v4/internal/pendingasks"
	"github.com/tochemey/goakt/v4/internal/pointer"
	"github.com/tochemey/goakt/v4/internal/remoteclient"
	"github.com/tochemey/goakt/v4/internal/retry"
	"github.com/tochemey/goakt/v4/internal/strconvx"
	"github.com/tochemey/goakt/v4/internal/ticker"
	"github.com/tochemey/goakt/v4/internal/types"
	"github.com/tochemey/goakt/v4/internal/validation"
	"github.com/tochemey/goakt/v4/internal/xsync"
	"github.com/tochemey/goakt/v4/log"
	"github.com/tochemey/goakt/v4/memory"
	"github.com/tochemey/goakt/v4/passivation"
	"github.com/tochemey/goakt/v4/remote"
	sup "github.com/tochemey/goakt/v4/supervisor"
	gtls "github.com/tochemey/goakt/v4/tls"
)

const (
	defaultReplicationFactor = 3
	defaultReplicationQuorum = 2 // Wait for 2-of-3 acks

	// correlatedDepartureWindow bounds how long a node departure is remembered
	// when detecting a correlated (multi-node) failure. Departures within this
	// window are treated as concurrent: once replicaCount of them accumulate,
	// the registry repair runs even at replicaCount > 1 because olric's backups
	// may not have survived the burst.
	//
	// It must comfortably exceed the time olric needs to re-replicate a
	// partition after a loss, otherwise sequential failures spaced just past the
	// window each look isolated and a partition that lost every replica is never
	// repaired (permanent registry loss). olric drives re-replication from its
	// routing table, which refreshes on the order of a minute by default
	// (internal/cluster's routingTableInterval), so this window is set to a
	// small multiple of that cadence rather than a few seconds.
	//
	// The bias is deliberately toward safety: too long only costs redundant
	// re-puts of each survivor's own local entries during a slow rolling restart
	// (idempotent Puts, O(local actors) each), whereas too short risks losing
	// registry entries for actors that are still alive on survivors.
	//
	// This constant is the floor, sized for the default cadence. When the user
	// stretches the routing-table refresh via WithClusterStateSyncInterval the
	// effective window scales with it (twice the configured interval; see
	// NewActorSystem), so a slower cadence never outlives the window.
	correlatedDepartureWindow = 2 * time.Minute
)

// ActorSystem defines the contract of an actor system
//
//nolint:revive
type ActorSystem interface {
	// Metric retrieves the current set of runtime metrics for the actor system.
	//
	// This includes the number of live actors, the dead-letter total, the
	// system's uptime and the host's memory figures. It does not include metrics
	// from other nodes in a distributed or clustered environment.
	//
	// Use this method for monitoring and debugging purposes within a single node.
	//
	// The provided context can be used to control timeouts or cancellations
	// of any background operations involved in collecting the metrics.
	Metric(ctx context.Context) *Metric
	// Name returns the actor system name
	Name() string
	// Actors retrieves all active actors visible to this node.
	// Local actors are returned as live PIDs. When cluster mode is enabled,
	// actors on peer nodes are returned as lightweight remote PIDs that carry
	// only the address and a remoting handle, routing all messaging through
	// the remoting layer. Use pid.IsLocal() / pid.IsRemote() to distinguish them.
	// The timeout bounds the cluster scan; it is ignored when not in cluster mode.
	// Use this method cautiously as the cluster scan may impact system performance.
	Actors(ctx context.Context, timeout time.Duration) ([]*PID, error)
	// Start initializes the actor system.
	// To guarantee a clean shutdown during unexpected system terminations,
	// developers must handle SIGTERM and SIGINT signals appropriately and invoke Stop.
	Start(ctx context.Context) error
	// Stop stops the actor system and does not terminate the program.
	// One needs to explicitly call os.Exit to terminate the program.
	Stop(ctx context.Context) error
	// Spawn creates and starts a new actor in the local actor system.
	//
	// The actor will be registered under the given `name`, allowing other actors
	// or components to send messages to it using the returned *PID. If an actor
	// with the same name already exists in the local system, an error will be returned.
	//
	// This method is location-transparent: with options such as WithHostAndPort, the actor
	// may be spawned on a remote node when remoting is enabled; otherwise it is created locally.
	//
	// In cluster mode, Spawn only returns once the actor's registry record is written
	// to the cluster store: a successful spawn means the actor is immediately
	// resolvable by name and reachable from any node. When the registry write fails,
	// the actor is stopped and the error is returned, so a failed spawn leaves
	// nothing behind.
	//
	// Parameters:
	//   - ctx: A context used to control cancellation and timeouts during the spawn process.
	//   - name: A unique identifier for the actor within the local actor system.
	//   - actor: An instance implementing the Actor interface, representing the behavior and lifecycle of the actor.
	//   - opts: Optional SpawnOptions to customize the actor's behavior (e.g., dependency, mailbox, supervisor strategy).
	//
	// Returns:
	//   - *PID: A pointer to the Process ID of the spawned actor, used for message passing.
	//   - error: An error if the actor could not be spawned (e.g., name conflict, invalid configuration).
	//
	// Example:
	//
	//   pid, err := system.Spawn(ctx, "user-service", NewUserActor())
	//   if err != nil {
	//       log.Fatalf("Failed to spawn actor: %v", err)
	//   }
	//
	// Note: For cluster placement strategies (e.g., Random, LeastLoad), use SpawnOn instead.
	Spawn(ctx context.Context, name string, actor Actor, opts ...SpawnOption) (*PID, error)
	// SpawnOn creates and starts an actor locally, on another node in the current cluster,
	// or on a node in a different data center, depending on options and actor system configuration.
	//
	// # Cross–data center placement
	//
	// When opts include WithDataCenter, the actor is spawned on a node in that data center.
	// Placement is a random node among the target DC's advertised remoting endpoints: SpawnOn
	// calls spawnOnDatacenter, which requires DataCenterReady(), looks up the target DC by the
	// given datacenter.DataCenter's ID() in the controller's active records, then sends a
	// RemoteSpawn to one of that record's Endpoints chosen at random. There is no leader
	// selection—which node runs the actor depends entirely on which addresses the target DC
	// registered (via datacenter.Config.Endpoints). If that DC advertises only its leader, every
	// cross-DC spawn goes to the leader; if it advertises all nodes, the actor is placed on a
	// random node in that DC. The actor kind must be registered on the target data center's
	// actor systems. See WithDataCenter and spawnOnDatacenter for details and errors
	// (e.g. ErrDataCenterNotReady, ErrDataCenterStaleRecords, ErrDataCenterRecordNotFound).
	//
	// # Same–data center placement
	//
	// When no target data center is specified, behavior depends on cluster mode:
	//
	//   - In cluster mode, the actor may be placed on any node in the local cluster according to
	//     the placement strategy and role filter. Supported strategies:
	//     RoundRobin, Random, Local, LeastLoad. Placement uses cluster.Members and thus stays
	//     within the current data center when the architecture is one-cluster-per-DC.
	//   - In non-cluster mode, the actor is created on the local actor system, like Spawn.
	//
	// Unlike Spawn, SpawnOn does not return a PID. Use ActorOf to resolve the actor's PID or
	// Address after it has been successfully created.
	//
	// SpawnOn only returns once the actor's registry record is written to the cluster
	// store: a successful call means the actor is immediately resolvable by name
	// (e.g. via ActorOf) and reachable from any node, with no propagation window to
	// retry around.
	//
	// Parameters:
	//   - ctx: Context for cancellation and timeouts during the spawn process.
	//   - name: A globally unique name for the actor in the cluster or across data centers.
	//   - actor: An instance implementing the Actor interface.
	//   - opts: Optional SpawnOptions: placement strategy, WithDataCenter for cross-DC spawn,
	//     role, dependencies, mailbox, supervisor strategy, etc.
	//
	// Returns:
	//   - error: An error if the actor could not be spawned (e.g., name conflict, network or
	//     remoting failure, misconfiguration; or, when using WithDataCenter, data center
	//     not ready, stale records, or target DC not found).
	//
	// Example (same-DC, cluster placement):
	//
	//	err := system.SpawnOn(ctx, "actor-1", NewCartActor(), WithPlacement(Random))
	//	if err != nil {
	//	    log.Fatalf("Failed to spawn actor: %v", err)
	//	}
	//
	// Example (cross-DC):
	//
	//	dc := &datacenter.DataCenter{Name: "dc-west", Region: "us-west-2"}
	//	err := system.SpawnOn(ctx, "actor-1", NewCartActor(), WithDataCenter(dc))
	//	if err != nil {
	//	    log.Fatalf("Failed to spawn actor in dc-west: %v", err)
	//	}
	//
	// ⚠️ Note: The created actor uses the default mailbox from the actor system unless overridden in opts.
	SpawnOn(ctx context.Context, name string, actor Actor, opts ...SpawnOption) (*PID, error)
	// SpawnFromFunc creates and starts an actor whose behavior is defined by the given receive function,
	// generating a unique name automatically. This is a lightweight alternative to implementing the Actor
	// interface when only message handling logic is required and the actor does not need a stable, well-known name.
	//
	// The receiveFunc is invoked for every message the actor receives. Optional lifecycle hooks and a custom
	// mailbox can be supplied through opts:
	//   - [WithPreStart] runs a hook before the actor starts processing messages.
	//   - [WithPostStop] runs a hook after the actor has stopped.
	//   - [WithFuncMailbox] overrides the default mailbox.
	//
	// The created actor is not relocatable: when running in a cluster it will not be redeployed to another node
	// if its host node leaves the cluster.
	//
	// It returns the [PID] of the spawned actor, or an error if the actor system is not running, the
	// preconditions fail, or the actor cannot be initialized.
	SpawnFromFunc(ctx context.Context, receiveFunc ReceiveFunc, opts ...FuncOption) (*PID, error)
	// SpawnNamedFromFunc creates and starts an actor whose behavior is defined by the given receive function,
	// registering it under the provided name. This is a lightweight alternative to implementing the Actor
	// interface when only message handling logic is required.
	//
	// The receiveFunc is invoked for every message the actor receives. Optional lifecycle hooks and a custom
	// mailbox can be supplied through opts:
	//   - [WithPreStart] runs a hook before the actor starts processing messages.
	//   - [WithPostStop] runs a hook after the actor has stopped.
	//   - [WithFuncMailbox] overrides the default mailbox.
	//
	// The name must be unique within the actor system. If an actor with the same name already exists and is
	// running, that actor is returned and no new actor is created.
	//
	// The created actor is not relocatable: when running in a cluster it will not be redeployed to another node
	// if its host node leaves the cluster.
	//
	// It returns the [PID] of the spawned actor, or an error if the actor system is not running, the
	// preconditions fail, or the actor cannot be initialized.
	SpawnNamedFromFunc(ctx context.Context, name string, receiveFunc ReceiveFunc, opts ...FuncOption) (*PID, error)
	// SpawnRouter creates and initializes a new router actor with the specified options.
	//
	// A router is a special type of actor designed to distribute messages of the same type
	// across a group of routee actors. This enables concurrent message processing and improves
	// throughput by leveraging multiple actors in parallel.
	//
	// Each individual actor in the group (a "routee") processes only one message at a time,
	// preserving the actor model’s single-threaded execution semantics.
	//
	// Note: Routers are **not** redeployable. If the host node of a router leaves the cluster
	// or crashes, the router and its routees will not be automatically re-spawned elsewhere.
	//
	// Use routers when you need to fan out work across multiple workers while preserving
	// the isolation and safety guarantees of the actor model.
	SpawnRouter(ctx context.Context, name string, poolSize int, routeesKind Actor, opts ...RouterOption) (*PID, error)
	// SpawnSingleton creates a singleton actor in the system.
	//
	// A singleton actor is instantiated when cluster mode is enabled.
	// A singleton actor like any other actor is created only once within the system and in the cluster.
	// A singleton actor is created with the default supervisor strategy and directive.
	// A singleton actor once created lives throughout the lifetime of the given actor system.
	//
	// The cluster singleton is automatically started on the oldest node in the cluster.
	// If the oldest node leaves the cluster, the singleton is restarted on the new oldest node.
	// This is useful for managing shared resources or coordinating tasks that should be handled by a single actor.
	//
	// SpawnSingleton only returns once the singleton's registry record and kind are
	// written to the cluster store: a successful call means the singleton is
	// immediately resolvable by name and reachable from any node. When the registry
	// write fails, the actor is stopped and the reserved kind released, so a failed
	// spawn leaves nothing behind.
	SpawnSingleton(ctx context.Context, name string, actor Actor, opts ...ClusterSingletonOption) (*PID, error)
	// Kill stops a given actor in the system either locally or on a remote node(when clustering is enabled)
	//
	// In cluster mode, an actor spawned with WithRelocationDisabled whose node has left the cluster
	// membership is reported as not found: there is nothing left to stop.
	//
	// The name is the actor's name for a top-level actor. A child is found by its qualified name, its
	// ancestors' names and its own joined by '/' (e.g. "parent/child"), from any node, and by its bare
	// name on its own node.
	Kill(ctx context.Context, name string) error
	// ReSpawn restarts a given actor in the system, with its whole subtree.
	//
	// Every running or suspended descendant, grandchildren included, is restarted with it, and
	// the same parent/child topology is rebuilt. A restart reuses the same PID and the same
	// actor value and only runs PreStart again: a field PreStart does not reset keeps its value.
	// Each actor keeps its mailbox: queued messages are handled by the new incarnation, after
	// PostStart. If the actor or any descendant fails to restart, the whole subtree is stopped.
	//
	// This method is location-transparent: it works identically whether the actor is local or on a
	// remote node (when clustering/remoting is enabled).
	//
	// The name is the actor's name for a top-level actor. A child is found by its qualified name, its
	// ancestors' names and its own joined by '/' (e.g. "parent/child"), from any node, and by its bare
	// name on its own node.
	ReSpawn(ctx context.Context, name string) (*PID, error)
	// NumActors returns the total number of active actors on a given running node.
	// This does not account for the total number of actors in the cluster
	NumActors() uint64
	// ActorOf retrieves an existing actor within the local system or across the cluster if clustering is enabled.
	//
	// If the actor is found locally, its live PID is returned. If the actor resides on a remote node (cluster
	// mode enabled), a lightweight remote PID is returned; it carries only the actor's address and a remoting
	// handle, and routes all messaging operations through the remoting layer. If the actor is not found, an
	// error of type "actor not found" is returned.
	//
	// Use pid.IsLocal() / pid.IsRemote() to distinguish the two cases when location matters.
	//
	// In cluster mode, an actor spawned with WithRelocationDisabled whose node has left the cluster
	// membership is reported as not found as soon as the node is gone, before the leader has released
	// its registry name claim: it is not recreated anywhere. Relocatable actors and singletons stay
	// resolvable while they are recreated on a surviving node.
	//
	// The name is the actor's name for a top-level actor. A child is found by its qualified name, its
	// ancestors' names and its own joined by '/' (e.g. "parent/child"), from any node, and by its bare
	// name on its own node.
	ActorOf(ctx context.Context, actorName string) (*PID, error)
	// ActorExists checks whether an actor with the given name exists in the system,
	// either locally, or on another node in the cluster if clustering is enabled.
	//
	// In cluster mode, an actor spawned with WithRelocationDisabled whose node has left the cluster
	// membership is reported as absent as soon as the node is gone, before the leader has released its
	// registry name claim, so the name can be spawned again right away.
	//
	// The name is the actor's name for a top-level actor. A child is found by its qualified name, its
	// ancestors' names and its own joined by '/' (e.g. "parent/child"), from any node, and by its bare
	// name on its own node.
	ActorExists(ctx context.Context, actorName string) (exists bool, err error)
	// InCluster states whether the actor system has started within a cluster of nodes
	InCluster() bool
	// Partition returns the cluster registry partition that holds the record
	// of the given actor.
	//
	// actorName is the actor's qualified name: the names of its ancestors from
	// the root down and its own name, joined by '/' (e.g. "parent/child"). A
	// top-level actor's qualified name is its name. [QualifiedName] builds it
	// from the names, and [Path.QualifiedName] reports it for a running actor
	// through pid.Path().
	//
	// The partition is the one the registry reports for the actor's record, so
	// every node of the cluster returns the same value for a registered actor.
	//
	// Possible Errors:
	//   - ErrActorSystemNotStarted: The actor system has not been started.
	//   - ErrClusterDisabled: Clustering is not enabled for this node.
	//   - ErrActorNotFound: No actor is registered under the name.
	//   - ErrClusterRegistryTimeout: The registry read ran out of its timeout.
	//   - Other transient errors from the cluster registry read.
	Partition(ctx context.Context, actorName string) (uint64, error)
	// Subscribe creates an event subscriber to consume events from the actor system.
	// Remember to use the Unsubscribe method to avoid resource leakage.
	Subscribe() (eventstream.Subscriber, error)
	// Unsubscribe unsubscribes a subscriber.
	Unsubscribe(subscriber eventstream.Subscriber) error
	// ScheduleOnce schedules a one-time delivery of a message to the specified actor (PID) after a given delay.
	//
	// The message will be sent exactly once to the target actor after the specified duration has elapsed.
	// This is a fire-and-forget scheduling mechanism — once delivered, the message will not be retried or repeated.
	//
	// This method is location-transparent: it works identically whether the target actor is local or on a
	// remote node (when clustering/remoting is enabled).
	//
	// Parameters:
	//	  - ctx: The context for managing cancellation and deadlines.
	//   - message: The proto.Message to be sent.
	//   - pid: The PID of the actor that will receive the message.
	//   - delay: The duration to wait before delivering the message.
	//   - opts: Optional ScheduleOption values such as WithReference to control scheduling behavior.
	//
	// Returns:
	//   - error: An error is returned if scheduling fails due to invalid input or internal errors.
	//
	// Note:
	//   - It's strongly recommended to set a unique reference ID using WithReference if you intend to cancel, pause, or resume the message later.
	//   - If no reference is set, an automatic one will be generated, which may not be easily retrievable.
	ScheduleOnce(ctx context.Context, message any, pid *PID, delay time.Duration, opts ...ScheduleOption) error
	// Schedule schedules a recurring message to be delivered to the specified actor (PID) at a fixed interval.
	//
	// This function sets up a message to be sent repeatedly to the target actor, with each delivery occurring
	// after the specified interval. The scheduling continues until explicitly canceled or if the actor is no longer available.
	//
	// This method is location-transparent: it works identically whether the target actor is local or on a
	// remote node (when clustering/remoting is enabled).
	//
	// Parameters:
	//	  - ctx: The context for managing cancellation and deadlines.
	//   - message: The proto.Message to be delivered at regular intervals.
	//   - pid: The PID of the actor that will receive the message.
	//   - interval: The time duration between each delivery of the message.
	//   - opts: Optional ScheduleOption values such as WithReference to control scheduling behavior.
	//
	// Returns:
	//   - error: An error is returned if the message could not be scheduled due to invalid input or internal issues.
	//
	// Note:
	//   - It's strongly recommended to set a unique reference ID using WithReference if you plan to cancel, pause, or resume the scheduled message.
	//   - If no reference is set, an automatic one will be generated internally, which may not be easily retrievable for later operations.
	//   - This function does not provide built-in delivery guarantees such as at-least-once or exactly-once semantics; ensure idempotency where needed.
	Schedule(ctx context.Context, message any, pid *PID, interval time.Duration, opts ...ScheduleOption) error
	// ScheduleWithCron schedules a message to be delivered to the specified actor (PID) using a cron expression.
	//
	// This method enables flexible time-based scheduling using standard cron syntax, allowing you to specify complex recurring schedules.
	// The message will be sent to the target actor according to the schedule defined by the cron expression.
	//
	// This method is location-transparent: it works identically whether the target actor is local or on a
	// remote node (when clustering/remoting is enabled).
	//
	// Parameters:
	//	  - ctx: The context for managing cancellation and deadlines.
	//   - message: The proto.Message to be delivered.
	//   - pid: The PID of the actor that will receive the message.
	//   - cronExpression: A standard cron-formatted string (e.g., "0 */5 * * * *") representing the schedule.
	//   - opts: Optional ScheduleOption values such as WithReference to control scheduling behavior.
	//
	// Returns:
	//   - error: An error is returned if the cron expression is invalid or if scheduling fails due to internal errors.
	//
	// Note:
	//   - In cluster mode the message is delivered exactly once per trigger tick across the
	//     cluster, WithReference is required (the call is rejected with
	//     ErrScheduleReferenceRequired otherwise), and the cron expression is evaluated in
	//     UTC so every node computes the same tick instants. Outside cluster mode the
	//     expression is evaluated in the process's local timezone.
	//   - It's strongly recommended to set a unique reference ID using WithReference if you plan to cancel, pause, or resume the scheduled message.
	//   - If no reference is set, an automatic one will be generated internally, which may not be easily retrievable for future operations.
	//   - The cron expression must follow the format supported by the scheduler (typically 6 or 5 fields depending on implementation).
	ScheduleWithCron(ctx context.Context, message any, pid *PID, cronExpression string, opts ...ScheduleOption) error
	// CancelSchedule cancels the schedule registered under the given reference, stopping any
	// future deliveries for it.
	//
	// In cluster mode each node runs its own copy of the schedule, so CancelSchedule only
	// cancels the copy on the node it is called on; call it on every node that registered the
	// schedule to stop it cluster-wide.
	//
	// It returns an error if no schedule is registered under the reference on this node (for
	// example when it was never scheduled, already delivered, or already canceled).
	CancelSchedule(reference string) error
	// PauseSchedule pauses a previously scheduled message that was set to be delivered to a target actor (PID).
	//
	// This function temporarily halts the delivery of the scheduled message. It can be resumed later using a corresponding resume mechanism,
	// depending on the scheduler's capabilities. If the message has already been delivered or cannot be found, an error is returned.
	//
	// Parameters:
	//   - reference: The message reference previously used when scheduling the message
	//
	// Returns:
	//   - error: An error is returned if the scheduled message cannot be found, has already been delivered, or cannot be paused.
	PauseSchedule(reference string) error
	// ResumeSchedule resumes a previously paused scheduled message intended for delivery to a target actor (PID).
	//
	// This function reactivates a scheduled message that was previously paused, allowing it to continue toward delivery.
	// If the message has already been delivered, canceled, or cannot be found, an error is returned.
	//
	// Parameters:
	//   - reference: The message reference previously used when scheduling the message
	//
	// Returns:
	//   - error: An error is returned if the scheduled message cannot be found, was never paused, has already been delivered, or cannot be resumed.
	ResumeSchedule(reference string) error
	// ListSchedules returns a read-only snapshot of every schedule currently known to the scheduler:
	// its reference and its target, an actor path or a Grain identity.
	//
	// It has no effect on the schedules themselves. A schedule stops appearing once it has been
	// canceled via CancelSchedule or, for one-shot schedules created via ScheduleOnce or
	// ScheduleGrainOnce, once it has fired and been delivered.
	ListSchedules() []ScheduleInfo
	// PeersAddress returns the actor system address known in the cluster. That address is used by other nodes to communicate with the actor system.
	// This address is empty when cluster mode is not activated
	PeersAddress() string
	// Register registers an actor for future use. This is necessary when creating an actor remotely
	Register(ctx context.Context, actor Actor) error
	// Deregister removes a registered actor from the registry
	Deregister(ctx context.Context, actor Actor) error
	// Logger returns the logger sets when creating the actor system
	Logger() log.Logger
	// Host returns the actor system node host address
	// This is the bind address for remote communication
	Host() string
	// Port returns the actor system node port.
	// This is the bind port for remote communication
	Port() int
	// Uptime is the number of seconds since the actor system started
	Uptime() int64
	// Running returns true when the actor system is running
	Running() bool
	// Run starts the actor system, blocks on the signals channel, and then
	// gracefully shuts the application down.
	// It's designed to make typical applications simple to run.
	// All of Run's functionality is implemented in terms of the exported
	// Start and Stop methods. Applications with more specialized needs
	// can use those methods directly instead of relying on Run.
	Run(ctx context.Context, startHook func(ctx context.Context) error, stopHook func(ctx context.Context) error)
	// TopicActor returns the topic actor, a system-managed actor responsible for handling
	// publish-subscribe (pub-sub) functionality within the actor system.
	//
	// The topic actor maintains a registry of subscribers (actors) per topic and ensures
	// that messages published to a topic are delivered to all registered subscribers.
	//
	// Requirements:
	//   - The topic actor is started by the WithPubSub() option, and in cluster mode.
	//
	// Cluster Behavior:
	//   - In cluster mode, a message published to a topic on one node is forwarded once to the
	//     topic actor of every other node, which delivers it to its local subscribers.
	//
	// Usage:
	//   system := NewActorSystem("sys", WithPubSub())
	//
	// Returns the actor reference for the topic actor.
	TopicActor() *PID
	// TopicStats returns a snapshot of the given topic's subscription state across
	// the cluster. In non-clustered mode, TopicInstanceCount is 0 or 1 based on
	// local subscribers.
	TopicStats(ctx context.Context, topic string, timeout time.Duration) (*TopicStats, error)
	// Replicator returns the PID of the local CRDT Replicator system actor.
	// Returns nil if CRDT replication is not enabled via ClusterConfig.WithCRDT.
	Replicator() *PID
	// Extensions returns a slice of all registered extensions in the ActorSystem.
	//
	// This allows system-level introspection or iteration over all available extensions.
	// It can be useful for diagnostics, monitoring, or applying configuration across all extensions.
	//
	// Returns:
	//   - []extension.Extension: A list of all registered extensions.
	Extensions() []extension.Extension
	// Extension retrieves a specific registered extension by its unique ID.
	//
	// This method allows actors or system components to access a specific Extension
	// instance that was previously registered using WithExtensions.
	//
	// Parameters:
	//   - extensionID: The unique identifier of the extension to retrieve.
	//
	// Returns:
	//   - extension.Extension: The registered extension with the given ID, or nil if not found.
	Extension(extensionID string) extension.Extension
	// Inject provides a way to register shared dependencies with the ActorSystem.
	//
	// These dependencies — such as clients, services, or repositories — will be injected
	// into actors that declare them as required when using SpawnOptions.
	//
	// This mechanism ensures actors are provisioned consistently with the resources they
	// depend on, even when they're relocated (e.g., during failover or rescheduling in a
	// distributed cluster environment).
	//
	// Actors can retrieve these dependencies via their context, enabling decoupled,
	// testable, and runtime-injected configurations.
	//
	// Returns an error if the actor system has not started.
	Inject(dependencies ...extension.Dependency) error
	// GrainIdentity retrieves or activates a Grain (virtual actor) identified by the given name.
	//
	// This method ensures that a Grain with the specified name exists in the system. If the Grain is not already active,
	// it will be created using the provided factory function. Grains are virtual actors that are automatically managed
	// and can be transparently activated or deactivated based on usage.
	//
	// Parameters:
	//   - ctx: Context for cancellation and timeout control.
	//   - name: The unique name identifying the Grain.
	//   - factory: A function that creates a new Grain instance if activation is required.
	//	 - opts: Optional GrainOptions to customize the Grain's activation behavior (e.g., activation timeout, retries).
	//
	// Returns:
	//   - *GrainIdentity: The identity object representing the located or newly activated Grain.
	//   - error: An error if the Grain could not be found, created, or activated.
	//
	// Note:
	//   - This method abstracts away the details of Grain lifecycle management.
	//   - Use this to obtain a reference to a Grain for message passing or further operations.
	//
	// Deprecated: use the package-level GrainOf function instead. GrainOf derives the grain kind
	// from its type parameter, requires no factory, and only constructs the grain (as a zero value)
	// when local activation is needed. The factory-based path remains functional but will be
	// removed in a future major release.
	GrainIdentity(ctx context.Context, name string, factory GrainFactory, opts ...GrainOption) (*GrainIdentity, error)
	// AskGrain sends a synchronous request message to a Grain (virtual actor) identified by the given identity.
	//
	// This method locates or activates the target Grain (locally or in the cluster), sends the provided
	// protobuf message, and waits for a response or error. The request will block until a response is received,
	// the context is canceled, or the timeout elapses.
	//
	// In a cluster, the registry entry of an owner that is gone is released by the call itself. When the
	// message did not run, because the owner refused it while shutting down or had left the cluster before
	// the request could be sent, the message is sent once more in the same call, to the grain re-activated on
	// this node with its recorded configuration, within what is left of the timeout. When the
	// owner left the cluster with the message in flight, the entry is released and the transport error is
	// returned without sending the message again, since it may have run before the owner died; the next
	// call reaches the grain on a live node.
	//
	// Parameters:
	//   - ctx: Context for cancellation and timeout control.
	//   - identity: The unique identity of the Grain.
	//   - message: The protobuf message to send to the Grain.
	//   - timeout: The maximum duration to wait for a response.
	//
	// Returns:
	//   - response: The response message from the Grain, if successful.
	//   - error: An error if the request fails, times out, or the system is not started.
	AskGrain(ctx context.Context, identity *GrainIdentity, message any, timeout time.Duration) (response any, err error)
	// TellGrain sends an asynchronous message to a Grain (virtual actor) identified by the given identity.
	//
	// This method locates or activates the target Grain (locally or in the cluster) and delivers the provided
	// protobuf message. No response payload is returned. By default the call waits for the grain to acknowledge
	// the message through NoErr, Err or Unhandled, bounded by DefaultGrainRequestTimeout, and returns the error
	// the handler reported, if any. With WithOneWay the call returns as soon as the message is enqueued in the
	// grain mailbox; a failure the handler reports is recorded as a deadletter instead of reaching the caller.
	//
	// In a cluster, the registry entry of an owner that is gone is released by the call itself. When the
	// message did not run, because the owner refused it while shutting down or had left the cluster before
	// the request could be sent, the message is sent once more in the same call, to the grain re-activated on
	// this node with its recorded configuration, within what is left of DefaultGrainRequestTimeout. When the
	// owner left the cluster with the message in flight, the entry is released and the transport error is
	// returned without sending the message again, since it may have run before the owner died; the next
	// call reaches the grain on a live node.
	//
	// Parameters:
	//   - ctx: Context for cancellation and timeout control.
	//   - identity: The unique identity of the Grain.
	//   - message: The protobuf message to send to the Grain.
	//   - opts: Per-call options, such as WithOneWay.
	//
	// Returns:
	//   - error: An error if the message could not be delivered or the system is not started.
	TellGrain(ctx context.Context, identity *GrainIdentity, message any, opts ...TellGrainOption) error
	// Grains retrieves a list of all active Grains (virtual actors) in the system.
	//
	// Grains are virtual actors that are automatically managed by the actor system. This method returns a slice of
	// GrainIdentity objects representing the currently active Grains. In cluster mode, it attempts to aggregate Grains
	// across all nodes in the cluster; if the cluster request fails, only locally active Grains will be returned.
	//
	// Use this method with caution, as scanning for all Grains (especially in a large cluster) may impact system performance.
	// The timeout parameter defines the maximum duration for cluster-based requests before they are terminated.
	//
	// Parameters:
	//   - ctx: Context for cancellation and timeout control.
	//   - timeout: The maximum duration to wait for cluster-based queries.
	//
	// Returns:
	//   - []*GrainIdentity: A slice of GrainIdentity objects for all active Grains.
	//
	// Note:
	//   - This method abstracts away the details of Grain lifecycle management.
	//   - Use this to obtain references to all active Grains for monitoring, diagnostics, or administrative purposes.
	Grains(ctx context.Context, timeout time.Duration) []*GrainIdentity
	// NoSender returns a special PID that represents an anonymous / absent sender.
	//
	// Use this PID when sending or scheduling messages for which no sender is expected. The PID
	// is meaningful only for local messaging and is not routable across the network.
	//
	// In remote scenarios use address.NoSender(), which encodes the appropriate
	// network address semantics for a no-sender value.
	//
	// Notes:
	//  - The returned PID should be used as the Sender in envelopes, not as a target
	//    destination for Send operations.
	//  - The value is stable for local use and intended to explicitly indicate the
	//    absence of a sender (as opposed to nil).
	NoSender() *PID
	// PeersPort returns the port known in the cluster.
	// That port is used by other nodes to communicate with this actor system.
	// This port is zero when cluster mode is not activated
	PeersPort() int
	// DiscoveryPort returns the port used for service discovery.
	// This port is zero when cluster mode is not activated
	DiscoveryPort() int
	// Peers returns a best-effort snapshot of currently known peer nodes in the cluster.
	//
	// Behavior:
	//   - Requires cluster mode. If clustering is disabled, an empty slice is returned
	//     and ErrClusterDisabled may be reported depending on the implementation.
	//   - Returns an eventually consistent view of membership as observed by this node.
	//     The result can be stale or incomplete while membership information propagates.
	//   - If the lookup exceeds the provided timeout or fails, a partial snapshot may
	//     be returned (possibly empty) along with a non-nil error.
	//
	// Concurrency and Ordering:
	//   - The returned slice is a point-in-time snapshot. Cluster membership can change
	//     immediately after the call returns.
	//   - The order of peers is unspecified and should not be relied upon.
	//
	// Parameters:
	//   - ctx: Context for cancellation and deadline control.
	//   - timeout: Maximum duration allowed for cluster membership lookup.
	//
	// Returns:
	//   - []*remote.Peer: Zero or more peer descriptors known to this node at call time.
	//   - error: May be non-nil if the lookup timed out, was canceled, or another error occurred.
	//
	// Possible Errors:
	//   - ErrActorSystemNotStarted: The actor system has not been started.
	//   - ErrClusterDisabled: Clustering is not enabled for this node.
	//   - context.DeadlineExceeded: The operation exceeded the supplied timeout.
	//   - context.Canceled: The context was canceled.
	//   - Other transient network/storage errors from the underlying cluster engine.
	//
	// Example:
	//   ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	//   defer cancel()
	//
	//   peers, err := system.Peers(ctx, 2*time.Second)
	//   if err != nil {
	//       system.Logger().Warnf("peer lookup returned an error: %v", err)
	//   }
	//   for _, p := range peers {
	//       // Use p (e.g., p.Path(), p.Host(), p.Port(), etc.)
	//   }
	Peers(ctx context.Context, timeout time.Duration) ([]*remote.Peer, error)
	// IsLeader returns true if the current node is the cluster leader.
	//
	// Behavior:
	//   - Requires cluster mode. If clustering is disabled, false is returned
	//     along with ErrClusterDisabled.
	//   - The leader is determined by the underlying cluster engine and may change
	//     over time as nodes join/leave or failures occur.
	//
	// Parameters:
	//   - ctx: Context for cancellation and deadline control.
	//
	// Returns:
	//   - bool: True if this node is the current cluster leader; false otherwise.
	//   - error: May be non-nil if clustering is disabled or another error occurred.
	//
	// Possible Errors:
	//   - ErrActorSystemNotStarted: The actor system has not been started.
	//   - ErrClusterDisabled: Clustering is not enabled for this node.
	//   - context.Canceled: The context was canceled.
	//   - Other transient errors from the underlying cluster engine.
	//
	// Example:
	//   ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	//   defer cancel()
	//
	//   isLeader, err := system.IsLeader(ctx)
	//   if err != nil {
	//       system.Logger().Errorf("failed to determine cluster leader status: %v", err)
	//   } else if isLeader {
	//       system.Logger().Info("this node is the cluster leader")
	//   } else {
	//       system.Logger().Info("this node is not the cluster leader")
	//   }
	IsLeader(ctx context.Context) (bool, error)
	// Leader returns the current cluster leader peer information.
	//
	// Behavior:
	//   - Requires cluster mode. If clustering is disabled, nil is returned
	//     along with ErrClusterDisabled.
	//   - The leader is determined by the underlying cluster engine and may change
	//     over time as nodes join/leave or failures occur.
	//
	// Parameters:
	//   - ctx: Context for cancellation and deadline control.
	//
	// Returns:
	//   - *remote.Peer: The current cluster leader peer, or nil if not available.
	//   - error: May be non-nil if clustering is disabled or another error occurred.
	//
	// Possible Errors:
	//   - ErrActorSystemNotStarted: The actor system has not been started.
	//   - ErrClusterDisabled: Clustering is not enabled for this node.
	//   - context.Canceled: The context was canceled.
	//   - Other transient errors from the underlying cluster engine.
	// Example:
	//   ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	//   defer cancel()
	//
	//   leader, err := system.Leader(ctx)
	//   if err != nil {
	//       system.Logger().Errorf("failed to retrieve cluster leader: %v", err)
	//   } else if leader != nil {
	//       system.Logger().Infof("current cluster leader is at %s", leader.RemotingAddress())
	//   } else {
	//       system.Logger().Info("no cluster leader is currently elected")
	//   }
	Leader(ctx context.Context) (leader *remote.Peer, err error)
	// DataCenterReady reports whether the multi-datacenter controller is operational.
	//
	// The controller is considered ready when:
	//   - Multi-DC mode is enabled (cluster mode with a datacenter config)
	//   - The controller has started successfully
	//   - The cache has been refreshed at least once
	//
	// Returns true immediately if multi-DC mode is not enabled, as there is no
	// DC controller to wait for.
	//
	// This method is intended for use in readiness probes (e.g., Kubernetes readinessProbe)
	// to gate traffic until the controller has a usable view of active data centers.
	//
	// Note: Ready does not guarantee the cache is fresh; the controller uses
	// MaxCacheStaleness internally to determine routing behavior.
	DataCenterReady() bool
	// DataCenterLastRefresh returns the time of the last successful datacenter cache refresh.
	//
	// Returns the zero time if:
	//   - Multi-DC mode is not enabled
	//   - The cache has never been refreshed
	//
	// This can be used for debugging, monitoring, or custom readiness logic that
	// requires more granular control than DataCenterReady provides.
	DataCenterLastRefresh() time.Time
	// RegisterGrainKind registers a Grain kind in the local registry.
	//
	// Registration associates the Grain's kind (as returned by the Grain implementation) with the
	// factory/metadata used by the actor system to instantiate that kind on demand.
	//
	// This is required for:
	//   - Remote activation/recreation: when another node asks this node to activate a Grain of a given kind.
	//   - Lazy/local activation: when a GrainIdentity is resolved locally via kind lookup.
	RegisterGrainKind(ctx context.Context, kind Grain) error
	// DeregisterGrainKind removes a previously registered Grain kind from the local registry.
	//
	// Deregistration affects future activations that rely on kind lookup (e.g. remote activation/recreation
	// requests and lazy/local activation when a GrainIdentity is resolved by kind). It does not stop or
	// deactivate already-running Grain instances of that kind; it only prevents new activations via the
	// registry.
	DeregisterGrainKind(ctx context.Context, kind Grain) error

	// ScheduleGrainOnce schedules a one-time delivery of a message to the Grain identified by the given identity after a given delay.
	//
	// The message is delivered exactly once to the target Grain after the specified duration has elapsed.
	// This is a fire-and-forget scheduling mechanism: once delivered, the message is not retried or repeated.
	//
	// This method is location-transparent: when the schedule fires, the Grain is located, or activated, wherever it
	// lives, locally or on another node when clustering is enabled. A Grain that has been passivated in the meantime
	// is activated again by the delivery.
	//
	// Parameters:
	//   - ctx: The context for managing cancellation and deadlines.
	//   - message: The message to deliver.
	//   - identity: The identity of the Grain that will receive the message.
	//   - delay: The duration to wait before delivering the message.
	//   - opts: Optional ScheduleOption values such as WithReference to control scheduling behavior.
	//
	// Returns:
	//   - error: An error is returned if the identity is invalid or if scheduling fails due to internal errors.
	//
	// Note:
	//   - It's strongly recommended to set a unique reference ID using WithReference if you intend to cancel, pause, or resume the message later.
	//   - If no reference is set, an automatic one will be generated, which may not be easily retrievable.
	//   - As with TellGrain, activating a Grain that is not active requires its kind to be registered (see RegisterGrainKind).
	ScheduleGrainOnce(ctx context.Context, message any, identity *GrainIdentity, delay time.Duration, opts ...ScheduleOption) error
	// ScheduleGrain schedules a recurring message to be delivered to the Grain identified by the given identity at a fixed interval.
	//
	// This method sets up a message to be delivered repeatedly to the target Grain, with each delivery occurring
	// after the specified interval. The scheduling continues until it is explicitly canceled or the actor system stops.
	//
	// This method is location-transparent: on every tick, the Grain is located, or activated, wherever it lives,
	// locally or on another node when clustering is enabled. A Grain that has been passivated between two ticks
	// is activated again by the next delivery.
	//
	// Parameters:
	//   - ctx: The context for managing cancellation and deadlines.
	//   - message: The message to deliver at regular intervals.
	//   - identity: The identity of the Grain that will receive the message.
	//   - interval: The time duration between each delivery of the message.
	//   - opts: Optional ScheduleOption values such as WithReference to control scheduling behavior.
	//
	// Returns:
	//   - error: An error is returned if the identity is invalid or if scheduling fails due to internal errors.
	//
	// Note:
	//   - It's strongly recommended to set a unique reference ID using WithReference if you plan to cancel, pause, or resume the scheduled message.
	//   - If no reference is set, an automatic one will be generated internally, which may not be easily retrievable for later operations.
	//   - This method does not provide built-in delivery guarantees such as at-least-once or exactly-once semantics; ensure idempotency where needed.
	//   - As with TellGrain, activating a Grain that is not active requires its kind to be registered (see RegisterGrainKind).
	ScheduleGrain(ctx context.Context, message any, identity *GrainIdentity, interval time.Duration, opts ...ScheduleOption) error
	// ScheduleGrainWithCron schedules a message to be delivered to the Grain identified by the given identity using a cron expression.
	//
	// This method enables flexible time-based scheduling using standard cron syntax, allowing you to specify complex recurring schedules.
	// The message is delivered to the target Grain according to the schedule defined by the cron expression.
	//
	// This method is location-transparent: on every tick, the Grain is located, or activated, wherever it lives,
	// locally or on another node when clustering is enabled. A Grain that has been passivated between two ticks
	// is activated again by the next delivery.
	//
	// Parameters:
	//   - ctx: The context for managing cancellation and deadlines.
	//   - message: The message to deliver.
	//   - identity: The identity of the Grain that will receive the message.
	//   - cronExpression: A standard cron-formatted string (e.g., "0 */5 * * * *") representing the schedule.
	//   - opts: Optional ScheduleOption values such as WithReference to control scheduling behavior.
	//
	// Returns:
	//   - error: An error is returned if the cron expression or the identity is invalid, or if scheduling fails due to internal errors.
	//
	// Note:
	//   - In cluster mode the message is delivered exactly once per trigger tick across the
	//     cluster, WithReference is required (the call is rejected with
	//     ErrScheduleReferenceRequired otherwise), and the cron expression is evaluated in
	//     UTC so every node computes the same tick instants. Outside cluster mode the
	//     expression is evaluated in the process's local timezone.
	//   - It's strongly recommended to set a unique reference ID using WithReference if you plan to cancel, pause, or resume the scheduled message.
	//   - If no reference is set, an automatic one will be generated internally, which may not be easily retrievable for future operations.
	//   - The cron expression must follow the format supported by the scheduler (typically 6 or 5 fields depending on implementation).
	//   - As with TellGrain, activating a Grain that is not active requires its kind to be registered (see RegisterGrainKind).
	ScheduleGrainWithCron(ctx context.Context, message any, identity *GrainIdentity, cronExpression string, opts ...ScheduleOption) error

	// handleRemoteAsk handles a synchronous message to another actor and expect a response.
	// This block until a response is received or timed out.
	handleRemoteAsk(ctx context.Context, to *PID, message any, timeout time.Duration) (response any, err error)
	// handleRemoteTell handles an asynchronous message to an actor. The
	// caller may pass a pre-resolved sender PID; callers that don't have one
	// (or only have an ad-hoc NoSender) can pass the system's NoSender and
	// let toReceiveContext materialise the sender from the wire message.
	handleRemoteTell(ctx context.Context, from *PID, to *PID, message any) error
	// putActorOnCluster synchronously writes the actor's registry record to
	// the cluster store
	putActorOnCluster(ctx context.Context, actor *PID) error
	// completeSpawn attaches pid to the tree under parent, registers
	// death-watch supervision, and synchronously publishes the registry
	// record to the cluster. On publication failure the actor is stopped so
	// a failed spawn leaves nothing behind, and the error is returned.
	completeSpawn(ctx context.Context, parent, pid *PID) (*PID, error)
	// runSpawnActivation serializes concurrent local spawns sharing the same
	// actor identity (key) so a name yields exactly one PID under concurrency.
	// The wait is bounded by ctx; see the implementation for the full contract.
	runSpawnActivation(ctx context.Context, key string, fn func() (*PID, error)) (*PID, error)
	// getCluster returns the cluster engine
	getCluster() cluster.Cluster
	// tree returns the actors tree
	tree() *tree
	// getRemoteWatchRegistry returns the remote watch registry
	getRemoteWatchRegistry() *remoteWatchRegistry
	// getRemoteWatchTimeout returns the deadline applied to remote
	// PID.Watch / PID.UnWatch RPCs
	getRemoteWatchTimeout() time.Duration
	// getInitTimeout returns the actor system's default init timeout
	getInitTimeout() time.Duration
	// getDefaultSupervisor returns the supervisor given to actors spawned without one
	getDefaultSupervisor() *sup.Supervisor

	beginRelocation(peerAddress string, peerState *internalpb.PeerState) bool
	relocationJob(peerAddress string) (*internalpb.PeerState, bool)
	endRelocation(peerAddress string)
	// recordRelocationMetrics records the duration and relocated/failed item
	// counts of a single departed node's relocation. It is a no-op when metrics
	// are disabled.
	recordRelocationMetrics(ctx context.Context, departed string, duration time.Duration, relocated, failed int)
	// reportAbortedRelocation applies the shared accounting for a relocation
	// that could not run to completion (peer enumeration failure, worker spawn
	// failure or abnormal worker death). It releases lazy grain directory
	// entries locally and publishes a RelocationFailed event plus failure
	// metrics using the same rule as the normal per-item path.
	reportAbortedRelocation(ctx context.Context, pid *PID, peersAddress string, peerState *internalpb.PeerState, elapsed time.Duration, cause error)
	// isEndpointRelocating reports whether addr resolves to a remoting endpoint
	// whose host recently left the cluster and is still within its handoff
	// window.
	isEndpointRelocating(addr *address.Address) bool
	// relocationInFlight reports whether any departed endpoint is still within
	// its handoff window.
	relocationInFlight() bool
	// recordRelocationHandoff records that a name-based send was buffered and
	// retried while its target was relocating. It is a no-op when metrics are
	// disabled.
	recordRelocationHandoff(ctx context.Context)
	// getNodeRoles returns the roles advertised by the local node, used to
	// decide whether the leader is an eligible relocation target for a
	// role-constrained actor.
	getNodeRoles() []string
	// clusterReadTimeout returns the user-configured cluster read timeout, or
	// fallback when clustering is not configured or the value is unset.
	clusterReadTimeout(fallback time.Duration) time.Duration
	recreateActorFromWire(ctx context.Context, props *internalpb.Actor, departedNode string) error
	recreateGrainFromWire(ctx context.Context, grain *internalpb.Grain, departedNode string) error
	releaseGrainForLazyRelocation(ctx context.Context, grain *internalpb.Grain, departedNode string) error
	getRootGuardian() *PID
	getSystemGuardian() *PID
	getUserGuardian() *PID
	getDeathWatch() *PID
	getDeadletter() *PID
	getAskTimeout() time.Duration
	getSingletonManager() *PID
	getRelocator() *PID
	getReflection() *reflection
	isStopping() bool
	getRemoting() remoteclient.Client
	// getLogger returns the system logger without taking the system lock. The
	// logger is set at construction and never replaced, so a PID can read it
	// from any path, including ones that run under the system lock.
	getLogger() log.Logger
	// getEventsStream returns the system's event stream, set at construction.
	getEventsStream() eventstream.Stream
	// resolveReliableCompanion returns the live reliable-delivery controller
	// bound to the named endpoint's current incarnation using local-first
	// resolution, falling back to the explicitly addressed peer node when peer
	// is set and to the cluster registry otherwise.
	resolveReliableCompanion(ctx context.Context, endpointName string, role ReliableControllerRole, peer *reliablePeerAddress) (*PID, error)
	// authenticateWorkPullingWorker verifies that sender is the live consumer
	// companion of an endpoint whose consumer configuration names producerName.
	authenticateWorkPullingWorker(ctx context.Context, sender *PID, producerName string) (*PID, string, error)
	getGrains() *xsync.Map[string, *grainPID]
	// routeAsyncReply delivers a response to whoever awaits the given correlation
	// ID, using the reply target carried on the originating request.
	routeAsyncReply(ctx context.Context, from *PID, replyTo *commands.AsyncReplyTo, correlationID string, message any, failure error) error
	// deliverAsyncEnvelope routes an async envelope to the grain that must
	// process it, activating the grain or forwarding to its owning node.
	deliverAsyncEnvelope(ctx context.Context, id *GrainIdentity, envelope any) error
	// getLateGrainMessages returns the queues of messages that reached a grain instance after it deactivated.
	getLateGrainMessages() *lateGrainMessages
	// localSendGrain delivers a message to the grain on this node, activating it when needed.
	localSendGrain(ctx context.Context, id *GrainIdentity, message any, timeout time.Duration, mode grainContextMode) (any, error)
	recreateGrain(ctx context.Context, props *internalpb.Grain) error
	grainOf(ctx context.Context, grainType Grain, name string, opts ...GrainOption) (*GrainIdentity, error)
	decreaseActorsCounter()
	increaseActorsCounter()
	passivationManager() *passivationManager
	dispatcherNamed(name string) *dispatcher
	getClusterStore() cluster.Store
	getDataCenterController() *datacentercontroller.Controller
	getDataCenterConfig() *datacenter.Config
	// recordActorSpawned counts a completed spawn against the actor's kind.
	// System actors are excluded, the same gate the live-actor counter uses.
	recordActorSpawned(pid *PID)
	// recordActorStopped counts a completed shutdown against the actor's kind.
	// System actors are excluded, and so is the teardown embedded in a restart:
	// restart churn belongs to actor.restart.count alone.
	recordActorStopped(pid *PID)
	// recordActorPassivated counts a completed passivation against the actor's
	// kind. System actors are excluded.
	recordActorPassivated(pid *PID)
	// lowCardinalityMetrics reports whether the per-actor instruments are
	// reported once per actor kind instead of once per actor.
	lowCardinalityMetrics() bool
}

// actorKindMetrics accumulates the actor lifecycle edges observed for a single
// actor kind. The actor system keeps one entry per kind and the system-level
// metrics callback observes all three counters once per kind per scrape.
type actorKindMetrics struct {
	// spawned counts the actors of this kind whose spawn completed.
	spawned atomic.Int64
	// stopped counts the actors of this kind that were shut down, excluding the
	// teardown embedded in a restart and excluding passivation.
	stopped atomic.Int64
	// passivated counts the actors of this kind that passivated.
	passivated atomic.Int64
	// observeOptions caches the OTel attribute set naming the actor system and
	// the kind. It is built once when the entry is created, so a scrape builds
	// no attribute set of its own.
	observeOptions []otelmetric.ObserveOption
}

// actorSystem is the only implementation of ActorSystem: the collection of
// actors on a given node. Run one per process; this is not enforced (see
// NewActorSystem).
type actorSystem struct {
	_ locker.NoCopy
	// hold the actors tree in the system
	actors *tree
	// tracks remote watch relationships separately from the pid tree.
	// Sparse: empty for actor systems that do not participate in remote
	// watching.
	remoteWatches *remoteWatchRegistry

	// states whether the actor system has started or not
	started  atomic.Bool
	starting atomic.Bool

	// Specifies the actor system name
	name string
	// Specifies the logger to use in the system
	logger log.Logger

	// Specifies how long the sender of a message should wait to receive a reply
	// when using SendReply. The default value is 5s
	askTimeout time.Duration
	// Canonical "host:port" this node is known by to peers (the sanitized
	// remoting bind address), precomputed once at remoting startup so
	// per-message handlers do not rebuild it.
	remoteHostPort string
	// listenHost is the address the remoting server listens on. It is the
	// wildcard when one was configured, so the server binds every interface
	// while BindAddr() names this node to peers, and the sanitized bind
	// address otherwise, in which case both are the same.
	listenHost string
	// Specifies the deadline applied to remote PID.Watch / PID.UnWatch RPCs.
	// The default value is DefaultRemoteWatchTimeout (5s).
	remoteWatchTimeout time.Duration
	// Specifies the shutdown timeout. The default value is DefaultShutdownTimeout (5 minutes)
	shutdownTimeout time.Duration
	// Specifies the maximum of retries to attempt when the actor
	// initialization fails. The default value is 5
	actorInitMaxRetries int
	// Specifies the actors initialization timeout
	// The default value is 1s
	actorInitTimeout time.Duration

	// Specifies whether remoting is enabled.
	// This allows to handle remote messaging
	remotingEnabled atomic.Bool
	remoting        remoteclient.Client

	// Specifies the remoting server
	remoteServer *inet.RemotingServer
	remoteConfig *remote.Config

	// coalescedFailureQueue receives whole-batch failures surfaced by the
	// outbound RemoteTell coalescer. A dedicated goroutine drains it and
	// publishes each failed message to the local dead-letter actor, keeping
	// the coalescer's writer goroutine unblocked by the fan-out work.
	coalescedFailureQueue chan coalescedFailure
	coalescedFailureWG    sync.WaitGroup

	// cluster settings
	clusterEnabled  atomic.Bool
	cluster         cluster.Cluster
	eventsQueue     <-chan *cluster.Event
	partitionHasher hash.Hasher
	clusterNode     *discovery.Node

	// help protect some the fields to set
	locker sync.RWMutex

	// specifies the events stream
	eventsStream eventstream.Stream

	// specifies the message scheduler
	scheduler *scheduler

	// dispatcher drives the shared worker pool that processes actor
	// mailboxes. Created in Start, torn down non-blockingly in shutdown.
	dispatcher *dispatcher

	// dispatcherThroughput is the per-turn message budget applied to the
	// dispatcher at construction time. Set via WithThroughputBudget.
	dispatcherThroughput int

	// dispatcherWorkers is the size of the dispatcher's worker pool, applied
	// at construction time. Zero means dispatcherWorkerCount. Set via
	// WithDispatcherPoolSize.
	dispatcherWorkers int

	// dispatcherPools holds the size of every named worker pool declared with
	// WithDispatcherPool, by name, until NewActorSystem has built the pools
	// from it. Nil when none was declared, and again once they are built.
	dispatcherPools map[string]int

	// dispatchers holds the named worker pools built from dispatcherPools, the
	// dispatchers of the actors and grains spawned with WithDispatcher and
	// WithGrainDispatcher. They start and stop with the default dispatcher.
	dispatchers map[string]*dispatcher

	// grainDefaultOptions holds the grain options declared per kind with
	// WithGrainDefaultOptions, keyed by the kind's name. They apply wherever a
	// grain of the kind is configured: under the options of a GrainOf call,
	// under the options a registry record carries, and alone for a bare
	// send that creates the grain.
	grainDefaultOptions map[string][]GrainOption

	// manages passivation deadlines without per-actor goroutines
	passivator *passivationManager

	defaultSupervisor          *sup.Supervisor
	defaultPassivationStrategy passivation.Strategy

	registry   types.Registry
	reflection *reflection

	clusterConfig *ClusterConfig

	relocator        *PID
	rootGuardian     *PID
	userGuardian     *PID
	systemGuardian   *PID
	deathWatch       *PID
	deadletter       *PID
	singletonManager *PID
	topicActor       *PID
	replicator       *PID
	// noSender is the sentinel sender of messages sent from outside an actor.
	// Spawned once at start and read lock-free by NoSender on every external
	// send.
	noSender         atomic.Pointer[PID]
	peerStatesWriter *PID

	startedAt atomic.Int64
	// relocationJobs tracks the in-flight relocations by departed peer address,
	// each holding the departed node's peer state snapshot. An entry is added
	// when the leader dispatches a rebalance and removed on completion, so a
	// node address that departs again after a completed relocation is
	// rebalanced again while duplicate NodeLeft events for an in-flight
	// relocation are ignored.
	relocationJobs       map[string]*internalpb.PeerState
	relocationJobsLocker sync.Mutex

	// peerRemotingPorts caches each known peer's remoting port keyed by its
	// peers address (host:peersPort). It exists so crash recovery can identify
	// a departed node's registry records: a NodeLeft event only carries the
	// peers address, but actor/grain records key on the remoting address, and a
	// crashed node is already gone from membership when the event arrives. The
	// cache is populated from live membership on cluster events and consulted on
	// NodeLeft when no graceful-shutdown snapshot exists.
	peerRemotingPorts *xsync.Map[string, int]

	// relocatingEndpoints records the remoting endpoints (host:port) of nodes
	// that recently left the cluster while relocation is enabled, each retained
	// for a bounded handoff window. Senders consult it to mask the window in
	// which a departed node's actors are being recreated on a survivor: a send
	// routed by name to such an endpoint is briefly retried (re-resolving the
	// target) instead of failing with a connection error or a spurious "actor
	// not found". Entries expire on their own, so steady-state sends never pay
	// for this.
	relocatingEndpoints *xsync.TTLMap[string, types.Unit]

	// recentDepartures records the peers addresses of nodes that left within the
	// correlated-departure window, each retained for that window. It lets the
	// registry repair-on-departure detect a correlated (multi-node) failure: at
	// replicaCount > 1 the repair is normally skipped because olric promotes
	// backups, but olric only tolerates replicaCount-1 simultaneous losses, so
	// once this many nodes depart together the repair must still run to restore
	// entries whose every replica was lost. Entries expire on their own.
	recentDepartures *xsync.TTLMap[string, types.Unit]

	shutdownHooks []ShutdownHook

	actorsCounter      atomic.Uint64
	deadlettersCounter atomic.Uint64

	// membersJoinedCount and membersLeftCount total the cluster membership
	// events this node has observed. They are written only by the cluster
	// events loop goroutine and read by the metrics scrape callback, so a
	// non-cluster system never touches them.
	membersJoinedCount atomic.Uint64
	membersLeftCount   atomic.Uint64

	// actorKinds holds the actor lifecycle counters, keyed by actor kind. The
	// three edges they count (spawn, stop, passivation) each remove or add a
	// node in the tree, so no PID survives to carry them; the system does.
	actorKinds *xsync.Map[string, *actorKindMetrics]
	// actorKindsLocker serializes the creation of a missing actorKinds entry.
	// The map has no atomic get-or-create, and two goroutines racing to record
	// the first edge of a kind would otherwise each install an entry and lose
	// one of the two counts.
	actorKindsLocker sync.Mutex

	tlsInfo           *gtls.Info
	pubsubEnabled     atomic.Bool
	relocationEnabled atomic.Bool
	// messageRetention bounds how long the pub/sub topic actor remembers a
	// delivered message identifier in order to suppress duplicate deliveries.
	messageRetention time.Duration
	extensions       *xsync.Map[string, extension.Extension]

	shuttingDown atomic.Bool
	grains       *xsync.Map[string, *grainPID]
	// lateGrainMessages queues the messages that reached a grain instance
	// after it deactivated until they are sent to a fresh activation.
	lateGrainMessages lateGrainMessages
	// Caches parsed sender addresses of inbound remote messages so the hot
	// receive path skips address.Parse. Addresses are immutable, so entries
	// never go stale; the cache is flushed wholesale when it reaches
	// remoteSenderAddressCacheCap to stay bounded.
	remoteSenderAddresses *xsync.Map[string, *address.Address]
	grainBarrier          *grainActivationBarrier
	grainActivation       singleflight.Group
	// pendingAsks holds the callers blocked inside an ask against a reentrant
	// grain. Such a grain can reply from a later turn than the one that received
	// the request, so the reply is routed back by correlation ID instead of
	// through a channel bound to the delivered message.
	pendingAsks *pendingasks.Table
	// spawnActivation serializes concurrent local spawns of the same actor
	// identity so that only one PID is ever created and inserted into the tree,
	// keeping name-based spawns (including singletons) idempotent under
	// concurrency. Keyed by the actor address string (pid.ID()).
	spawnActivation  spawnActivationGroup
	evictionStrategy *EvictionStrategy
	evictionInterval time.Duration
	evictionStopSig  chan types.Unit

	metricProvider *metric.Provider
	// metricLowCardinality reports the per-actor instruments once per actor
	// kind instead of once per actor, set by WithLowCardinalityMetrics. It is
	// written once during construction and only read afterwards, by the metrics
	// callback and by each PID as it caches its observation attributes.
	metricLowCardinality bool
	// metricRegistrations holds the callbacks registered with the meter by
	// this Start, so that shutdown can unregister them: a meter keeps calling
	// a registered callback, and a system started again would otherwise be
	// observed twice, with the stopped system still reachable from the meter.
	metricRegistrations []otelmetric.Registration
	// relocationMetric holds the synchronous relocation instruments. It is nil
	// unless OpenTelemetry metrics are enabled, so all recording is guarded.
	relocationMetric *metric.RelocationMetric

	clusterStore cluster.Store

	dataCenterController        *datacentercontroller.Controller
	dataCenterControllerMutex   sync.Mutex
	dataCenterLeaderTicker      *ticker.Ticker
	dataCenterLeaderStopWatch   chan types.Unit
	dataCenterLeaderMutex       sync.Mutex
	dataCenterReconcileInFlight atomic.Bool
}

var (
	// enforce compilation error when all methods of the ActorSystem interface are not implemented
	// by the struct actorSystem
	_ ActorSystem = (*actorSystem)(nil)
)

// NewActorSystem creates and configures a new ActorSystem instance.
//
// The actor system is the root container for all actors on a node. Run one ActorSystem per
// process: this is not enforced, and several systems can run side by side in one process as
// long as their remoting and cluster ports differ. In cluster mode, the system name must be
// identical across all nodes.
//
// Options allow customization of logging, clustering, remoting, pub/sub, TLS, extensions, and more.
// The returned ActorSystem is not started; use Start or Run to initialize it.
//
// Parameters:
//   - name: Unique name for the actor system (required; must match across cluster nodes).
//   - opts: Optional configuration options (see WithLogger, WithCluster, WithPubSub, etc).
//
// Returns:
//   - ActorSystem: The configured actor system instance.
//   - error: If the name is invalid, options are misconfigured, or required settings are missing.
//
// Example:
//
//	system, err := NewActorSystem("my-system", WithLogger(myLogger), WithCluster(clusterConfig))
//	if err != nil {
//	    log.Fatalf("Failed to create actor system: %v", err)
//	}
//	if err := system.Start(ctx); err != nil {
//	    log.Fatalf("Failed to start actor system: %v", err)
//	}
//
// Notes:
//   - The actor system must be started before spawning actors.
//   - In cluster mode, ensure all nodes use the same system name and compatible options.
//   - Use Run for typical applications to handle signals
func NewActorSystem(name string, opts ...Option) (ActorSystem, error) {
	if name == "" {
		return nil, gerrors.ErrNameRequired
	}
	if match, _ := regexp.MatchString("^[a-zA-Z0-9][a-zA-Z0-9-_]*$", name); !match {
		return nil, gerrors.ErrInvalidActorSystemName
	}

	system := &actorSystem{
		name:                  name,
		logger:                log.NewZap(log.ErrorLevel, os.Stderr),
		actorInitMaxRetries:   DefaultInitMaxRetries,
		shutdownTimeout:       DefaultShutdownTimeout,
		eventsStream:          eventstream.New(),
		partitionHasher:       hash.DefaultHasher(),
		actorInitTimeout:      DefaultInitTimeout,
		eventsQueue:           make(chan *cluster.Event, 1),
		registry:              types.NewRegistry(),
		remoteConfig:          remote.DefaultConfig(),
		actors:                newTree(),
		remoteWatches:         newRemoteWatchRegistry(),
		remoteWatchTimeout:    DefaultRemoteWatchTimeout,
		shutdownHooks:         make([]ShutdownHook, 0),
		relocationJobs:        make(map[string]*internalpb.PeerState),
		peerRemotingPorts:     xsync.NewMap[string, int](),
		relocatingEndpoints:   xsync.NewTTLMap[string, types.Unit](relocationHandoffWindow),
		recentDepartures:      xsync.NewTTLMap[string, types.Unit](correlatedDepartureWindow),
		topicActor:            nil,
		extensions:            xsync.NewMap[string, extension.Extension](),
		grains:                xsync.NewMap[string, *grainPID](),
		remoteSenderAddresses: xsync.NewMap[string, *address.Address](),
		actorKinds:            xsync.NewMap[string, *actorKindMetrics](),
		pendingAsks:           pendingasks.New(),
		askTimeout:            DefaultAskTimeout,
		messageRetention:      DefaultMessageRetention,
		dispatcherThroughput:  dispatcherThroughput,
	}

	system.startedAt.Store(0)
	system.actorsCounter.Store(0)
	system.deadlettersCounter.Store(0)
	system.shuttingDown.Store(false)
	system.started.Store(false)
	system.starting.Store(false)
	system.relocationEnabled.Store(true)
	system.started.Store(false)
	system.remotingEnabled.Store(false)
	system.clusterEnabled.Store(false)
	system.pubsubEnabled.Store(false)

	system.reflection = newReflection(system.registry)
	system.defaultSupervisor = sup.NewSupervisor()
	system.defaultPassivationStrategy = passivation.NewTimeBasedStrategy(DefaultPassivationTimeout)
	system.passivator = newPassivationManager(system.logger)

	// apply the various options
	for _, opt := range opts {
		opt.Apply(system)
	}

	// The correlated-departure window must cover olric's re-replication time,
	// which is driven by the routing-table refresh cadence. That cadence is
	// user-configurable (WithClusterStateSyncInterval), so when it is stretched
	// beyond the default the window scales with it, keeping the compile-time
	// constant as a floor rather than a silent cap (see correlatedDepartureWindow).
	if system.clusterConfig != nil {
		if window := 2 * system.clusterConfig.clusterStateSyncInterval; window > correlatedDepartureWindow {
			system.recentDepartures = xsync.NewTTLMap[string, types.Unit](window)
		}
	}

	// build the dispatcher after options so tuning knobs like WithThroughputBudget take effect.
	// The floor of two keeps a sibling for work-stealing, and a worker free
	// while another one is held by a handler that waits inside its turn.
	workers := system.dispatcherWorkers
	if workers <= 0 {
		workers = dispatcherWorkerCount()
	}

	workers = max(workers, 2)
	system.dispatcher = newDispatcher(workers, system.dispatcherThroughput)

	// the named pools share the throughput budget and the floor of two; the
	// sizes have served their purpose once the pools exist
	system.dispatchers = make(map[string]*dispatcher, len(system.dispatcherPools))
	for name, size := range system.dispatcherPools {
		pool := newDispatcher(max(size, 2), system.dispatcherThroughput)
		pool.name = name
		system.dispatchers[name] = pool
	}

	system.dispatcherPools = nil

	if err := system.validate(); err != nil {
		return nil, err
	}

	return system, nil
}

// Run starts the actor system, blocks on the signals channel, and then
// gracefully shuts the application down and terminate the running processing.
// It's designed to make typical applications simple to run.
// The minimal GoAkt application looks like this:
//
//	NewActorSystem(name, opts).Run(ctx, startHook, stopHook)
//
// All of Run's functionality is implemented in terms of the exported
// Start and Stop methods. Applications with more specialized needs
// can use those methods directly instead of relying on Run.
func (x *actorSystem) Run(ctx context.Context, startHook func(ctx context.Context) error, stophook func(ctx context.Context) error) {
	if err := chain.
		New(chain.WithFailFast(), chain.WithContext(ctx)).
		AddContextRunner(startHook).
		AddContextRunner(x.Start).
		Run(); err != nil {
		x.logger.Error(err)
		os.Exit(1)
		return
	}

	// wait for interruption/termination
	notifier := make(chan os.Signal, 1)
	done := make(chan types.Unit, 1)
	signal.Notify(notifier, syscall.SIGINT, syscall.SIGTERM)

	// wait for a shutdown signal, and then shutdown
	go func() {
		sig := <-notifier
		x.logger.Infof("received interrupt signal=%s to shutdown", sig.String())

		if err := chain.
			New(chain.WithFailFast(), chain.WithContext(ctx)).
			AddContextRunner(stophook).
			AddContextRunner(x.Stop).
			Run(); err != nil {
			x.logger.Error(err)
			os.Exit(1)
		}

		signal.Stop(notifier)
		done <- types.Unit{}
	}()
	<-done
	pid := os.Getpid()
	// make sure if it is unix init process to exit
	if pid == 1 {
		os.Exit(0)
	}

	process, _ := os.FindProcess(pid)
	switch runtime.GOOS {
	case "windows":
		_ = process.Kill()
	default:
		_ = process.Signal(syscall.SIGTERM)
	}
}

// Start initializes the actor system.
// To guarantee a clean shutdown during unexpected system terminations,
// developers must handle SIGTERM and SIGINT signals appropriately and invoke Stop.
func (x *actorSystem) Start(ctx context.Context) error {
	// make sure we don't start the actor system twice
	if x.started.Load() {
		return gerrors.ErrActorSystemAlreadyStarted
	}

	x.logger.Infof("starting actor system=%s os=%s arch=%s", x.name, runtime.GOOS, runtime.GOARCH)
	x.starting.Store(true)

	x.scheduler = newScheduler(x.logger, x.shutdownTimeout, x)

	x.startDispatchers()

	if err := chain.
		New(chain.WithFailFast(), chain.WithContext(ctx)).
		AddRunner(x.setupRemoting).
		AddRunner(x.setupCluster).
		AddContextRunner(x.spawnRootGuardian).
		AddContextRunner(x.spawnSystemGuardian).
		AddContextRunner(x.spawnNoSender).
		AddContextRunner(x.spawnUserGuardian).
		AddContextRunner(x.spawnDeathWatch).
		AddContextRunner(x.spawnDeadletter).
		AddContextRunner(x.spawnSingletonManager).
		AddContextRunner(x.spawnRelocator).
		AddContextRunner(x.spawnTopicActor).
		AddContextRunner(x.startRemoteServer).
		AddContextRunner(x.startCluster).
		AddContextRunner(x.startDataCenterController).
		AddContextRunner(x.startDataCenterLeaderWatch).
		Run(); err != nil {
		x.startupCleanup(ctx)
		return err
	}

	x.startMessagesScheduler(ctx)

	if err := x.spawnReplicator(ctx); err != nil {
		var shutdownErr error
		if x.replicator != nil {
			shutdownErr = x.replicator.Shutdown(ctx)
		}
		x.scheduler.Stop(ctx)
		x.startupCleanup(ctx)
		return errors.Join(err, shutdownErr)
	}

	if x.passivator != nil {
		x.passivator.Start(ctx)
	}
	x.startEviction()
	x.started.Store(true)
	x.starting.Store(false)
	x.startedAt.Store(time.Now().Unix())

	if err := x.registerMetrics(); err != nil {
		x.logger.Errorf("failed to register actor system metrics: %v (hint: check metrics endpoint config, port availability)", err)
		if stopErr := x.shutdown(ctx); stopErr != nil {
			return errors.Join(err, stopErr)
		}

		return err
	}

	x.logger.Infof("actor system=%s started", x.name)
	return nil
}

// Stop stops the actor system and does not terminate the program.
// One needs to explicitly call os.Exit to terminate the program.
func (x *actorSystem) Stop(ctx context.Context) error {
	return x.shutdown(ctx)
}

// Metric returns the actor system metrics.
// The metrics does not include any cluster data
func (x *actorSystem) Metric(ctx context.Context) *Metric {
	if x.started.Load() {
		x.getSetDeadlettersCount(ctx)
		// we ignore the error here
		memSize, _ := memory.Size()
		memAvail, _ := memory.Free()
		memUsed := memory.Used()

		return &Metric{
			deadlettersCount: int64(x.deadlettersCounter.Load()),
			actorsCount:      int64(x.actorsCounter.Load()),
			uptime:           x.Uptime(),
			memSize:          memSize,
			memAvail:         memAvail,
			memUsed:          memUsed,
		}
	}
	return nil
}

// Running returns true when the actor system is running
func (x *actorSystem) Running() bool {
	return x.started.Load()
}

// Uptime returns the number of seconds since the actor system started
func (x *actorSystem) Uptime() int64 {
	if x.started.Load() {
		return time.Now().Unix() - x.startedAt.Load()
	}
	return 0
}

// Host returns the actor system node host address.
// This is the address other nodes use to reach this node over remoting: the
// configured bind address, or the address resolved for a wildcard bind address.
func (x *actorSystem) Host() string {
	x.locker.RLock()
	host := x.remoteConfig.BindAddr()
	x.locker.RUnlock()
	return host
}

// Port returns the actor system node port.
// This is the bind port for remote communication
func (x *actorSystem) Port() int {
	x.locker.RLock()
	port := x.remoteConfig.BindPort()
	x.locker.RUnlock()
	return port
}

// Peers returns a best-effort snapshot of currently known peer nodes in the cluster.
//
// Behavior:
//   - Requires cluster mode. If clustering is disabled, an empty slice is returned
//     and ErrClusterDisabled may be reported depending on the implementation.
//   - Returns an eventually consistent view of membership as observed by this node.
//     The result can be stale or incomplete while membership information propagates.
//   - If the lookup exceeds the provided timeout or fails, a partial snapshot may
//     be returned (possibly empty) along with a non-nil error.
//
// Concurrency and Ordering:
//   - The returned slice is a point-in-time snapshot. Cluster membership can change
//     immediately after the call returns.
//   - The order of peers is unspecified and should not be relied upon.
//
// Parameters:
//   - ctx: Context for cancellation and deadline control.
//   - timeout: Maximum duration allowed for cluster membership lookup.
//
// Returns:
//   - []*remote.Peer: Zero or more peer descriptors known to this node at call time.
//   - error: May be non-nil if the lookup timed out, was canceled, or another error occurred.
//
// Possible Errors:
//   - ErrActorSystemNotStarted: The actor system has not been started.
//   - ErrClusterDisabled: Clustering is not enabled for this node.
//   - context.DeadlineExceeded: The operation exceeded the supplied timeout.
//   - context.Canceled: The context was canceled.
//   - Other transient network/storage errors from the underlying cluster engine.
//
// Example:
//
//	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
//	defer cancel()
//
//	peers, err := system.Peers(ctx, 2*time.Second)
//	if err != nil {
//	    system.Logger().Warnf("peer lookup returned an error: %v", err)
//	}
//	for _, p := range peers {
//	    // Use p (e.g., p.Address(), p.Host(), p.Port(), etc.)
//	}
func (x *actorSystem) Peers(ctx context.Context, timeout time.Duration) ([]*remote.Peer, error) {
	if !x.Running() {
		return nil, gerrors.ErrActorSystemNotStarted
	}

	if !x.clusterEnabled.Load() {
		return nil, gerrors.ErrClusterDisabled
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	peers, err := x.cluster.Peers(ctx)
	if err != nil {
		return nil, err
	}

	return cluster.ToRemotePeers(peers), nil
}

// IsLeader returns true if the current node is the cluster leader.
//
// Behavior:
//   - Requires cluster mode. If clustering is disabled, false is returned
//     along with ErrClusterDisabled.
//   - The leader is determined by the underlying cluster engine and may change
//     over time as nodes join/leave or failures occur.
//
// Parameters:
//   - ctx: Context for cancellation and deadline control.
//
// Returns:
//   - bool: True if this node is the current cluster leader; false otherwise.
//   - error: May be non-nil if clustering is disabled or another error occurred.
//
// Possible Errors:
//   - ErrActorSystemNotStarted: The actor system has not been started.
//   - ErrClusterDisabled: Clustering is not enabled for this node.
//   - context.Canceled: The context was canceled.
//   - Other transient errors from the underlying cluster engine.
//
// Example:
//
//	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
//	defer cancel()
//
//	isLeader, err := system.IsLeader(ctx)
//	if err != nil {
//	    system.Logger().Errorf("failed to determine cluster leader status: %v", err)
//	} else if isLeader {
//	    system.Logger().Info("this node is the cluster leader")
//	} else {
//	    system.Logger().Info("this node is not the cluster leader")
//	}
func (x *actorSystem) IsLeader(ctx context.Context) (bool, error) {
	if !x.Running() {
		return false, gerrors.ErrActorSystemNotStarted
	}

	if !x.clusterEnabled.Load() {
		return false, gerrors.ErrClusterDisabled
	}

	return x.cluster.IsLeader(ctx), nil
}

// Leader returns the current cluster leader peer information.
//
// Behavior:
//   - Requires cluster mode. If clustering is disabled, nil is returned
//     along with ErrClusterDisabled.
//   - The leader is determined by the underlying cluster engine and may change
//     over time as nodes join/leave or failures occur.
//
// Parameters:
//   - ctx: Context for cancellation and deadline control.
//
// Returns:
//   - *remote.Peer: The current cluster leader peer, or nil if not available.
//   - error: May be non-nil if clustering is disabled or another error occurred.
//
// Possible Errors:
//   - ErrActorSystemNotStarted: The actor system has not been started.
//   - ErrClusterDisabled: Clustering is not enabled for this node.
//   - context.Canceled: The context was canceled.
//   - Other transient errors from the underlying cluster engine.
//
// Example:
//
//	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
//	defer cancel()
//
//	leader, err := system.Leader(ctx)
//	if err != nil {
//	    system.Logger().Errorf("failed to retrieve cluster leader: %v", err)
//	} else if leader != nil {
//	    system.Logger().Infof("current cluster leader is at %s", leader.Address())
//	} else {
//	    system.Logger().Info("no cluster leader is currently elected")
//	}
func (x *actorSystem) Leader(ctx context.Context) (leader *remote.Peer, err error) {
	if !x.Running() {
		return nil, gerrors.ErrActorSystemNotStarted
	}

	if !x.clusterEnabled.Load() {
		return nil, gerrors.ErrClusterDisabled
	}

	return x.coordinatorPeer(ctx)
}

// coordinatorPeer returns the member currently flagged as cluster coordinator
// by the underlying engine, or nil when no single coordinator is visible (for
// example during an election window). Unlike Leader it does not require the
// actor system to be marked running, so it is safe to call during startup and
// from the cluster events loop. Using the authoritative coordinator flag keeps
// Leader, IsLeader and the LeaderChanged event consistent with one another.
func (x *actorSystem) coordinatorPeer(ctx context.Context) (*remote.Peer, error) {
	members, err := x.cluster.Members(ctx)
	if err != nil {
		return nil, err
	}

	for _, member := range members {
		if member.Coordinator {
			return cluster.ToRemotePeer(member), nil
		}
	}

	return nil, nil
}

// DiscoveryPort returns the port used for service discovery.
// This port is zero when cluster mode is not activated
func (x *actorSystem) DiscoveryPort() int {
	if !x.InCluster() {
		return 0
	}
	x.locker.RLock()
	port := x.clusterNode.DiscoveryPort
	x.locker.RUnlock()
	return port
}

// PeersPort returns the port known in the cluster.
// That port is used by other nodes to communicate with this actor system.
// This port is zero when cluster mode is not activated
func (x *actorSystem) PeersPort() int {
	if !x.InCluster() {
		return 0
	}
	x.locker.RLock()
	port := x.clusterNode.PeersPort
	x.locker.RUnlock()
	return port
}

// Logger returns the logger sets when creating the actor system
func (x *actorSystem) Logger() log.Logger {
	x.locker.RLock()
	logger := x.logger
	x.locker.RUnlock()
	return logger
}

// Deregister removes a registered actor from the registry
func (x *actorSystem) Deregister(_ context.Context, actor Actor) error {
	if !x.Running() {
		return gerrors.ErrActorSystemNotStarted
	}

	x.locker.Lock()
	x.registry.Deregister(actor)
	x.locker.Unlock()
	return nil
}

// Register registers an actor for future use. This is necessary when creating an actor remotely
func (x *actorSystem) Register(_ context.Context, actor Actor) error {
	if !x.Running() {
		return gerrors.ErrActorSystemNotStarted
	}

	x.locker.Lock()
	x.registry.Register(actor)
	x.locker.Unlock()
	return nil
}

// Schedule schedules a recurring message to be delivered to the specified actor (PID) at a fixed interval.
//
// This function sets up a message to be sent repeatedly to the target actor, with each delivery occurring
// after the specified interval. The scheduling continues until explicitly canceled or if the actor is no longer available.
//
// This method is location-transparent: it works identically whether the target actor is local or on a
// remote node (when clustering/remoting is enabled).
//
// Parameters:
//   - ctx: The context for managing cancellation and deadlines.
//   - message: The proto.Message to be delivered at regular intervals.
//   - pid: The PID of the actor that will receive the message.
//   - interval: The time duration between each delivery of the message.
//   - opts: Optional ScheduleOption values such as WithReference to control scheduling behavior.
//
// Returns:
//   - error: An error is returned if the message could not be scheduled due to invalid input or internal issues.
//
// Note:
//   - It's strongly recommended to set a unique reference ID using WithReference if you plan to cancel, pause, or resume the scheduled message.
//   - If no reference is set, an automatic one will be generated internally, which may not be easily retrievable for later operations.
//   - This function does not provide built-in delivery guarantees such as at-least-once or exactly-once semantics; ensure idempotency where needed.
func (x *actorSystem) Schedule(_ context.Context, message any, pid *PID, interval time.Duration, opts ...ScheduleOption) error {
	return x.scheduler.Schedule(message, pid, interval, opts...)
}

// ScheduleOnce schedules a one-time delivery of a message to the specified actor (PID) after a given delay.
//
// The message will be sent exactly once to the target actor after the specified duration has elapsed.
// This is a fire-and-forget scheduling mechanism — once delivered, the message will not be retried or repeated.
//
// This method is location-transparent: it works identically whether the target actor is local or on a
// remote node (when clustering/remoting is enabled).
//
// Parameters:
//   - ctx: The context for managing cancellation and deadlines.
//   - message: The proto.Message to be sent.
//   - pid: The PID of the actor that will receive the message.
//   - delay: The duration to wait before delivering the message.
//   - opts: Optional ScheduleOption values such as WithReference to control scheduling behavior.
//
// Returns:
//   - error: An error is returned if scheduling fails due to invalid input or internal errors.
//
// Note:
//   - It's strongly recommended to set a unique reference ID using WithReference if you intend to cancel, pause, or resume the message later.
//   - If no reference is set, an automatic one will be generated, which may not be easily retrievable.
func (x *actorSystem) ScheduleOnce(_ context.Context, message any, pid *PID, interval time.Duration, opts ...ScheduleOption) error {
	return x.scheduler.ScheduleOnce(message, pid, interval, opts...)
}

// ScheduleWithCron schedules a message to be delivered to the specified actor (PID) using a cron expression.
//
// This method enables flexible time-based scheduling using standard cron syntax, allowing you to specify complex recurring schedules.
// The message will be sent to the target actor according to the schedule defined by the cron expression.
//
// This method is location-transparent: it works identically whether the target actor is local or on a
// remote node (when clustering/remoting is enabled).
//
// Parameters:
//   - ctx: The context for managing cancellation and deadlines.
//   - message: The proto.Message to be delivered.
//   - pid: The PID of the actor that will receive the message.
//   - cronExpression: A standard cron-formatted string (e.g., "0 */5 * * * *") representing the schedule.
//   - opts: Optional ScheduleOption values such as WithReference to control scheduling behavior.
//
// Returns:
//   - error: An error is returned if the cron expression is invalid or if scheduling fails due to internal errors.
//
// Note:
//   - In cluster mode the message is delivered exactly once per trigger tick across the
//     cluster, WithReference is required (the call is rejected with
//     ErrScheduleReferenceRequired otherwise), and the cron expression is evaluated in UTC
//     so every node computes the same tick instants. Outside cluster mode the expression is
//     evaluated in the process's local timezone.
//   - It's strongly recommended to set a unique reference ID using WithReference if you plan to cancel, pause, or resume the scheduled message.
//   - If no reference is set, an automatic one will be generated internally, which may not be easily retrievable for future operations.
//   - The cron expression must follow the format supported by the scheduler (typically 6 or 5 fields depending on implementation).
func (x *actorSystem) ScheduleWithCron(_ context.Context, message any, pid *PID, cronExpression string, opts ...ScheduleOption) error {
	return x.scheduler.ScheduleWithCron(message, pid, cronExpression, opts...)
}

// CancelSchedule cancels the schedule registered under the given reference, stopping any
// future deliveries for it.
//
// In cluster mode each node runs its own copy of the schedule, so CancelSchedule only cancels
// the copy on the node it is called on; call it on every node that registered the schedule to
// stop it cluster-wide.
//
// It returns an error if no schedule is registered under the reference on this node (for
// example when it was never scheduled, already delivered, or already canceled).
func (x *actorSystem) CancelSchedule(reference string) error {
	return x.scheduler.CancelSchedule(reference)
}

// PauseSchedule pauses a previously scheduled message that was set to be delivered to a target actor.
//
// This function temporarily halts the delivery of the scheduled message. It can be resumed later using a corresponding resume mechanism,
// depending on the scheduler's capabilities. If the message has already been delivered or cannot be found, an error is returned.
//
// Parameters:
//   - reference: The message reference previously used when scheduling the message
//
// Returns:
//   - error: An error is returned if the scheduled message cannot be found, has already been delivered, or cannot be paused.
func (x *actorSystem) PauseSchedule(reference string) error {
	return x.scheduler.PauseSchedule(reference)
}

// ScheduleGrain schedules a recurring message to be delivered to the Grain identified by the given identity at a fixed interval.
//
// This method sets up a message to be delivered repeatedly to the target Grain, with each delivery occurring
// after the specified interval. The scheduling continues until it is explicitly canceled or the actor system stops.
//
// This method is location-transparent: on every tick, the Grain is located, or activated, wherever it lives,
// locally or on another node when clustering is enabled. A Grain that has been passivated between two ticks
// is activated again by the next delivery.
//
// Parameters:
//   - ctx: The context for managing cancellation and deadlines.
//   - message: The message to deliver at regular intervals.
//   - identity: The identity of the Grain that will receive the message.
//   - interval: The time duration between each delivery of the message.
//   - opts: Optional ScheduleOption values such as WithReference to control scheduling behavior.
//
// Returns:
//   - error: An error is returned if the identity is invalid or if scheduling fails due to internal errors.
//
// Note:
//   - It's strongly recommended to set a unique reference ID using WithReference if you plan to cancel, pause, or resume the scheduled message.
//   - If no reference is set, an automatic one will be generated internally, which may not be easily retrievable for later operations.
//   - This method does not provide built-in delivery guarantees such as at-least-once or exactly-once semantics; ensure idempotency where needed.
//   - As with TellGrain, activating a Grain that is not active requires its kind to be registered (see RegisterGrainKind).
func (x *actorSystem) ScheduleGrain(_ context.Context, message any, identity *GrainIdentity, interval time.Duration, opts ...ScheduleOption) error {
	return x.scheduler.ScheduleGrain(message, identity, interval, opts...)
}

// ScheduleGrainOnce schedules a one-time delivery of a message to the Grain identified by the given identity after a given delay.
//
// The message is delivered exactly once to the target Grain after the specified duration has elapsed.
// This is a fire-and-forget scheduling mechanism: once delivered, the message is not retried or repeated.
//
// This method is location-transparent: when the schedule fires, the Grain is located, or activated, wherever it
// lives, locally or on another node when clustering is enabled. A Grain that has been passivated in the meantime
// is activated again by the delivery.
//
// Parameters:
//   - ctx: The context for managing cancellation and deadlines.
//   - message: The message to deliver.
//   - identity: The identity of the Grain that will receive the message.
//   - delay: The duration to wait before delivering the message.
//   - opts: Optional ScheduleOption values such as WithReference to control scheduling behavior.
//
// Returns:
//   - error: An error is returned if the identity is invalid or if scheduling fails due to internal errors.
//
// Note:
//   - It's strongly recommended to set a unique reference ID using WithReference if you intend to cancel, pause, or resume the message later.
//   - If no reference is set, an automatic one will be generated, which may not be easily retrievable.
//   - As with TellGrain, activating a Grain that is not active requires its kind to be registered (see RegisterGrainKind).
func (x *actorSystem) ScheduleGrainOnce(_ context.Context, message any, identity *GrainIdentity, delay time.Duration, opts ...ScheduleOption) error {
	return x.scheduler.ScheduleGrainOnce(message, identity, delay, opts...)
}

// ScheduleGrainWithCron schedules a message to be delivered to the Grain identified by the given identity using a cron expression.
//
// This method enables flexible time-based scheduling using standard cron syntax, allowing you to specify complex recurring schedules.
// The message is delivered to the target Grain according to the schedule defined by the cron expression.
//
// This method is location-transparent: on every tick, the Grain is located, or activated, wherever it lives,
// locally or on another node when clustering is enabled. A Grain that has been passivated between two ticks
// is activated again by the next delivery.
//
// Parameters:
//   - ctx: The context for managing cancellation and deadlines.
//   - message: The message to deliver.
//   - identity: The identity of the Grain that will receive the message.
//   - cronExpression: A standard cron-formatted string (e.g., "0 */5 * * * *") representing the schedule.
//   - opts: Optional ScheduleOption values such as WithReference to control scheduling behavior.
//
// Returns:
//   - error: An error is returned if the cron expression or the identity is invalid, or if scheduling fails due to internal errors.
//
// Note:
//   - In cluster mode the message is delivered exactly once per trigger tick across the
//     cluster, WithReference is required (the call is rejected with
//     ErrScheduleReferenceRequired otherwise), and the cron expression is evaluated in
//     UTC so every node computes the same tick instants. Outside cluster mode the
//     expression is evaluated in the process's local timezone.
//   - It's strongly recommended to set a unique reference ID using WithReference if you plan to cancel, pause, or resume the scheduled message.
//   - If no reference is set, an automatic one will be generated internally, which may not be easily retrievable for future operations.
//   - The cron expression must follow the format supported by the scheduler (typically 6 or 5 fields depending on implementation).
//   - As with TellGrain, activating a Grain that is not active requires its kind to be registered (see RegisterGrainKind).
func (x *actorSystem) ScheduleGrainWithCron(_ context.Context, message any, identity *GrainIdentity, cronExpression string, opts ...ScheduleOption) error {
	return x.scheduler.ScheduleGrainWithCron(message, identity, cronExpression, opts...)
}

// ResumeSchedule resumes a previously paused scheduled message intended for delivery to a target actor.
//
// This function reactivates a scheduled message that was previously paused, allowing it to continue toward delivery.
// If the message has already been delivered, canceled, or cannot be found, an error is returned.
//
// Parameters:
//   - reference: The message reference previously used when scheduling the message
//
// Returns:
//   - error: An error is returned if the scheduled message cannot be found, was never paused, has already been delivered, or cannot be resumed.
func (x *actorSystem) ResumeSchedule(reference string) error {
	return x.scheduler.ResumeSchedule(reference)
}

// ListSchedules returns a read-only snapshot of every schedule currently known to the scheduler:
// its reference and its target, an actor path or a Grain identity.
//
// It has no effect on the schedules themselves. A schedule stops appearing once it has been
// canceled via CancelSchedule or, for one-shot schedules created via ScheduleOnce or
// ScheduleGrainOnce, once it has fired and been delivered.
func (x *actorSystem) ListSchedules() []ScheduleInfo {
	return x.scheduler.ListSchedules()
}

// Subscribe creates an event subscriber to consume events from the actor system.
// Remember to use the Unsubscribe method to avoid resource leakage.
func (x *actorSystem) Subscribe() (eventstream.Subscriber, error) {
	if !x.Running() {
		return nil, gerrors.ErrActorSystemNotStarted
	}
	x.locker.Lock()
	subscriber := x.eventsStream.AddSubscriber()
	x.eventsStream.Subscribe(subscriber, eventsTopic)
	x.locker.Unlock()
	return subscriber, nil
}

// Unsubscribe unsubscribes a subscriber.
func (x *actorSystem) Unsubscribe(subscriber eventstream.Subscriber) error {
	if !x.Running() {
		return gerrors.ErrActorSystemNotStarted
	}
	x.locker.Lock()
	x.eventsStream.Unsubscribe(subscriber, eventsTopic)
	x.eventsStream.RemoveSubscriber(subscriber)
	x.locker.Unlock()
	return nil
}

// Partition returns the cluster registry partition that holds the record of
// the given actor. See the ActorSystem interface for what actorName is and
// for the errors it returns.
func (x *actorSystem) Partition(ctx context.Context, actorName string) (uint64, error) {
	if !x.Running() {
		return 0, gerrors.ErrActorSystemNotStarted
	}

	if !x.clusterEnabled.Load() {
		return 0, gerrors.ErrClusterDisabled
	}

	partition, err := x.getCluster().GetPartition(ctx, actorName)
	if err != nil {
		if errors.Is(err, cluster.ErrActorNotFound) {
			return 0, gerrors.NewErrActorNotFound(actorName)
		}

		return 0, err
	}

	return partition, nil
}

// InCluster states whether the actor system is started within a cluster of nodesMap
func (x *actorSystem) InCluster() bool {
	return x.started.Load() &&
		x.clusterEnabled.Load() &&
		x.cluster != nil
}

// NumActors returns the total number of active actors on a given running node.
// This does not account for the total number of actors in the cluster
func (x *actorSystem) NumActors() uint64 {
	return x.actorsCounter.Load()
}

// Kill stops a given actor in the system
//
// In cluster mode the registry record is read through getActorRecord, so a non-relocatable actor
// whose node has left the cluster membership is reported as not found instead of being stopped over
// the network.
//
// See the ActorSystem interface for how name resolves a child.
func (x *actorSystem) Kill(ctx context.Context, name string) error {
	if !x.Running() {
		return gerrors.ErrActorSystemNotStarted
	}

	// user should not query system actors
	if isSystemName(name) {
		return gerrors.NewErrActorNotFound(name)
	}

	pid, exist := x.localActor(name)
	if exist {
		return pid.Shutdown(ctx)
	}

	if x.InCluster() {
		actor, err := x.getActorRecord(ctx, name)
		if err != nil {
			if errors.Is(err, cluster.ErrActorNotFound) {
				x.logger.Warnf("actor=%s not found", name)
				return gerrors.NewErrActorNotFound(name)
			}
			return fmt.Errorf("failed to fetch remote actor=%s: %w", name, err)
		}

		addr, err := address.Parse(actor.GetAddress())
		if err != nil {
			return fmt.Errorf("failed to parse remote actor=%s address=%s: %w", name, actor.GetAddress(), err)
		}

		return x.getRemoting().RemoteStop(ctx, addr.Host(), addr.Port(), name)
	}

	return gerrors.NewErrActorNotFound(name)
}

// ReSpawn restarts a given actor in the system, with its whole subtree.
//
// Every running or suspended descendant, grandchildren included, is restarted with it, and
// the same parent/child topology is rebuilt. A restart reuses the same PID and the same
// actor value and only runs PreStart again: a field PreStart does not reset keeps its value.
// Each actor keeps its mailbox: queued messages are handled by the new incarnation, after
// PostStart. If the actor or any descendant fails to restart, the whole subtree is stopped.
//
// This method is location-transparent: it works identically whether the actor is local or on a
// remote node (when clustering/remoting is enabled).
//
// See the ActorSystem interface for how name resolves a child.
func (x *actorSystem) ReSpawn(ctx context.Context, name string) (*PID, error) {
	if !x.Running() {
		return nil, gerrors.ErrActorSystemNotStarted
	}

	// user should not query system actors
	if isSystemName(name) {
		return nil, gerrors.NewErrActorNotFound(name)
	}

	pid, exist := x.localActor(name)
	if exist {
		if err := pid.Restart(ctx); err != nil {
			return nil, fmt.Errorf("failed to restart actor=%s: %w", pid.ID(), err)
		}

		// a reliable endpoint needs its controller companion back: a live one
		// was restarted with the subtree and is left untouched, while one that
		// stopped terminally is recreated here, which is the supported
		// recovery path after correcting a terminal delivery failure
		if pid.reliableDelivery() != nil {
			if err := x.ensureReliableCompanion(ctx, pid); err != nil {
				return nil, err
			}
		}

		return pid, nil
	}

	if x.InCluster() {
		pid, err := x.ActorOf(ctx, name)
		if err != nil {
			return nil, fmt.Errorf("failed to fetch remote actor=%s: %w", name, err)
		}

		p := pid.Path()
		if _, err := x.remoting.RemoteReSpawn(ctx, p.Host(), p.Port(), name); err != nil {
			return nil, fmt.Errorf("failed to re-spawn remote actor=%s: %w", name, err)
		}

		return pid, nil
	}

	return nil, gerrors.NewErrActorNotFound(name)
}

// Name returns the actor system name
func (x *actorSystem) Name() string {
	x.locker.RLock()
	name := x.name
	x.locker.RUnlock()
	return name
}

// Actors returns the list of Actors that are alive on a given running node.
// This does not account for the total number of actors in the cluster
// localActors returns the list of user actors that are alive on this node.
// System actors (those with reserved names) are excluded.
// This is an internal helper; use Actors for the full cluster-aware view.
func (x *actorSystem) localActors() []*PID {
	x.locker.RLock()
	pids := x.actors.pidList()
	x.locker.RUnlock()
	var actors []*PID
	for _, pid := range pids {
		if !isSystemName(pid.Name()) {
			actors = append(actors, pid)
		}
	}
	return actors
}

// Actors retrieves all active actors visible to this node.
// Local actors are returned as live PIDs. When cluster mode is enabled,
// actors on peer nodes are returned as lightweight remote PIDs that carry
// only the address and a remoting handle, routing all messaging through
// the remoting layer. Use pid.IsLocal() / pid.IsRemote() to distinguish them.
// The timeout bounds the cluster scan; it is ignored when not in cluster mode.
// Use this method cautiously as the cluster scan may impact system performance.
func (x *actorSystem) Actors(ctx context.Context, timeout time.Duration) ([]*PID, error) {
	local := x.localActors()
	pids := make([]*PID, len(local))
	copy(pids, local)

	seen := make(map[string]types.Unit, len(local))
	for _, pid := range local {
		seen[pathString(pid.Path())] = types.Unit{}
	}

	if x.InCluster() {
		actors, err := x.getCluster().Actors(ctx, timeout)
		if err != nil {
			return nil, err
		}

		for _, actor := range actors {
			addr, err := addressFromActor(actor)
			if err != nil {
				continue
			}

			// the registry also holds reliable-delivery controller records,
			// which stay invisible like every reserved identity
			if isSystemName(addr.Name()) {
				continue
			}

			if _, ok := seen[addr.String()]; !ok {
				pids = append(pids, newRemotePID(addr, x.remoting))
				seen[addr.String()] = types.Unit{}
			}
		}
	}

	return pids, nil
}

// PeersAddress returns the actor system address known in the cluster. That address is used by other nodesMap to communicate with the actor system.
// This address is empty when cluster mode is not activated
func (x *actorSystem) PeersAddress() string {
	if x.clusterEnabled.Load() {
		x.locker.RLock()
		node := x.clusterNode
		x.locker.RUnlock()

		// clusterEnabled is set at construction time while clusterNode is only
		// assigned during Start, so the node can still be nil here.
		if node != nil {
			return node.PeersAddress()
		}
	}
	return ""
}

// ActorOf retrieves an existing actor within the local system or across the cluster if clustering is enabled.
//
// If the actor is found locally, its live PID is returned. If the actor resides on a remote node (cluster mode
// enabled), a lightweight remote PID is returned; it carries only the actor's address and a remoting handle,
// and routes all messaging operations through the remoting layer. If the actor is not found, an error of type
// "actor not found" is returned.
//
// Use pid.IsLocal() / pid.IsRemote() to distinguish the two cases when location matters.
//
// In cluster mode the registry record is read through getActorRecord, which hides the record of a
// non-relocatable actor whose node has left the cluster membership.
//
// See the ActorSystem interface for how name resolves a child.
func (x *actorSystem) ActorOf(ctx context.Context, actorName string) (*PID, error) {
	if !x.Running() {
		return nil, gerrors.ErrActorSystemNotStarted
	}

	// user should not query system actors
	if isSystemName(actorName) {
		return nil, gerrors.NewErrActorNotFound(actorName)
	}

	// Fast path: local actor lookup uses only the tree's internal RWMutex.
	// The tree reference (x.actors) is immutable after construction, so no
	// system lock is needed. This avoids the double-lock contention that
	// dominated SendAsync/SendSync throughput under high parallelism.
	if pid, ok := x.localActor(actorName); ok {
		if pid.IsStopping() {
			return nil, gerrors.NewErrActorNotFound(actorName)
		}
		return pid, nil
	}

	// Slow path: actor not found locally, ask the cluster registry. The engine
	// and the remoting handle are read through their accessors, so no system
	// lock is held across the registry and membership reads.
	if x.clusterEnabled.Load() {
		actor, err := x.getActorRecord(ctx, actorName)
		if err != nil {
			if errors.Is(err, cluster.ErrActorNotFound) {
				return nil, gerrors.NewErrActorNotFound(actorName)
			}

			return nil, fmt.Errorf("failed to fetch remote actor=%s: %w", actorName, err)
		}

		addr, err := addressFromActor(actor)
		if err != nil {
			return nil, err
		}

		return newRemotePID(addr, x.getRemoting()), nil
	}

	if x.remotingEnabled.Load() {
		return nil, gerrors.ErrMethodCallNotAllowed
	}

	return nil, gerrors.NewErrActorNotFound(actorName)
}

// pidOf resolves a known address to a PID that can be told a message.
//
// It is the address-based counterpart to ActorOf: where ActorOf takes a name and
// needs the cluster registry to place it, pidOf is given the location up front.
// That makes it usable wherever remoting works, including a system with remoting
// enabled and no cluster, where a name cannot be resolved at all.
//
// An address on this node resolves to the live actor, so the message is
// delivered in process. Any other address yields a remote handle, and Tell sends
// it over the network.
func (x *actorSystem) pidOf(ctx context.Context, addr *address.Address) (*PID, error) {
	if addr.System() == x.Name() && addr.Host() == x.Host() && addr.Port() == x.Port() {
		return x.ActorOf(ctx, addr.QualifiedName())
	}

	return newRemotePID(addr, x.getRemoting()), nil
}

// ActorExists checks whether an actor with the given name exists in the system,
// either locally, or on another node in the cluster if clustering is enabled.
//
// In cluster mode the registry record is read through getActorRecord, which hides the record of a
// non-relocatable actor whose node has left the cluster membership.
//
// See the ActorSystem interface for how name resolves a child.
func (x *actorSystem) ActorExists(ctx context.Context, actorName string) (bool, error) {
	if !x.Running() {
		return false, gerrors.ErrActorSystemNotStarted
	}

	// check locally
	if pid, ok := x.localActor(actorName); ok {
		if pid.IsStopping() {
			return false, nil
		}
		return true, nil
	}

	// check in the cluster
	if x.clusterEnabled.Load() {
		if _, err := x.getActorRecord(ctx, actorName); err != nil {
			if errors.Is(err, cluster.ErrActorNotFound) {
				return false, nil
			}

			return false, err
		}

		return true, nil
	}

	return false, nil
}

// getActorRecord reads the registry record of qualifiedName on behalf of a
// lookup and returns it only when it can still stand for an actor on a live
// node. A record whose node has left the cluster membership, and whose actor
// cannot come back there, is hidden.
// A relocatable actor is recreated on a survivor under the same name and a
// singleton is re-arbitrated by the leader, so their records are returned as
// they are and no membership is read for them. Any other record is checked
// against the membership, the evidence a spawn takes a name over on (see
// departedClaim), and a departed owner reads as cluster.ErrActorNotFound.
// The record is only read, never released: the leader's crash recovery and the
// next spawn of the name do that. When the membership cannot be read, or the
// record's address cannot be parsed, the record is returned as it is, so a
// lookup never hides an actor on missing evidence.
func (x *actorSystem) getActorRecord(ctx context.Context, qualifiedName string) (*internalpb.Actor, error) {
	actor, err := x.getCluster().GetActor(ctx, qualifiedName)
	if err != nil {
		return nil, err
	}

	if actor == nil {
		return nil, cluster.ErrActorNotFound
	}

	if actor.GetRelocatable() || actor.GetSingleton() != nil {
		return actor, nil
	}

	// An address that cannot be parsed cannot be checked; the caller's own
	// parse of the record reports it.
	addr, err := addressFromActor(actor)
	if err != nil {
		return actor, nil
	}

	alive, err := x.isEndpointAlive(ctx, addr.Host(), addr.Port())
	if err != nil {
		x.logger.Warnf("actor=%s: cannot read the cluster membership to confirm its node %s:%d: %v", qualifiedName, addr.Host(), addr.Port(), err)
		return actor, nil
	}

	if !alive {
		return nil, cluster.ErrActorNotFound
	}

	return actor, nil
}

// isEndpointAlive reports whether a current cluster member serves remoting at
// host and port. It is the remoting-endpoint counterpart of isPeerAlive, which
// keys on the peers address. Membership is the only authority on node
// liveness; a failed request to the endpoint is not.
func (x *actorSystem) isEndpointAlive(ctx context.Context, host string, port int) (bool, error) {
	members, err := x.getCluster().Members(ctx)
	if err != nil {
		return false, err
	}

	for _, member := range members {
		if member.Host == host && member.RemotingPort == port {
			return true, nil
		}
	}

	return false, nil
}

// TopicActor returns the topic actor, a system-managed actor responsible for handling
// publish-subscribe (pub-sub) functionality within the actor system.
//
// The topic actor maintains a registry of subscribers (actors) per topic and ensures
// that messages published to a topic are delivered to all registered subscribers.
//
// Requirements:
//   - PubSub mode must be enabled via the WithPubSub() option when initializing the actor system.
//
// Cluster Behavior:
//   - In cluster mode, messages published to a topic on one node are forwarded to other nodes,
//     but only once per topic actor with active local subscribers. This ensures efficient message
//     propagation without redundant network traffic.
//
// Usage:
//
//	system := NewActorSystem(WithPubSub())
//
// Returns the actor reference for the topic actor.
func (x *actorSystem) TopicActor() *PID {
	x.locker.RLock()
	topicActor := x.topicActor
	x.locker.RUnlock()
	return topicActor
}

// TopicStats returns a snapshot of the given topic's subscription state across
// the cluster. In non-clustered mode, TopicInstanceCount is 0 or 1 based on
// local subscribers.
func (x *actorSystem) TopicStats(ctx context.Context, topic string, timeout time.Duration) (*TopicStats, error) {
	topicActor := x.TopicActor()
	if topicActor == nil {
		return nil, gerrors.ErrTopicActorNotStarted
	}

	reply, err := x.getSystemGuardian().Ask(ctx, topicActor, &getTopicStats{topic: topic}, timeout)
	if err != nil {
		return nil, err
	}

	stats, ok := reply.(*TopicStats)
	if !ok || stats == nil {
		return nil, gerrors.ErrInvalidResponse
	}

	return stats, nil
}

// Replicator returns the PID of the local CRDT Replicator system actor.
// Returns nil if CRDT replication is not enabled via ClusterConfig.WithCRDT.
func (x *actorSystem) Replicator() *PID {
	x.locker.RLock()
	replicator := x.replicator
	x.locker.RUnlock()
	return replicator
}

// Extensions returns a slice of all registered extensions in the ActorSystem.
//
// This allows system-level introspection or iteration over all available extensions.
// It can be useful for diagnostics, monitoring, or applying configuration across all extensions.
//
// Returns:
//   - []extension.Extension: A list of all registered extensions.
func (x *actorSystem) Extensions() []extension.Extension {
	return x.extensions.Values()
}

// Extension retrieves a specific registered extension by its unique ID.
//
// This method allows actors or system components to access a specific Extension
// instance that was previously registered using WithExtensions.
//
// Parameters:
//   - extensionID: The unique identifier of the extension to retrieve.
//
// Returns:
//   - extension.Extension: The registered extension with the given ID, or nil if not found.
func (x *actorSystem) Extension(extensionID string) extension.Extension {
	if ext, ok := x.extensions.Get(extensionID); ok {
		return ext
	}
	return nil
}

// Inject provides a way to register shared dependencies with the ActorSystem.
//
// These dependencies — such as clients, services, or repositories — will be injected
// into actors that declare them as required when using SpawnOptions.
//
// This mechanism ensures actors are provisioned consistently with the resources they
// depend on, even when they're relocated (e.g., during failover or rescheduling in a
// distributed cluster environment).
//
// Actors can retrieve these dependencies via their context, enabling decoupled,
// testable, and runtime-injected configurations.
//
// Returns an error if the actor system has not started.
func (x *actorSystem) Inject(dependencies ...extension.Dependency) error {
	x.locker.Lock()

	if !x.started.Load() {
		x.locker.Unlock()
		return gerrors.ErrActorSystemNotStarted
	}

	for _, dependency := range dependencies {
		x.registry.Register(dependency)
	}
	x.locker.Unlock()
	return nil
}

// String implements fmt.Stringer and returns a human-readable identifier for the
// actor system node.
//
// The format is:
//
//	Node[name=<name>, remoteAddr=<host:port>, peersAddr=<peers>]
//
// remoteAddr is constructed from Host() and Port(), and peersAddr is the value
// returned by PeersAddress(). The output is intended for logging and debugging
// only and should not be relied upon as a stable, machine-parsed format.
//
// Example:
//
//	Node[name=alpha, remoteAddr=127.0.0.1:8080, peersAddr=10.0.0.2:8080]
//
// Note: peersAddr may be empty if the node has no known peers.
func (x *actorSystem) String() string {
	return fmt.Sprintf("[name=%s, remoteAddr=%s, peersAddr=%s]", x.name,
		net.JoinHostPort(x.Host(), strconv.Itoa(x.Port())),
		x.PeersAddress())
}

// validate checks the actor system configuration and ensures that all required settings are properly defined.
func (x *actorSystem) validate() error {
	// validate extensions when defined
	if x.extensions.Len() > 0 {
		if err := x.validateExtensions(); err != nil {
			return err
		}
	}

	// Sanitize replaces a wildcard bind address with the address advertised to
	// peers. The remoting server keeps listening on the wildcard so that it
	// binds every interface; any other bind address listens on the sanitized
	// value, exactly as before.
	configured := x.remoteConfig.BindAddr()
	if err := x.remoteConfig.Sanitize(); err != nil {
		return err
	}

	x.listenHost = x.remoteConfig.BindAddr()
	if ip := net.ParseIP(configured); ip != nil && ip.IsUnspecified() {
		x.listenHost = configured
	}

	// we need to make sure the cluster kinds are defined
	if x.clusterEnabled.Load() {
		if err := x.clusterConfig.Validate(); err != nil {
			return err
		}

		// the cluster config partition hasher takes precedence over the
		// deprecated WithPartitionHasher option
		if x.clusterConfig.partitionHasher != nil {
			x.partitionHasher = x.clusterConfig.partitionHasher
		}
	}

	// the remote config TLS settings take precedence over the deprecated
	// WithTLS option
	if tls := x.remoteConfig.TLS(); tls != nil {
		if x.tlsInfo != nil && x.tlsInfo != tls {
			x.logger.Warn("both remote.WithTLS and the deprecated actor.WithTLS are set: using the remote config TLS settings")
		}

		x.tlsInfo = tls
	}

	if x.tlsInfo != nil && x.remotingEnabled.Load() {
		// we need both server and client TLS configurations
		// to be defined when TLS is enabled
		if x.tlsInfo.ServerConfig == nil || x.tlsInfo.ClientConfig == nil {
			return gerrors.ErrInvalidTLSConfiguration
		}
	}

	return nil
}

// handleRemoteAsk handles a synchronous message to another actor and expect a response.
// This block until a response is received or timed out.
func (x *actorSystem) handleRemoteAsk(ctx context.Context, to *PID, message any, timeout time.Duration) (response any, err error) {
	noSender := x.NoSender()
	decoded, from, err := resolveDispatch(to, noSender, message)
	if err != nil {
		return nil, err
	}
	message = decoded

	receiveContext := toReceiveContext(ctx, from, to, message, false)
	receiveContext.deadline = askDeadline(ctx, timeout)
	receiveContext.remote = true

	responseCh := receiveContext.response

	// doReceive hands the context to the mailbox; it can be recycled and
	// rebuilt for an unrelated message at any point after, so only the
	// per-request response channel captured above may be touched from here
	// on. A reply arriving after this Ask gives up lands in that
	// unreachable channel and is dropped with it.
	//
	// The timeout is armed before the handoff and delivered into responseCh,
	// as in PID.Ask (see askTimer).
	timeoutTimer := startAskTimer(responseCh, timeout)
	to.doReceive(receiveContext)

	// await patiently to receive the response from the actor
	// or wait for the context to be done
	select {
	case response = <-responseCh:
		stopped := timeoutTimer.stop()
		if _, timedOut := response.(askTimedOut); timedOut {
			err = gerrors.ErrRequestTimeout
			to.handleReceivedErrorWithMessage(noSender, message, err)
			return nil, err
		}

		// The channel is reused only when nothing else can reach it, as in
		// PID.Ask: the reply is in hand, the one reply guard is spent, and
		// the timeout was stopped before it fired. Otherwise it is left to
		// the GC.
		if stopped {
			putResponseChannel(to.ctxShard, responseCh)
		}

		return
	case <-ctx.Done():
		timeoutTimer.stop()
		err = errors.Join(ctx.Err(), gerrors.ErrRequestTimeout)
		to.handleReceivedErrorWithMessage(noSender, message, err)
		return nil, err
	}
}

// handleRemoteTell handles an asynchronous message to an actor.
//
// When the caller has already resolved the sender (the remote tell handler
// does this so the dispatch and dead-letter flows share a single parse),
// it passes a non-nil from and resolveDispatch respects it verbatim.
// Otherwise the sender carried on the wire RemoteMessage is materialized.
func (x *actorSystem) handleRemoteTell(ctx context.Context, from *PID, to *PID, message any) error {
	return x.handleRemoteTellHeld(ctx, from, to, message, nil)
}

// handleRemoteTellHeld dispatches a remote tell whose flow-control credit
// share is hold (nil on paths without leasing). Ownership of hold transfers
// to the delivered ReceiveContext only on a nil return: the context releases
// it when the message leaves the mailbox. On error the caller keeps
// ownership and must release.
func (x *actorSystem) handleRemoteTellHeld(ctx context.Context, from *PID, to *PID, message any, hold *inet.CreditShare) error {
	if from == nil {
		from = x.NoSender()
	}

	decoded, resolvedFrom, err := resolveDispatch(to, from, message)
	if err != nil {
		return err
	}

	receiveCtx := toReceiveContext(ctx, resolvedFrom, to, decoded, true)
	receiveCtx.remote = true

	if hold != nil {
		receiveCtx.remoteHold = hold
		to.trackRemoteHold(hold)
	}

	to.doReceive(receiveCtx)
	return nil
}

// getRootGuardian returns the system rootGuardian guardian
func (x *actorSystem) getRootGuardian() *PID {
	x.locker.RLock()
	rootGuardian := x.rootGuardian
	x.locker.RUnlock()
	return rootGuardian
}

// getUserGuardian returns the user guardian
func (x *actorSystem) getUserGuardian() *PID {
	x.locker.RLock()
	userGuardian := x.userGuardian
	x.locker.RUnlock()
	return userGuardian
}

// getSystemGuardian returns the system guardian
func (x *actorSystem) getSystemGuardian() *PID {
	x.locker.RLock()
	systemGuardian := x.systemGuardian
	x.locker.RUnlock()
	return systemGuardian
}

// getJanitor returns the system deathWatch
func (x *actorSystem) getDeathWatch() *PID {
	x.locker.RLock()
	pid := x.deathWatch
	x.locker.RUnlock()
	return pid
}

// getDeadletters returns the system deadletter actor
func (x *actorSystem) getDeadletter() *PID {
	x.locker.RLock()
	deadletters := x.deadletter
	x.locker.RUnlock()
	return deadletters
}

// getAskTimeout returns the system-wide timeout applied to internal
// request/response round-trips. It is set once during construction and never
// mutated afterwards, so it is read without locking.
func (x *actorSystem) getAskTimeout() time.Duration {
	return x.askTimeout
}

// getReflection returns the system reflection
func (x *actorSystem) getReflection() *reflection {
	x.locker.RLock()
	r := x.reflection
	x.locker.RUnlock()
	return r
}

// isStopping checks whether the actor system is shutting down
func (x *actorSystem) isStopping() bool {
	return x.shuttingDown.Load()
}

// isStoppingOrStopped reports whether the actor system is shutting down or has
// already stopped. Shutdown clears the shutting-down flag once it is done, so
// work that can outlive a stop, such as a retry loop asleep in its backoff,
// must ask this rather than isStopping before it touches the cluster again.
// A system that is still starting is neither: its cluster events loop runs
// before the system is marked started, and the work those events trigger must
// not be mistaken for work that outlived a stop.
func (x *actorSystem) isStoppingOrStopped() bool {
	return x.shuttingDown.Load() || (!x.started.Load() && !x.starting.Load())
}

func (x *actorSystem) decreaseActorsCounter() {
	x.actorsCounter.Dec()
}

func (x *actorSystem) increaseActorsCounter() {
	x.actorsCounter.Inc()
}

// recordActorSpawned counts a completed spawn against the actor's kind.
// System actors are excluded, the same gate the live-actor counter uses.
func (x *actorSystem) recordActorSpawned(pid *PID) {
	if pid == nil || pid.isStateSet(systemState) {
		return
	}

	x.actorKindMetricsOf(types.Name(pid.Actor())).spawned.Inc()
}

// recordActorStopped counts a completed shutdown against the actor's kind.
//
// System actors are excluded. So is the teardown a restart performs on its way
// to re-initializing the actor: the actor never left the tree, and its churn is
// already reported by actor.restart.count. Passivation stops the actor without
// going through Shutdown, so it never reaches here either.
func (x *actorSystem) recordActorStopped(pid *PID) {
	if pid == nil || pid.isStateSet(systemState) || pid.isStateSet(restartingState) {
		return
	}

	x.actorKindMetricsOf(types.Name(pid.Actor())).stopped.Inc()
}

// recordActorPassivated counts a completed passivation against the actor's
// kind. System actors are excluded.
func (x *actorSystem) recordActorPassivated(pid *PID) {
	if pid == nil || pid.isStateSet(systemState) {
		return
	}

	x.actorKindMetricsOf(types.Name(pid.Actor())).passivated.Inc()
}

// actorKindMetricsOf returns the lifecycle counters recorded for the given
// actor kind, creating the entry and its cached attribute set the first time
// the kind is seen. Creation runs under actorKindsLocker so two goroutines
// racing on a kind's first edge cannot install two entries and drop a count.
func (x *actorSystem) actorKindMetricsOf(kind string) *actorKindMetrics {
	if counters, ok := x.actorKinds.Get(kind); ok {
		return counters
	}

	x.actorKindsLocker.Lock()
	defer x.actorKindsLocker.Unlock()

	if counters, ok := x.actorKinds.Get(kind); ok {
		return counters
	}

	counters := &actorKindMetrics{
		observeOptions: []otelmetric.ObserveOption{
			otelmetric.WithAttributes(attribute.String("actor.system", x.Name())),
			otelmetric.WithAttributes(attribute.String("actor.kind", kind)),
		},
	}

	x.actorKinds.Set(kind, counters)
	return counters
}

// lowCardinalityMetrics reports whether the per-actor instruments are reported
// once per actor kind instead of once per actor. The flag is set during
// construction by WithLowCardinalityMetrics and never changes afterwards.
func (x *actorSystem) lowCardinalityMetrics() bool {
	return x.metricLowCardinality
}

// getRemoting returns the remoting instance of the actor system
// This method is used internally to access the remoting functionality
// and is not intended for external use.
func (x *actorSystem) getRemoting() remoteclient.Client {
	x.locker.RLock()
	remoting := x.remoting
	x.locker.RUnlock()
	return remoting
}

// getLogger returns the system logger without locking; see ActorSystem.getLogger.
func (x *actorSystem) getLogger() log.Logger {
	return x.logger
}

// getEventsStream returns the system's event stream.
func (x *actorSystem) getEventsStream() eventstream.Stream {
	return x.eventsStream
}

// getDataCenterController returns the data center controller
func (x *actorSystem) getDataCenterController() *datacentercontroller.Controller {
	x.locker.RLock()
	dataCenterController := x.dataCenterController
	x.locker.RUnlock()
	return dataCenterController
}

// getDataCenterConfig returns the data center configuration.
func (x *actorSystem) getDataCenterConfig() *datacenter.Config {
	x.locker.RLock()
	defer x.locker.RUnlock()
	if x.clusterConfig == nil {
		return nil
	}
	return x.clusterConfig.dataCenterConfig
}

func (x *actorSystem) getClusterStore() cluster.Store {
	x.locker.RLock()
	store := x.clusterStore
	x.locker.RUnlock()
	return store
}

// getLateGrainMessages returns the queues of messages that reached a grain
// instance after it deactivated.
func (x *actorSystem) getLateGrainMessages() *lateGrainMessages {
	return &x.lateGrainMessages
}

// getGrains returns the grains map of the actor system
func (x *actorSystem) getGrains() *xsync.Map[string, *grainPID] {
	x.locker.RLock()
	grains := x.grains
	x.locker.RUnlock()
	return grains
}

// getSingletonManager returns the system singleton manager
func (x *actorSystem) getSingletonManager() *PID {
	x.locker.RLock()
	singletonManager := x.singletonManager
	x.locker.RUnlock()
	return singletonManager
}

// getRelocator returns the relocator PID
func (x *actorSystem) getRelocator() *PID {
	x.locker.RLock()
	rebalancer := x.relocator
	x.locker.RUnlock()
	return rebalancer
}

// beginRelocation registers an in-flight relocation for the departed peer
// address, holding its peer state snapshot. It returns false when a relocation
// for that address is already in flight, so duplicate NodeLeft events do not
// dispatch a second rebalance.
func (x *actorSystem) beginRelocation(peerAddress string, peerState *internalpb.PeerState) bool {
	x.relocationJobsLocker.Lock()
	defer x.relocationJobsLocker.Unlock()

	if _, exists := x.relocationJobs[peerAddress]; exists {
		return false
	}

	x.relocationJobs[peerAddress] = peerState
	return true
}

// relocationJob returns the peer state snapshot of the in-flight relocation
// registered for the departed peer address, if any.
func (x *actorSystem) relocationJob(peerAddress string) (*internalpb.PeerState, bool) {
	x.relocationJobsLocker.Lock()
	defer x.relocationJobsLocker.Unlock()

	peerState, ok := x.relocationJobs[peerAddress]
	return peerState, ok
}

// endRelocation releases the in-flight relocation registered for the departed
// peer address so a future departure of the same address can rebalance again.
func (x *actorSystem) endRelocation(peerAddress string) {
	x.relocationJobsLocker.Lock()
	delete(x.relocationJobs, peerAddress)
	x.relocationJobsLocker.Unlock()
}

// cachePeerRemotingPorts refreshes the peers-address -> remoting-port cache from
// current live membership (peers plus self). It merges rather than replaces so a
// node that has just departed remains resolvable until its NodeLeft is handled;
// forgetPeerRemotingPort prunes the entry afterwards to keep the map bounded.
// It reports whether the cache was refreshed: false means that the membership
// could not be read and the cache was left as it was.
func (x *actorSystem) cachePeerRemotingPorts(ctx context.Context) bool {
	if !x.clusterEnabled.Load() || x.cluster == nil {
		return false
	}

	peers, err := x.cluster.Peers(ctx)
	if err != nil {
		x.logger.Warnf("node=%s failed to refresh peer remoting ports: %v (hint: check cluster connectivity)", x.String(), err)
		return false
	}

	// include self so a same-host layout (multiple nodes on one host) never
	// misattributes the local node's remoting port to a departed peer
	x.peerRemotingPorts.Set(x.PeersAddress(), x.Port())

	for _, peer := range peers {
		x.peerRemotingPorts.Set(peer.PeerAddress(), peer.RemotingPort)
	}

	return true
}

// peerRemotingPort returns the cached remoting port for a peers address.
func (x *actorSystem) peerRemotingPort(peerAddress string) (int, bool) {
	return x.peerRemotingPorts.Get(peerAddress)
}

// forgetPeerRemotingPort drops a peers address from the cache once its departure
// has been handled, bounding the map under churn (a stable address that leaves
// and rejoins is re-added on the next membership refresh).
func (x *actorSystem) forgetPeerRemotingPort(peerAddress string) {
	x.peerRemotingPorts.Delete(peerAddress)
}

// forgetPeerUnlessRejoined removes the cache entry of the crashed node at
// peerAddress at the end of its crash recovery, but only when the node has not
// come back.
//
// The cache has one entry per node: the key is the node's peers address and
// the value is its remoting port. Crash recovery needs that port to find the
// node's actors and grains in the cluster registry, so a node without an
// entry cannot be recovered when it crashes.
//
// Crash recovery takes several seconds, and the crashed node can restart at
// the same address during that time. When it does, its NodeJoined event writes
// a new entry for it. Removing that entry would break the recovery of the
// node's next crash, so it has to survive this function.
//
// The function works in three steps:
//
//  1. Remove the entry, remembering the port it held.
//  2. Read the current cluster members and write an entry for each of them
//     (cachePeerRemotingPorts). When the node is a member again, this writes
//     its entry back. When it is still gone, the entry stays removed.
//  3. When the members cannot be read, there is no telling whether the node
//     came back, so write the remembered port back. An entry kept for a node
//     that is gone costs nothing; an entry missing for a live node loses that
//     node's next recovery. The write is skipped when an entry is already
//     there, because a NodeJoined event may have written a newer port in the
//     meantime.
//
// The removal comes before the read on purpose. A node that rejoins before
// the read is written back by step 2. A node that rejoins after the read gets
// its entry from its own NodeJoined event, which runs after the removal. In
// both orders the live node ends up with an entry.
//
// A system that is stopping or has stopped only does step 1: its cluster must
// not be read, and shutdown clears the whole cache anyway.
func (x *actorSystem) forgetPeerUnlessRejoined(ctx context.Context, peerAddress string) {
	// step 1
	port, cached := x.peerRemotingPorts.LoadAndDelete(peerAddress)

	if x.isStoppingOrStopped() {
		return
	}

	// step 2
	refreshed := x.cachePeerRemotingPorts(ctx)

	// step 3
	if !refreshed && cached {
		x.peerRemotingPorts.SetIfAbsent(peerAddress, port)
	}
}

// completeSpawn finishes a local spawn: it attaches and publishes the actor
// through attachAndPublish and then, for a reliable endpoint, runs the second
// half of the spawn transaction. AsReliableProducer/AsReliableConsumer only
// record intent on the spawn configuration; the controller companion comes to
// exist here, in the one funnel every local spawn path shares. An endpoint
// without its controller would look alive while no message could ever flow,
// so a companion that cannot start aborts the whole spawn:
// rollbackReliableSpawn stops the endpoint subtree and withdraws the
// published registry records, keeping the error the only trace a failed
// Spawn leaves behind.
func (x *actorSystem) completeSpawn(ctx context.Context, parent, pid *PID) (*PID, error) {
	spawned, err := x.attachAndPublish(ctx, parent, pid)
	if err != nil || spawned != pid {
		// a canonical duplicate already carries its own companion
		return spawned, err
	}

	if pid.reliableDelivery() != nil {
		if err := x.ensureReliableCompanion(ctx, pid); err != nil {
			x.rollbackReliableSpawn(ctx, pid)
			return nil, err
		}
	}

	return pid, nil
}

// attachAndPublish counts the actor, attaches pid to the tree under parent,
// marks it for the death watch, synchronously publishes the registry
// record to the cluster and then schedules the turn that delivers PostStart.
// On publication failure the actor is stopped, so a failed spawn leaves
// nothing behind: the death watch removes the tree node, decrements the
// counter and, for singletons, removes the kind. It is the spawn-completion
// core shared by completeSpawn and the reliable companion transaction, which
// must attach its controller without re-entering the endpoint logic above.
func (x *actorSystem) attachAndPublish(ctx context.Context, parent, pid *PID) (*PID, error) {
	if !pid.isStateSet(systemState) {
		x.increaseActorsCounter()
	}

	if err := x.actors.addNode(parent, pid); err != nil {
		if errors.Is(err, errNodeAlreadyExists) {
			if canonical, ok := x.actors.pidOf(pid.ID()); ok && canonical != pid {
				// A concurrent spawn already registered this identity: hand back the
				// canonical instance and undo the counter bump above, which accounted
				// for a node that was never inserted. The duplicate is deliberately
				// NOT shut down: freeWatchers/freeChildren/freeWatchees resolve tree
				// state by the shared pid.ID(), so stopping the duplicate would
				// detach the canonical instance from the tree.
				if !pid.isStateSet(systemState) {
					x.decreaseActorsCounter()
				}
				// This path should be unreachable while every spawn entry point is
				// serialized through runSpawnActivation; log loudly so an unserialized
				// caller (and the intentionally leaked duplicate) does not go unnoticed.
				x.logger.Warnf("duplicate spawn detected for actor=%s: returning the canonical instance; the duplicate instance is left unmanaged", pid.Name())
				return canonical, nil
			}
		}
		// Same-instance re-adds and other insertion failures keep the historical
		// behavior: proceed with supervision and cluster publication.
	}
	// The death watch is told when the actor stops without a watch edge in
	// the tree (see PID.freeWatchers).
	pid.setState(deathWatchedState, true)

	if err := x.putActorOnCluster(ctx, pid); err != nil {
		x.rollbackSpawn(ctx, pid, "failed cluster publication")
		return nil, err
	}

	// The actor has fully started only now: its PostStart is delivered once
	// it is in the tree and, in a cluster, in the registry, so the handler
	// can rely on both. A spawn that fails before this point does not
	// schedule it; only a message that reached the actor through a local
	// name lookup in the meantime could have run it already. A child spawned
	// from its parent's turn is queued on that turn's worker.
	pid.firePostStartFrom(parent.currentWorker())
	x.recordActorSpawned(pid)
	return pid, nil
}

// attachSystemActor attaches a system actor to the tree under parent and
// delivers its PostStart. System actors are not published to the cluster, so
// attaching them is all that fully starting them takes.
func (x *actorSystem) attachSystemActor(parent, pid *PID) error {
	if err := x.actors.addNode(parent, pid); err != nil {
		return err
	}

	pid.firePostStartFrom(parent.currentWorker())
	return nil
}

// rollbackSpawn stops a partially spawned actor so a failed spawn leaves
// nothing behind. It runs even when the failure was a canceled or timed-out
// ctx, and a stop failure is only logged because the spawn error being rolled
// back is the one the caller must see.
func (x *actorSystem) rollbackSpawn(ctx context.Context, pid *PID, reason string) {
	if err := pid.Shutdown(context.WithoutCancel(ctx)); err != nil {
		x.logger.Errorf("failed to stop actor=%s after %s: %v (hint: check actor PostStop)", pid.Name(), reason, err)
	}
}

// putActorOnCluster writes the actor's registry record and returns once it is
// durably stored. The first write claims the name, a later one (a restart or
// a repair) updates it, and a name another incarnation owns is refused with
// ErrActorAlreadyExists, unless a departed node holds it: that claim is
// written over once (see departedClaim). No-op when clustering is disabled or
// for system actors, except reliable-delivery controller companions, which
// must resolve from any node.
func (x *actorSystem) putActorOnCluster(ctx context.Context, pid *PID) error {
	if !x.clusterEnabled.Load() || (isSystemName(pid.Name()) && pid.reliableCompanion() == nil) {
		return nil
	}

	actor, err := pid.toSerialize()
	if err != nil {
		return err
	}

	err = x.getCluster().PutActor(ctx, actor)
	if errors.Is(err, cluster.ErrActorAlreadyExists) {
		// The name may be held by a node that died without releasing it, which
		// the top-level spawn precondition never sees for a child, a restart or
		// a registry repair. Write over such a claim once, or claim a name
		// freed in between; a claim that cannot be resolved keeps the conflict
		// this publication already has.
		qualifiedName := pid.getAddress().QualifiedName()
		stale, free, cerr := x.departedClaim(ctx, qualifiedName)

		switch {
		case cerr != nil:
			x.logger.Warnf("node=%s could not resolve the registry claim of actor=%s: %v (hint: the name is reported as taken)", x.String(), qualifiedName, cerr)
		case !free:
			// a live member, this node or a singleton holds the name
		case stale == nil:
			err = x.getCluster().PutActor(ctx, actor)
		default:
			err = x.getCluster().ReplaceActor(ctx, actor, stale.GetIncarnationId())
			if err == nil {
				x.logger.Warnf("node=%s took over the registry claim of actor=%s held by departed node=%s", x.String(), qualifiedName, stale.GetAddress())
			}
		}
	}

	if err != nil {
		if errors.Is(err, cluster.ErrActorAlreadyExists) {
			return gerrors.NewErrActorAlreadyExists(pid.Name())
		}

		return err
	}

	return nil
}

// putGrainOnCluster synchronously writes the grain's registry record to the
// cluster store. It only returns nil once the record is durably written, so a
// successful activation implies the grain is resolvable from any node. No-op
// when clustering is disabled or for system grains.
func (x *actorSystem) putGrainOnCluster(ctx context.Context, pid *grainPID) error {
	if !x.clusterEnabled.Load() || isSystemName(pid.getIdentity().Name()) {
		return nil
	}

	grain, err := pid.toWireGrain()
	if err != nil {
		return err
	}

	return x.getCluster().PutGrain(ctx, grain)
}

// setupCluster prepares the cluster engine when clustering is enabled
func (x *actorSystem) setupCluster() error {
	if !x.clusterEnabled.Load() {
		return nil
	}

	x.logger.Info("enabling clustering...")

	if !x.remotingEnabled.Load() {
		x.logger.Error("remoting must be enabled to use clustering (hint: call WithRemote() before WithCluster())")
		return errors.New("clustering needs remoting to be enabled")
	}

	if x.clusterConfig.replicaCount == 1 {
		x.logger.Warn("cluster replica count is 1: registry partitions owned by a crashed node are lost with it, so registry-derived crash recovery will be partial (hint: use WithReplicaCount(2) or higher to keep a backup copy of every partition)")
	}

	x.clusterNode = &discovery.Node{
		Name:          x.name,
		Host:          x.remoteConfig.BindAddr(),
		DiscoveryPort: x.clusterConfig.discoveryPort,
		PeersPort:     x.clusterConfig.peersPort,
		RemotingPort:  x.remoteConfig.BindPort(),
		Roles:         x.clusterConfig.getRoles(),
	}

	x.cluster = cluster.New(
		x.name,
		x.clusterConfig.discovery,
		x.clusterNode,
		cluster.WithLogger(x.logger),
		cluster.WithShardCount(x.clusterConfig.partitionCount),
		cluster.WithPartitioner(x.partitionHasher),
		cluster.WithMinimumMembersQuorum(x.clusterConfig.minimumPeersQuorum),
		cluster.WithMembersWriteQuorum(x.clusterConfig.writeQuorum),
		cluster.WithMembersReadQuorum(x.clusterConfig.readQuorum),
		cluster.WithReplicasCount(x.clusterConfig.replicaCount),
		cluster.WithTLS(x.tlsInfo),
		cluster.WithWriteTimeout(x.clusterConfig.writeTimeout),
		cluster.WithReadTimeout(x.clusterConfig.readTimeout),
		cluster.WithShutdownTimeout(x.clusterConfig.shutdownTimeout),
		cluster.WithDataTableSize(x.clusterConfig.tableSize),
		cluster.WithBootstrapTimeout(x.clusterConfig.bootstrapTimeout),
		cluster.WithRoutingTableInterval(x.clusterConfig.clusterStateSyncInterval),
		cluster.WithBalancerInterval(x.clusterConfig.clusterBalancerInterval),
		cluster.WithConvergenceTimeout(x.clusterConfig.convergenceTimeout),
		cluster.WithNetworkProfile(x.clusterConfig.networkProfile),
	)

	var err error
	x.clusterStore, err = cluster.NewBoltStore(x.clusterConfig.storeDir)
	if err != nil {
		x.logger.Errorf("failed to initialize cluster store: %v (hint: check disk space, BoltDB path permissions)", err)
		return err
	}

	for _, kind := range x.clusterConfig.kinds.Values() {
		x.registry.Register(kind)
		x.logger.Debugf("kind=%s registered", types.Name(kind))
	}

	grains := x.clusterConfig.grains.Values()
	if len(grains) > 0 {
		for _, grain := range grains {
			x.registry.Register(grain)
			x.logger.Debugf("grain=%s registered", types.Name(grain))
		}
	}

	x.logger.Info("clustering is enabled")
	return nil
}

// startCluster enables clustering. When clustering is enabled remoting is also enabled to facilitate remote
// communication
func (x *actorSystem) startCluster(ctx context.Context) error {
	if !x.clusterEnabled.Load() {
		return nil
	}

	x.logger.Info("starting cluster engine...")
	if err := x.cluster.Start(ctx); err != nil {
		x.logger.Errorf("failed to start cluster engine: %v (hint: check discovery peers, network, firewall)", err)
		return err
	}

	x.logger.Info("cluster engine successfully started")

	x.setupGrainActivationBarrier(ctx)

	// Seed the peers-address -> remoting-port cache from the current membership
	// before the events loop starts, so a node that was already a member at
	// startup can still be resolved by handleNodeLeftEvent when it later crashes
	// without a graceful-shutdown snapshot.
	x.cachePeerRemotingPorts(ctx)

	x.eventsQueue = x.cluster.Events()
	go x.clusterEventsLoop()

	if err := x.cleanupStaleLocalActors(ctx); err != nil {
		x.logger.Warnf("failed to cleanup stale cluster actors: %v", err)
	}

	x.logger.Info("clustering started")
	return nil
}

// cleanupStaleLocalActors reconciles cluster actor records that belong to this
// node but have no corresponding local PID, which happens when a previous
// incarnation of this node crashed and restarted at the same address (a
// container restart in place) without the cluster ever observing a NodeLeft.
// Relocatable actors are respawned locally from their registry record, exactly
// as crash relocation would have recreated them on a survivor; without this
// they would be erased with no relocation, no event and no trace. Singleton
// and non-relocatable records are removed: singletons are re-arbitrated by the
// leader on demand and non-relocatable actors are lost with their incarnation
// by design. This is best-effort for unclean restarts and does not fail
// startup on errors.
func (x *actorSystem) cleanupStaleLocalActors(ctx context.Context) error {
	if !x.clusterEnabled.Load() || x.cluster == nil {
		return nil
	}

	timeout := time.Second
	if x.clusterConfig != nil {
		timeout = x.clusterConfig.readTimeout
	}

	actors, err := x.cluster.Actors(ctx, timeout)
	if err != nil {
		return err
	}

	host := x.remoteConfig.BindAddr()
	port := x.remoteConfig.BindPort()
	selfAddress := net.JoinHostPort(host, strconv.Itoa(port))
	recovered := 0

	for _, actor := range actors {
		addr, err := address.Parse(actor.GetAddress())
		if err != nil {
			x.logger.Warnf("failed to parse cluster actor address %q: %v", actor.GetAddress(), err)
			continue
		}

		if !strings.EqualFold(addr.System(), x.name) {
			continue
		}
		if addr.Host() != host || addr.Port() != port {
			continue
		}
		// Reserved names never have registry records, with one exception: the
		// reliable-delivery controller companions. A companion record without
		// a live local controller is an orphan of the previous incarnation
		// (companions are never recovered; endpoint recovery spawns a fresh
		// one under a new incarnation), so it falls through to the
		// non-relocatable removal below.
		if isSystemName(addr.Name()) && actor.GetReliableCompanion() == nil {
			continue
		}
		if _, ok := x.actors.node(addr.String()); ok {
			continue
		}

		// a companion record never enters the recovery branch, whatever its
		// relocatable flag claims: companions are rebuilt by their endpoint's
		// spawn transaction, never recovered from a record
		if actor.GetSingleton() == nil && actor.GetRelocatable() && actor.GetReliableCompanion() == nil {
			if err := x.recreateActorFromWire(ctx, actor, selfAddress); err != nil {
				x.logger.Warnf("failed to recover actor %s from a previous incarnation of this node: %v", addr.String(), err)
				continue
			}

			recovered++
			continue
		}

		reowned, err := x.cluster.RemoveActor(ctx, addr.QualifiedName(), actor.GetIncarnationId())
		if err != nil {
			x.logger.Warnf("failed to remove stale cluster actor %s: %v", addr.String(), err)
			continue
		}

		if reowned != nil {
			x.logger.Debugf("stale cluster actor %s is owned by another incarnation, leaving its record", addr.String())
			continue
		}

		x.logger.Debugf("removed stale cluster actor %s", addr.String())
	}

	if recovered > 0 {
		x.logger.Infof("recovered %d relocatable actor(s) from a previous incarnation of node=%s", recovered, selfAddress)
	}

	return nil
}

// setupRemoting creates the remoting client with transport settings, built-in
// protocol serializers, and user-defined serializers.
func (x *actorSystem) setupRemoting() error {
	deliverySerializer := new(commands.DeliverySerializer)
	opts := []remoteclient.ClientOption{
		// set the compression algorithm to use by the remoting client
		remoteclient.WithClientCompression(x.remoteConfig.Compression()),
		// set the idle timeout for the remoting client
		remoteclient.WithClientIdleTimeout(x.remoteConfig.IdleTimeout()),
		// set the max idle connections for the remoting client
		remoteclient.WithClientMaxIdleConns(x.remoteConfig.MaxIdleConns()),
		// set the dial timeout for the remoting client
		remoteclient.WithClientDialTimeout(x.remoteConfig.DialTimeout()),
		// set the keep alive interval for the remoting client
		remoteclient.WithClientKeepAlive(x.remoteConfig.KeepAlive()),
		remoteclient.WithClientProtocolPin(x.remoteConfig.ProtocolPin()),
		remoteclient.WithClientWriteTimeout(x.remoteConfig.WriteTimeout()),
		remoteclient.WithClientReadIdleTimeout(x.remoteConfig.ReadIdleTimeout()),
		remoteclient.WithClientOrdinaryLanes(x.remoteConfig.OrdinaryLanes()),
		remoteclient.WithClientLargeMessageDestinations(x.remoteConfig.LargeMessageDestinations()),
		remoteclient.WithClientMaxConcurrentLargeTransfers(x.remoteConfig.MaxConcurrentLargeTransfers()),
		remoteclient.WithClientMaxFrameSize(x.remoteConfig.MaxFrameSize()),
		remoteclient.WithClientMaxMessageSize(x.remoteConfig.MaxMessageSize()),
		remoteclient.WithClientChunkSize(x.remoteConfig.ChunkSize()),
		remoteclient.WithClientInitialCredits(x.remoteConfig.CreditWindow()),
		// Register built-in serializers for native actor message types.
		// These are internal and not visible to application code.
		remoteclient.WithClientSerializers(new(PoisonPill), &poisonPillSerializer{}),
		remoteclient.WithClientSerializers(new(Terminated), &terminatedSerializer{}),
		remoteclient.WithClientSerializers(new(commands.AsyncRequest), &commands.AsyncRequestSerializer{}),
		remoteclient.WithClientSerializers(new(commands.AsyncResponse), &commands.AsyncResponseSerializer{}),
		remoteclient.WithClientSerializers(new(commands.RegisterConsumer), deliverySerializer),
		remoteclient.WithClientSerializers(new(commands.RegistrationAck), deliverySerializer),
		remoteclient.WithClientSerializers(new(commands.Request), deliverySerializer),
		remoteclient.WithClientSerializers(new(commands.Ack), deliverySerializer),
		remoteclient.WithClientSerializers(new(commands.SequencedMessage), deliverySerializer),
		// set the dependency registry for the remoting client
		remoteclient.WithDependencyRegistry(x.registry),
	}

	// Forward user-defined serializers from the remote config so that both the
	// server (inbound deserialization) and the client (outbound serialization)
	// use the same set of serializers.
	opts = append(opts, remoteclient.ClientSerializerOptions(x.remoteConfig)...)

	if propagator := x.remoteConfig.ContextPropagator(); propagator != nil {
		opts = append(opts, remoteclient.WithClientContextPropagator(propagator))
	}

	if x.tlsInfo != nil {
		opts = append(opts, remoteclient.WithClientTLS(x.tlsInfo.ClientConfig))
	}

	// Outbound RemoteTell coalescer. Internal optimization — amortizes the
	// per-RPC cost across messages that pile up while a previous send is in
	// flight (Nagle-style). On an idle destination, the first message is
	// flushed immediately; batching only kicks in naturally when load exceeds
	// the RPC completion rate. Whole-batch failures (transport or protocol)
	// are fanned out to the local dead-letter actor so operators and
	// subscribers of the dead-letter event stream observe them the same way
	// they observe local-delivery failures.
	x.startCoalescedFailureDrain()
	opts = append(opts,
		remoteclient.WithSendCoalescing(remoteSendCoalescingMaxBatch),
		remoteclient.WithTellFailureHandler(x.enqueueCoalescedFailure),
	)

	x.remoting = remoteclient.NewClient(opts...)
	return nil
}

// startMessagesScheduler starts the messages scheduler
func (x *actorSystem) startMessagesScheduler(ctx context.Context) {
	x.scheduler.Start(ctx)
}

// startEviction starts the eviction process for the actor system. Each run
// gets its own stop signal: shutdown closes it, and a Start that follows a
// Stop must not reuse a closed one.
func (x *actorSystem) startEviction() {
	if x.evictionStrategy != nil {
		x.evictionStopSig = make(chan types.Unit, 1)
		go x.evictionLoop(x.evictionStopSig)
	}
}

// validateExtensions validates extensions
func (x *actorSystem) validateExtensions() error {
	for _, ext := range x.extensions.Values() {
		if ext != nil {
			if err := validation.NewIDValidator(ext.ID()).Validate(); err != nil {
				return err
			}
		}
	}
	return nil
}

// startupCleanup tears down partially-started components on startup failure.
// Unlike shutdown(), this can be called while starting=true and started=false.
func (x *actorSystem) startupCleanup(ctx context.Context) {
	x.shuttingDown.Store(true)
	x.stopDataCenterLeaderWatch()
	_ = x.stopDataCenterController(ctx)

	actors := x.localActors()
	_ = x.shutdownCluster(ctx, actors, nil)
	_ = x.shutdownRemoting(ctx)

	if x.eventsStream != nil {
		x.eventsStream.Close()
	}

	x.stopDispatchers()
	x.reset()
}

// reset the actor system
func (x *actorSystem) reset() {
	x.started.Store(false)
	x.starting.Store(false)
	// the extensions are kept: they are configured once, by WithExtensions, and
	// the next Start must find them; the CRDT config extension is set again by
	// spawnReplicator on every Start
	x.actors.reset()
	x.grains.Reset()
	x.remoteSenderAddresses.Reset()
	x.shuttingDown.Store(false)

	// Shutdown does not wait for in-flight actor turns to drain, so a turn may
	// still read these fields through their guarded getters while reset runs;
	// clearing them must hold the same locks the getters use.
	x.locker.Lock()
	x.clusterStore = nil
	x.dataCenterController = nil
	x.locker.Unlock()

	x.dataCenterLeaderMutex.Lock()
	x.dataCenterLeaderTicker = nil
	x.dataCenterLeaderMutex.Unlock()

	x.dataCenterReconcileInFlight.Store(false)
}

// shutdown stops the actor system
func (x *actorSystem) shutdown(ctx context.Context) (err error) {
	// we only shut down the actor system when it is starting or not yet started
	if x.starting.Load() || !x.started.Load() {
		return gerrors.ErrActorSystemNotStarted
	}

	x.logger.Info("shutdown process begins")
	x.shuttingDown.Store(true)

	defer func() {
		x.unregisterMetrics()
		x.reset()
		// Signal dispatcher shutdown after all actors are torn down and
		// state is reset. We do not wait for workers to exit because this
		// shutdown path may be running on one of the worker goroutines
		// (e.g. triggered from an actor receive handler). Workers exit
		// autonomously once their current turn completes.
		x.stopDispatchers()
		err = multierr.Combine(err, x.logger.Flush())
	}()

	if x.evictionStrategy != nil {
		close(x.evictionStopSig)
	}

	if x.passivator != nil {
		x.passivator.Stop(ctx)
	}

	if x.scheduler != nil {
		x.scheduler.Stop(ctx)
	}

	actorRefs := x.localActors()

	// create a context with timeout to avoid blocking shutdown indefinitely
	ctx, cancel := context.WithTimeout(ctx, x.shutdownTimeout)
	defer cancel()

	// Run shutdown hooks and collect errors
	hooksErr := x.runShutdownHooks(ctx)

	// Stop data center leader watch and controller
	x.stopDataCenterLeaderWatch()
	stoperr := x.stopDataCenterController(ctx)
	hooksErr = multierr.Combine(hooksErr, stoperr)

	// Build peer state snapshot early in shutdown process.
	// Actual persistence happens later in shutdownCluster before leaving membership.
	peerState, preShutdownErr := x.preShutdown()
	if preShutdownErr != nil {
		x.logger.Errorf("failed to build peer state snapshot: %v (hint: check cluster connectivity)", preShutdownErr)
		// Continue with shutdown to free resources, but track error
	}

	// Helper to shut down cluster and remoting
	// Includes preShutdownErr in the chain so it's properly tracked and returned
	shutdownClusterAndRemoting := func() error {
		return chain.
			New(chain.WithRunAll()).
			AddRunner(func() error { return preShutdownErr }).
			AddRunner(func() error { return x.shutdownCluster(ctx, actorRefs, peerState) }).
			AddRunner(func() error { return x.shutdownRemoting(ctx) }).
			Run()
	}

	// shutdown user-facing actors first so grains can be safely deactivated without in-flight usage
	if err := chain.
		New(chain.WithFailFast(), chain.WithContext(ctx)).
		AddContextRunnerIf(x.getUserGuardian() != nil, x.getUserGuardian().Shutdown).
		AddContextRunnerIf(x.getSingletonManager() != nil, x.getSingletonManager().Shutdown).
		AddContextRunnerIf(x.getRelocator() != nil, x.getRelocator().Shutdown).
		AddContextRunnerIf(x.getDeadletter() != nil, x.getDeadletter().Shutdown).
		AddContextRunnerIf(x.getDeathWatch() != nil, x.getDeathWatch().Shutdown).
		Run(); err != nil {
		x.logger.Errorf("failed to shutdown cleanly: %v (hint: check actor PostStop, supervision)", err)
		clusterErr := shutdownClusterAndRemoting()
		// Combine all errors if present
		return multierr.Combine(hooksErr, err, clusterErr)
	}

	// Route grain deactivation through the mailbox. Sending a PoisonPill
	// instead of calling deactivate directly means OnDeactivate runs
	// inside the grain's dispatcher turn, under schedState.Processing —
	// the same lock that serialises OnReceive. That removes the need
	// for a dispatcher-wide drain and eliminates the OnReceive /
	// OnDeactivate race at its source. ctx bounds how long we wait for
	// all grains to finish; any grain that doesn't drain in time is
	// abandoned (the pill sits in its mailbox and is lost when the
	// dispatcher is signalled to stop later in the defer).
	poisonErr := x.poisonAllGrains(ctx)

	// shutdown remaining system actors
	if err := chain.
		New(chain.WithFailFast(), chain.WithContext(ctx)).
		AddContextRunnerIf(x.TopicActor() != nil, x.TopicActor().Shutdown).
		AddContextRunnerIf(x.NoSender() != nil, x.NoSender().Shutdown).
		AddContextRunnerIf(x.getSystemGuardian() != nil, x.getSystemGuardian().Shutdown).
		AddContextRunnerIf(x.getRootGuardian() != nil, x.getRootGuardian().Shutdown).
		Run(); err != nil {
		x.logger.Errorf("failed to shutdown cleanly: %v (hint: check system actor PostStop)", err)
		clusterErr := shutdownClusterAndRemoting()
		// Combine all errors if present
		return multierr.Combine(hooksErr, poisonErr, err, clusterErr)
	}

	x.actors.deleteNode(x.getRootGuardian())

	if x.eventsStream != nil {
		x.eventsStream.Close()
	}

	// Always attempt to shutdown cluster and remoting
	// clusterErr includes preShutdownErr if it exists (via chain)
	clusterErr := shutdownClusterAndRemoting()
	if clusterErr != nil {
		x.logger.Errorf("failed shutdown: %v (hint: check cluster/remoting shutdown)", clusterErr)
		return multierr.Combine(hooksErr, poisonErr, clusterErr)
	}

	if hooksErr != nil || poisonErr != nil {
		if hooksErr != nil {
			x.logger.Errorf("failed shutdown cleanly: %v (hint: check PreStop/PostStop hooks)", hooksErr)
		}
		return multierr.Combine(hooksErr, poisonErr)
	}

	x.logger.Info("shutdown successfully")
	return nil
}

// poisonAllGrains sends a PoisonPill to every active grain and waits, bounded
// by ctx, for each pill's acknowledgment: sent after OnDeactivate ran on the
// grain's own turn, behind the messages queued before the pill, or at once for
// a grain already deactivated. The pill goes past the capacity of a bounded
// mailbox, so a grain busy under backpressure drains and deactivates like any
// other. A grain whose OnDeactivate failed is named in the returned error.
// Returns ctx.Err() as well when the deadline expires first; the grains still
// pending keep their pill in the mailbox and lose it when the dispatcher
// stops, so their OnDeactivate does not run.
func (x *actorSystem) poisonAllGrains(ctx context.Context) error {
	if x.grains.Len() == 0 {
		return nil
	}

	type pendingPill struct {
		grain *grainPID
		ack   chan error
	}

	grains := x.grains.Values()
	x.logger.Debugf("deactivating %d grains via PoisonPill...", len(grains))

	pending := make([]pendingPill, 0, len(grains))
	for _, grain := range grains {
		if !grain.isActive() {
			x.grains.Delete(grain.getIdentity().String())
			continue
		}

		// Cancel in-flight requests first: the cancellations flow through the
		// response queue and unpause a grain blocked in StashNonReentrant mode,
		// so the pill below can be consumed instead of waiting out a pause that
		// nothing would ever end.
		grain.enqueueInFlightCancellations()

		pending = append(pending, pendingPill{grain: grain, ack: grain.enqueuePoisonPill(ctx)})
	}

	var failed []error
	for _, pill := range pending {
		select {
		case err := <-pill.ack:
			// The process shard is the context's pool shard: nextGrainContextShard masks it the way the pool does.
			putGrainErrorChannel(pill.grain.ctxShard, pill.ack)
			x.grains.Delete(pill.grain.getIdentity().String())

			if err != nil {
				x.logger.Errorf("grain=%s was not deactivated cleanly: %v", pill.grain.getIdentity().String(), err)
				failed = append(failed, fmt.Errorf("grain=%s: %w", pill.grain.getIdentity().String(), err))
				continue
			}

			x.logger.Debugf("grain=%s deactivated", pill.grain.getIdentity().String())
		case <-ctx.Done():
			// A late ack may still land on the abandoned channel, so it is not
			// returned to its shard; the collector takes it.
			x.logger.Errorf(
				"shutdown context expired before grain=%s finished deactivating (hint: OnDeactivate will not run for remaining grains)",
				pill.grain.getIdentity().String(),
			)

			if len(failed) == 0 {
				return ctx.Err()
			}

			return errors.Join(append(failed, ctx.Err())...)
		}
	}

	return errors.Join(failed...)
}

// resyncActors resyncs all actors in the actor system.
// This is only called on a NodeLeft event to repair registry entries whose
// owning partition was lost with the departed node (see handleNodeLeftEvent).
func (x *actorSystem) resyncActors() error {
	// The caller chain (handleNodeLeftEvent) carries no context, so the
	// synchronous writes run on a background context like the old
	// replication drainer did.
	ctx := context.Background()
	actors := x.localActors()

	for _, actor := range actors {
		if err := x.putActorOnCluster(ctx, actor); err != nil {
			// this node's copy lost its name to another incarnation: repairing
			// its record would overwrite the owner's, so it is skipped and the
			// remaining actors are still repaired
			if errors.Is(err, gerrors.ErrActorAlreadyExists) {
				x.logger.Warnf("skipping resync of actor=%s: its name is owned by another incarnation (hint: this node's copy is stale)", pathString(actor.Path()))
				continue
			}

			x.logger.Errorf("failed to resync actor=%s: %v (hint: check cluster connectivity)", pathString(actor.Path()), err)
			return fmt.Errorf("failed to resync Actor (%s): %w", pathString(actor.Path()), err)
		}
	}
	return nil
}

// resyncGrains resyncs all grains in the actor system.
// This is only called on a NodeLeft event to repair registry entries whose
// owning partition was lost with the departed node (see handleNodeLeftEvent).
func (x *actorSystem) resyncGrains() error {
	// See resyncActors for why a background context is used here.
	ctx := context.Background()
	grains := x.grains.Values()

	for _, grain := range grains {
		if err := x.putGrainOnCluster(ctx, grain); err != nil {
			x.logger.Errorf("failed to resync grain=%s: %v (hint: check cluster connectivity)", grain.getIdentity().String(), err)
			return fmt.Errorf("failed to resync Grain (%s): %w", grain.getIdentity().String(), err)
		}
	}
	return nil
}

// clusterEventsLoop consumes cluster topology events, publishes them on the
// event stream and reconciles cluster leadership. It runs in a single goroutine,
// so the leadership state stays free of data races without locking.
func (x *actorSystem) clusterEventsLoop() {
	for event := range x.eventsQueue {
		x.handleClusterEvent(event)
	}
}

// handleClusterEvent forwards a single cluster event to the event stream and
// applies any side effects. Leadership changes are detected by the cluster
// engine and arrive here as LeaderChangedEvent, so this only forwards them.
func (x *actorSystem) handleClusterEvent(event *cluster.Event) {
	if x.isStopping() || !x.InCluster() || event == nil || event.Payload == nil {
		return
	}

	var message any
	switch evt := event.Payload.(type) {
	case *cluster.NodeJoinedEvent:
		message = NewNodeJoined(evt.Address, evt.Timestamp)
	case *cluster.NodeLeftEvent:
		message = NewNodeLeft(evt.Address, evt.Timestamp)
	case *cluster.LeaderChangedEvent:
		message = NewLeaderChanged(evt.Address, evt.Timestamp)
	default:
		x.logger.Warnf("node=%s received unknown cluster event type=%T", x.String(), evt)
		return
	}

	if x.eventsStream != nil {
		x.logger.Debugf("node=%s publishing cluster event=%s", x.String(), event.Type)
		x.eventsStream.Publish(eventsTopic, message)
		x.logger.Debugf("node=%s published cluster event=%s successfully", x.String(), event.Type)
	}

	switch event.Type {
	case cluster.NodeLeft:
		x.membersLeftCount.Inc()
		x.handleNodeLeftEvent(event)
	case cluster.NodeJoined:
		x.membersJoinedCount.Inc()
		x.handleNodeJoinedEvent(event)
	}
}

// handleNodeJoinedEvent processes a NodeJoined cluster event.
func (x *actorSystem) handleNodeJoinedEvent(event *cluster.Event) {
	nodeJoined := event.Payload.(*cluster.NodeJoinedEvent)
	x.logger.Infof("node=%s detected node joined event: node=%s", x.String(), nodeJoined.Address)

	// Refresh the peers-address -> remoting-port cache so the joining node (and
	// any membership churn since the last event) is resolvable when it later
	// departs without a graceful-shutdown snapshot (see handleNodeLeftEvent).
	x.cachePeerRemotingPorts(context.Background())

	// A member that restarts at the same host:port within its own handoff
	// window is reachable again: close the window so name-based sends resolving
	// to it are delivered instead of being stalled or refused as mid-relocation
	// for the remainder of the window.
	x.markEndpointRecovered(nodeJoined.Address)

	x.tryOpenGrainActivationBarrier(context.Background())
	// A joining node does not invalidate any existing registry entry: the
	// cluster store (Olric DMap) migrates partition data to the new owner as
	// part of rebalancing, so re-putting every local actor and grain here would
	// be O(total cluster actors) redundant writes. Repair on departure only
	// (handleNodeLeftEvent), where partitions can actually be dropped.
	//
	// Tradeoff (deliberate): with replicaCount=1 a partition has
	// no backup, so if a migration to the joining node is disrupted mid-flight
	// its entries can be lost, and that loss is not repaired until the next
	// departure-triggered resync. Repairing here on every join would trade a
	// rare, self-correcting gap for a guaranteed O(cluster actors) write storm on
	// every membership addition. Running with replicaCount>1 removes the gap
	// (olric keeps a backup of each partition during migration), and the default
	// is two replicas; a cluster configured with one replica accepts the gap.
	x.triggerDataCentersReconciliation()
}

// handleNodeLeftEvent processes a NodeLeft cluster event.
func (x *actorSystem) handleNodeLeftEvent(event *cluster.Event) {
	nodeLeft := event.Payload.(*cluster.NodeLeftEvent)
	x.logger.Infof("node=%s detected node left event: node=%s", x.String(), nodeLeft.Address)
	if x.remoting != nil {
		if port, ok := x.peerRemotingPort(nodeLeft.Address); ok {
			if hostPort, ok := address.HostPortOf(nodeLeft.Address); ok {
				if host, _, err := net.SplitHostPort(hostPort); err == nil {
					x.remoting.ClosePeer(host, port)
				}
			}
		}
	}

	// The departed node is already gone from membership, so prune its cached
	// remoting port once its departure has been fully handled. Doing so keeps
	// the cache bounded under churn; a stable address that leaves and rejoins
	// is re-added on the next membership refresh. When crash recovery runs
	// asynchronously (gateCrashRecovery), the goroutine takes ownership of the
	// pruning: a deferred prune here would race the recovery's registry
	// derivation, which resolves the remoting port from this cache seconds
	// later, and losing that race silently skips the whole rebalance.
	pruneCachedPort := true

	defer func() {
		if pruneCachedPort {
			x.forgetPeerRemotingPort(nodeLeft.Address)
		}
	}()

	x.pruneRemoteWatchesForNode(context.Background(), nodeLeft.Address, nodeLeft.Timestamp)
	// Repair the cluster store after a departure. With a replica count of 1 the
	// partitions owned by the departed node are lost, so surviving nodes re-put
	// their own live actors and grains to restore any registry entries that were
	// hosted on those partitions. When the cluster keeps replicas this repair is
	// skipped because olric promotes the backups itself (see resyncAfterClusterEvent).
	// Relocation (below) handles the departed node's own actors and grains separately.
	x.resyncAfterClusterEvent(event.Type, nodeLeft.Address)
	x.triggerDataCentersReconciliation()

	if !x.relocationEnabled.Load() {
		return
	}

	// Open a bounded handoff window for the departed node's remoting endpoint so
	// senders on this node briefly retry (rather than fail) while its actors are
	// recreated on a survivor. This runs on every node, not just the leader,
	// because any node may route a message to the departed node's actors.
	x.markEndpointRelocating(nodeLeft.Address)

	// Stop does not wait for this handler: once it has reset the system the
	// store is gone and the departure is no longer this node's to handle. A
	// store read here and closed by Stop afterwards fails its calls instead.
	store := x.getClusterStore()
	if store == nil {
		x.logger.Debugf("node=%s stopped; ignoring node=%s left", x.String(), nodeLeft.Address)
		return
	}

	ctx := context.Background()

	if x.cluster.IsLeader(ctx) {
		x.logger.Infof("leader=%s initiating rebalancing for node=%s", x.String(), nodeLeft.Address)

		// fetch the peer state of the node that left from the cluster store
		peerState, ok := store.GetPeerState(ctx, nodeLeft.Address)
		if !ok {
			// No graceful-shutdown snapshot: the node most likely crashed.
			// Reconstruct the relocation set from the replicated registry so its
			// actors and grains are still recovered onto surviving nodes. The
			// derivation is gated on olric's partition repair going quiet and
			// therefore runs off the events loop (see gateCrashRecovery), which
			// consults the remoting-port cache once the gate opens: the cache
			// entry must outlive this handler, so the recovery goroutine owns
			// its pruning.
			x.logger.Warnf("leader=%s found no snapshot for node=%s; deriving relocation set from the cluster registry", x.String(), nodeLeft.Address)
			pruneCachedPort = false
			go x.gateCrashRecovery(nodeLeft.Address)
			return
		}

		if !x.shouldRebalance(peerState) {
			x.logger.Debugf("leader=%s found no node=%s state to rebalance", x.String(), nodeLeft.Address)
			// Drop any stored snapshot for the departed address. A graceful
			// shutdown persists a snapshot even when it carries no relocatable
			// actors or grains; left in place, that stale empty snapshot would
			// be returned by GetPeerState if the same address later rejoins,
			// accumulates actors and then crashes, suppressing the
			// deriveRelocationSetFromRegistry crash-recovery path and losing the
			// rejoined node's actors silently. Deleting here keeps the skip path
			// self-cleaning; DeletePeerState is a no-op when nothing is stored.
			if err := store.DeletePeerState(ctx, nodeLeft.Address); err != nil {
				x.logger.Errorf("leader=%s failed to remove stale peer=%s state on skipped rebalance: %v (hint: check cluster store)", x.String(), nodeLeft.Address, err)
			}
			return
		}

		// register the relocation job; a duplicate NodeLeft for an in-flight
		// relocation is ignored, while a node address that departs again after
		// a completed relocation is rebalanced again
		if !x.beginRelocation(nodeLeft.Address, peerState) {
			x.logger.Debugf("leader=%s found relocation already in flight for node=%s", x.String(), nodeLeft.Address)
			return
		}

		// announce the relocation on the events stream; a graceful-shutdown
		// snapshot is complete, so this is not best-effort. Published after
		// beginRelocation so a duplicate NodeLeft never emits a second event
		// for an in-flight relocation.
		x.publishRelocationStarted(nodeLeft.Address, peerState, false)

		// dispatch to the relocator; its mailbox is the queue, so a burst of
		// node departures never blocks the cluster events loop
		rebalance := &internalpb.Rebalance{}
		rebalance.SetPeerState(peerState)
		if err := x.systemGuardian.Tell(ctx, x.relocator, rebalance); err != nil {
			x.logger.Errorf("failed to send rebalance to relocator: %v (hint: check relocator state)", err)
			x.endRelocation(nodeLeft.Address)
		}
		return
	}

	// clean up the peer state of the node that left from the cluster store
	x.logger.Debugf("node=%s not leader; cleaning up node=%s left from state cache", x.String(), nodeLeft.Address)

	if err := store.DeletePeerState(ctx, nodeLeft.Address); err != nil {
		x.logger.Errorf("node=%s failed to remove left node=%s from cluster store: %v (hint: check cluster store)", x.String(), nodeLeft.Address, err)
	}

	x.logger.Debugf("node=%s cleaned up node=%s left from state cache", x.String(), nodeLeft.Address)
}

// gateCrashRecovery derives a crashed node's relocation set and dispatches its
// rebalance once olric's post-departure partition repair has gone quiet. A
// SIGKILL leaves olric promoting backups and moving fragments for a while
// after the NodeLeft epoch completes; scanning the registry or respawning
// during that window reads inconsistent replicas (the scan misses records and
// the respawn's duplicate check sees stale ones), turning recoverable actors
// into failures. It runs on its own goroutine so the wait never blocks the
// cluster events loop; the wait is bounded so recovery still proceeds when the
// repair signal never settles.
//
// The whole quiesce-then-derive cycle is retried a bounded number of times:
// recovery runs precisely while the cluster is churning (a replacement node may
// be joining, crash-looping, or flapping), so the derivation's registry scan
// can transiently fail on an unreachable member. Giving up on the first error
// would permanently skip the rebalance and silently lose every actor of the
// crashed node.
func (x *actorSystem) gateCrashRecovery(peerAddress string) {
	ctx := context.Background()

	// this goroutine owns the departed node's remoting-port cache entry (see
	// handleNodeLeftEvent): prune it only once recovery no longer needs it.
	// When recovery sees the node back as a member, the entry belongs to the
	// live node and is left untouched. On every other path the node may still
	// have rejoined without recovery noticing, so the entry is removed through
	// forgetPeerUnlessRejoined, which keeps it in that case.
	pruneCachedPort := true

	defer func() {
		if pruneCachedPort {
			x.forgetPeerUnlessRejoined(ctx, peerAddress)
		}
	}()

	var peerState *internalpb.PeerState

	var claims []staleClaim

	for attempt := 1; ; attempt++ {
		if !x.awaitRelocationQuiescence(peerAddress) {
			return
		}

		// The departure may have been transient: a node whose bootstrap attempt
		// failed and was retried, or one briefly cut off, comes back at the same
		// address while this gate is still waiting. Its actors and grains never
		// left it, and any it registers after rejoining would show up in the
		// scan below as if they were stranded, so relocating them would create a
		// second live instance of each. A member is never recovered from.
		if x.isPeerAlive(ctx, peerAddress) {
			x.logger.Warnf("leader=%s skipping crash recovery for node=%s: the node rejoined the cluster (hint: a transient departure; its actors and grains are still hosted there)", x.String(), peerAddress)
			pruneCachedPort = false

			return
		}

		var ok bool
		if peerState, claims, ok = x.deriveRelocationSetFromRegistry(ctx, peerAddress); ok {
			break
		}

		// an attempt that failed because the system stopped under it is
		// neither reported nor retried
		if x.isStoppingOrStopped() {
			return
		}

		if attempt >= relocationDeriveMaxAttempts {
			x.logger.Errorf("leader=%s could not derive relocation set for node=%s after %d attempts; skipping rebalance (hint: its actors are not recovered; check cluster health)", x.String(), peerAddress, attempt)
			return
		}

		x.logger.Warnf("leader=%s could not derive relocation set for node=%s (attempt %d/%d); retrying in %s", x.String(), peerAddress, attempt, relocationDeriveMaxAttempts, relocationDeriveRetryBackoff)
		pause.For(relocationDeriveRetryBackoff)

		if x.isStoppingOrStopped() {
			return
		}
	}

	// the retries above can keep this goroutine alive across a shutdown, and
	// past it: never publish or dispatch on a system that is stopping or has
	// stopped
	if x.isStoppingOrStopped() {
		return
	}

	// the scan itself can take a while on a large registry, so check once more
	// that the node has not come back before its records are acted on
	if x.isPeerAlive(ctx, peerAddress) {
		x.logger.Warnf("leader=%s skipping crash recovery for node=%s: the node rejoined the cluster while its relocation set was derived (hint: a transient departure; its actors and grains are still hosted there)", x.String(), peerAddress)
		pruneCachedPort = false

		return
	}

	// surface the best-effort nature of registry-derived recovery on the events
	// stream: records lost with the crashed node's partitions cannot be listed,
	// so subscribers holding an external record of placements can diff against
	// the derived set to detect silent losses. Published even when the set is
	// empty, which on a crash is suspicious rather than benign.
	x.publishRelocationStarted(peerAddress, peerState, true)

	x.dispatchDerivedRebalance(ctx, peerAddress, peerState)

	// The node is confirmed gone: the claims its non-relocatable actors left
	// behind are released once the rebalance is on its way, so a node that
	// owned many of them never delays the recreation of the relocatable ones.
	// The dispatch is a mailbox hand-off, and a relocated parent that recreates
	// a child before the child's claim is released reclaims it at publication
	// (see putActorOnCluster).
	x.releaseStaleClaims(ctx, peerAddress, claims)
}

// releaseStaleClaims removes the registry claims that the non-relocatable
// actors of a crashed node left behind, so their names can be spawned again.
// Each removal is fenced by the incarnation the scan read, so a name that a
// newer incarnation has taken by now is left to its owner. The fan-out is
// bounded like the relocation worker's. A failed removal is logged and
// skipped rather than retried: the rebalance must not wait on it, and the
// next spawn of the name writes over it (see departedClaim).
func (x *actorSystem) releaseStaleClaims(ctx context.Context, peerAddress string, claims []staleClaim) {
	if len(claims) == 0 {
		return
	}

	var released atomic.Int64

	eg := new(errgroup.Group)
	eg.SetLimit(defaultRelocationConcurrency)

	for _, claim := range claims {
		eg.Go(func() error {
			reowned, err := x.cluster.RemoveActor(ctx, claim.qualifiedName, claim.incarnationID)
			if err != nil {
				x.logger.Errorf("leader=%s failed to release the registry claim of actor=%s held by crashed node=%s: %v (hint: the next spawn of the name reclaims it)", x.String(), claim.qualifiedName, peerAddress, err)
				return nil
			}

			if reowned != nil {
				x.logger.Debugf("leader=%s left the registry claim of actor=%s alone: another incarnation at %s took the name", x.String(), claim.qualifiedName, reowned.GetAddress())
				return nil
			}

			released.Add(1)
			return nil
		})
	}

	_ = eg.Wait()

	x.logger.Infof("leader=%s released %d of %d registry claim(s) left by the non-relocatable actors of crashed node=%s", x.String(), released.Load(), len(claims), peerAddress)
}

// isPeerAlive reports whether the node at peerAddress, a peers address in
// the host:port form the membership events carry, is currently a member of the
// cluster. It is the check that keeps a transient departure from being treated
// as a crash. A failed membership read is reported as not a member: recovery
// then proceeds exactly as it did before the check existed, which is the safer
// default while the cluster is churning.
func (x *actorSystem) isPeerAlive(ctx context.Context, peerAddress string) bool {
	member, err := x.cluster.IsMember(ctx, peerAddress)
	if err != nil {
		x.logger.Warnf("leader=%s could not read the cluster members before recovering node=%s: %v (hint: proceeding as if the node is gone)", x.String(), peerAddress, err)
		return false
	}

	return member
}

// awaitRelocationQuiescence blocks until no olric rebalance event has been
// observed for relocationQuiescenceWindow, polling at
// relocationQuiescencePoll and never waiting longer than
// relocationQuiescenceMaxWait before proceeding anyway. It reports false when
// the system is stopping or has stopped, in which case recovery must be
// abandoned. That is checked before every read of the cluster: a stop can
// begin and end between two polls, and the cluster engine of a stopped system
// must not be read.
func (x *actorSystem) awaitRelocationQuiescence(peerAddress string) bool {
	deadline := time.Now().Add(relocationQuiescenceMaxWait)

	for {
		if x.isStoppingOrStopped() {
			return false
		}

		if time.Since(x.cluster.LastRebalanceEvent()) >= relocationQuiescenceWindow {
			return true
		}

		if time.Now().After(deadline) {
			x.logger.Warnf("leader=%s proceeding with crash recovery for node=%s before partition repair went quiet (hint: recovery may be partial; affected items appear in RelocationFailed)", x.String(), peerAddress)
			return true
		}

		pause.For(relocationQuiescencePoll)
	}
}

// dispatchDerivedRebalance hands a derived relocation set to the relocator,
// applying the same gating as the snapshot path.
func (x *actorSystem) dispatchDerivedRebalance(ctx context.Context, peerAddress string, peerState *internalpb.PeerState) {
	if !x.shouldRebalance(peerState) {
		x.logger.Debugf("leader=%s found no node=%s state to rebalance", x.String(), peerAddress)
		return
	}

	if !x.beginRelocation(peerAddress, peerState) {
		x.logger.Debugf("leader=%s found relocation already in flight for node=%s", x.String(), peerAddress)
		return
	}

	rebalance := &internalpb.Rebalance{}
	rebalance.SetPeerState(peerState)
	if err := x.systemGuardian.Tell(ctx, x.relocator, rebalance); err != nil {
		x.logger.Errorf("failed to send rebalance to relocator: %v (hint: check relocator state)", err)
		x.endRelocation(peerAddress)
	}
}

// staleClaim is the registry claim of an actor that was lost with its crashed
// node and is never recreated: its record stays behind and keeps the name
// reserved until it is released. incarnationID fences the release, so a name
// that a newer incarnation has taken by then is left to its owner.
type staleClaim struct {
	qualifiedName string
	incarnationID string
}

// deriveRelocationSetFromRegistry reconstructs a departed node's relocation set
// from the replicated cluster registry when no graceful-shutdown snapshot is
// available (the node crashed). It resolves the departed node's remoting address
// from the peers-address -> remoting-port cache, then scans the registry for
// every actor and grain still hosted on that address.
//
// The returned PeerState mirrors the graceful-shutdown snapshot: Host/PeersPort
// match the NodeLeft event's peers address so relocation bookkeeping stays keyed
// on it, RemotingPort carries the resolved remoting port so the recreate gating
// matches stale registry entries, and only relocatable actors and
// non-relocatable reliable endpoints are included. Ordinary non-relocatable
// actors are lost with the node by design; their registry claims are returned
// separately so the caller releases them once the node is confirmed gone (see
// releaseStaleClaims), and nothing is deleted during the scan. All matching
// grains are included; the relocation worker filters and splits them by their
// own relocation flags.
//
// It returns ok=false when the remoting port cannot be resolved (the node was
// never observed alive by this leader) or the registry scan fails, so the caller
// skips the rebalance rather than acting on an incomplete set. The registry is
// read through ActorsByHost and GrainsByHost, which stream only the records of
// the departed host.
func (x *actorSystem) deriveRelocationSetFromRegistry(ctx context.Context, peerAddress string) (*internalpb.PeerState, []staleClaim, bool) {
	host, peersPortStr, err := net.SplitHostPort(peerAddress)
	if err != nil {
		x.logger.Errorf("node=%s cannot parse departed peer address=%s: %v", x.String(), peerAddress, err)
		return nil, nil, false
	}

	peersPort, err := strconv.Atoi(peersPortStr)
	if err != nil {
		x.logger.Errorf("node=%s cannot parse departed peer port from address=%s: %v", x.String(), peerAddress, err)
		return nil, nil, false
	}

	remotingPort, ok := x.peerRemotingPort(peerAddress)
	if !ok {
		x.logger.Warnf("node=%s has no cached remoting port for departed node=%s (never observed alive); cannot derive its registry records", x.String(), peerAddress)
		return nil, nil, false
	}

	// Bounds-checked conversions keep an out-of-range port from silently
	// truncating into the derived snapshot's wire record.
	peersPort32, err := strconvx.Int2Int32(peersPort)
	if err != nil {
		x.logger.Errorf("node=%s derived an invalid peers port from address=%s: %v", x.String(), peerAddress, err)
		return nil, nil, false
	}

	remotingPort32, err := strconvx.Int2Int32(remotingPort)
	if err != nil {
		x.logger.Errorf("node=%s derived an invalid remoting port for departed node=%s: %v", x.String(), peerAddress, err)
		return nil, nil, false
	}

	// recovery-sized budget: the user-configured read timeout is honored when
	// it exceeds the floor, but a lookup-sized timeout must never abandon the
	// crash-recovery scan (a timed-out scan skips the whole rebalance)
	timeout := max(x.clusterReadTimeout(time.Second), relocationDeriveScanTimeout)

	// Filter to the departed host during the scan so a crash recovery never
	// materializes the whole cluster registry just to keep one node's records;
	// the streaming ActorsByHost/GrainsByHost return only the matching subset.
	registryActors, err := x.cluster.ActorsByHost(ctx, host, remotingPort, timeout)
	if err != nil {
		x.logger.Errorf("node=%s failed to scan cluster actors while deriving relocation set for node=%s: %v", x.String(), peerAddress, err)
		return nil, nil, false
	}

	registryGrains, err := x.cluster.GrainsByHost(ctx, host, remotingPort, timeout)
	if err != nil {
		x.logger.Errorf("node=%s failed to scan cluster grains while deriving relocation set for node=%s: %v", x.String(), peerAddress, err)
		return nil, nil, false
	}

	// nil maps until the first match: most departures own a small fraction of
	// the registry, so the common case allocates nothing here.
	var wireActors map[string]*internalpb.Actor

	var claims []staleClaim

	for _, actor := range registryActors {
		addr, perr := address.Parse(actor.GetAddress())
		if perr != nil {
			continue
		}

		if isSystemName(addr.Name()) {
			continue
		}

		// Only relocatable actors are recovered; the rest are lost with the
		// node by design, but their registry claims must not outlive it. A
		// non-relocatable reliable endpoint still joins the set so the
		// relocation worker withdraws its endpoint and controller records. A
		// singleton is re-arbitrated by the leader on demand, and a record
		// without an incarnation cannot be fenced, so both are left alone.
		if !actor.GetRelocatable() && actor.GetReliableDelivery() == nil {
			if actor.GetSingleton() == nil && actor.GetIncarnationId() != "" {
				claims = append(claims, staleClaim{qualifiedName: addr.QualifiedName(), incarnationID: actor.GetIncarnationId()})
			}

			continue
		}

		if wireActors == nil {
			wireActors = make(map[string]*internalpb.Actor)
		}

		wireActors[addr.Name()] = actor
	}

	var wireGrains map[string]*internalpb.Grain
	for _, grain := range registryGrains {
		if isSystemName(grain.GetGrainId().GetName()) {
			continue
		}

		if wireGrains == nil {
			wireGrains = make(map[string]*internalpb.Grain)
		}

		wireGrains[grain.GetGrainId().GetValue()] = grain
	}

	// An empty set on a crash is suspicious rather than benign: with a cluster
	// replica count of 1 the registry partitions owned by the crashed node are
	// lost with it, so its records may be unrecoverable. Surface it loudly
	// instead of silently skipping the rebalance downstream.
	switch {
	case len(wireActors) == 0 && len(wireGrains) == 0 && len(claims) == 0:
		x.logger.Warnf("leader=%s derived an empty relocation set for crashed node=%s (remoting=%s:%d); its registry records may have been lost with it (raise the cluster replica count above 1 to make crash recovery reliable)",
			x.String(), peerAddress, host, remotingPort)
	case len(wireActors) == 0 && len(wireGrains) == 0:
		x.logger.Infof("leader=%s derived no relocatable records for crashed node=%s (remoting=%s:%d); registry claims of non-relocatable actors to release: %d",
			x.String(), peerAddress, host, remotingPort, len(claims))
	default:
		x.logger.Infof("leader=%s derived relocation set for crashed node=%s (remoting=%s:%d): actors=%d grains=%d, registry claims of non-relocatable actors to release: %d",
			x.String(), peerAddress, host, remotingPort, len(wireActors), len(wireGrains), len(claims))
	}

	peerState := &internalpb.PeerState{}
	peerState.SetHost(host)
	peerState.SetPeersPort(peersPort32)
	peerState.SetRemotingPort(remotingPort32)
	peerState.SetActors(wireActors)
	peerState.SetGrains(wireGrains)
	return peerState, claims, true
}

// publishRelocationStarted emits a RelocationStarted event for a departed node
// whose items are about to be relocated, listing the actor names and grain IDs
// in the relocation set. bestEffort is false for a graceful-shutdown snapshot
// and true for a set reconstructed from the cluster registry after a crash;
// see RelocationStarted for the contract.
func (x *actorSystem) publishRelocationStarted(peerAddress string, peerState *internalpb.PeerState, bestEffort bool) {
	if x.eventsStream == nil {
		return
	}

	actors := make([]string, 0, len(peerState.GetActors()))

	for name := range peerState.GetActors() {
		actors = append(actors, name)
	}

	grains := make([]string, 0, len(peerState.GetGrains()))
	for id := range peerState.GetGrains() {
		grains = append(grains, id)
	}

	x.eventsStream.Publish(eventsTopic, NewRelocationStarted(peerAddress, time.Now().UTC(), actors, grains, bestEffort))
}

// pruneRemoteWatchesForHost cleans up the remote watch registry after a
// cluster node has left. Watcher-side entries (remote actors that were
// watching local pids on the departed host) are dropped silently — the
// watcher is unreachable, no further notification is possible. Watchee-side
// entries (local pids that were watching remote actors on the departed host)
// receive a synthesized Terminated message delivered to the local watcher so
// the application observes the same lifecycle event it would on a clean
// remote shutdown.
//
// The synthesized Terminated carries deathTime — typically the timestamp
// reported by the cluster membership layer when the departure was detected —
// rather than the current wall clock, so watchers using TerminatedAt for
// ordering or auditing see the accurate event time.
//
// The host is matched as the leading portion of nodeAddress up to the first
// colon. This assumes the cluster and remoting layers share the same host
// identifier (typically true since both derive it from the same listen-address
// configuration). When nodeAddress does not parse as host:port it is used
// as-is so misconfigured callers still get a registry sweep.
//
// Several nodes may share a host, so the departed node is told apart by its
// remoting port when the peer cache still knows it; only then are the watches
// of the other nodes on that host left alone. Without the port, every watch on
// the host is dropped.
func (x *actorSystem) pruneRemoteWatchesForNode(ctx context.Context, nodeAddress string, deathTime time.Time) {
	host, _, err := net.SplitHostPort(nodeAddress)
	if err != nil {
		host = nodeAddress
	}

	var entries remoteHostEntries
	if port, ok := x.peerRemotingPort(nodeAddress); ok {
		entries = x.remoteWatches.dropNode(host, port)
	} else {
		entries = x.remoteWatches.dropHost(host)
	}

	x.terminateRemoteWatchees(ctx, entries, deathTime)
}

// pruneRemoteWatchesForHost drops every remote watch touching host and tells
// the local watchers that their remote watchees terminated. It is the sweep
// pruneRemoteWatchesForNode falls back to when the departed node's remoting
// port is unknown.
func (x *actorSystem) pruneRemoteWatchesForHost(ctx context.Context, nodeAddress string, deathTime time.Time) {
	host, _, err := net.SplitHostPort(nodeAddress)
	if err != nil {
		host = nodeAddress
	}

	x.terminateRemoteWatchees(ctx, x.remoteWatches.dropHost(host), deathTime)
}

// terminateRemoteWatchees delivers a synthesized Terminated, stamped with
// deathTime, to the local watcher of every dropped watchee entry.
func (x *actorSystem) terminateRemoteWatchees(ctx context.Context, entries remoteHostEntries, deathTime time.Time) {
	if len(entries.Watchees) == 0 {
		return
	}

	sender := x.deathWatch
	if sender == nil {
		return
	}

	for _, watchee := range entries.Watchees {
		watcher, ok := x.actors.pidOf(watchee.LocalID)
		if !ok {
			continue
		}

		if !watcher.IsRunning() {
			continue
		}

		terminated := &Terminated{
			actorPath:    newPath(watchee.RemoteAddress),
			terminatedAt: deathTime.UTC(),
		}

		if err := sender.Tell(ctx, watcher, terminated); err != nil {
			x.logger.Debugf("node-left: failed to deliver synthesized Terminated for %s to %s: %v",
				watchee.RemoteAddress, watcher.Name(), err)
		}
	}
}

// resyncAfterClusterEvent handles resyncing actors and grains after a cluster event.
//
// The full re-put exists to repair registry entries whose owning partition was
// lost with the departed node. With a single replica (replicaCount <= 1) every
// departure can lose entries, so the repair always runs. With a higher replica
// count olric normally holds backups for every partition and promotes them on
// the membership change, so a single departure survives and re-putting the whole
// local set would be redundant write amplification; the repair is skipped in
// that case.
//
// That skip is only safe while losses stay within olric's tolerance. Olric
// tolerates at most replicaCount-1 simultaneous failures: once that many nodes
// depart within the correlated-departure window (an AZ or rack outage, a rolling
// restart gone wrong), a partition can lose every replica, so registry entries
// for actors that are still alive on survivors would be dropped permanently. To
// stay correct under correlated failures the repair still runs once the number
// of nodes that departed together reaches replicaCount.
func (x *actorSystem) resyncAfterClusterEvent(eventType cluster.EventType, nodeAddress string) {
	replicaCount := uint32(1)
	if x.clusterConfig != nil {
		replicaCount = x.clusterConfig.replicaCount
	}

	if replicaCount > 1 {
		concurrent := x.recordDeparture(nodeAddress)
		if concurrent < int(replicaCount) {
			x.logger.Debugf("node=%s skipping registry resync after event=%s node=%s: replicaCount=%d lets olric re-replicate the departed partitions (%d concurrent departure(s))",
				x.String(), eventType, nodeAddress, replicaCount, concurrent)
			return
		}
		x.logger.Warnf("node=%s running registry resync after event=%s node=%s: %d concurrent departures reached replicaCount=%d, so olric backups may not have survived (hint: repairing registry entries for actors alive on survivors)",
			x.String(), eventType, nodeAddress, concurrent, replicaCount)
	}

	x.logger.Debugf("node=%s resyncing actors after event=%s node=%s", x.String(), eventType, nodeAddress)

	if err := x.resyncActors(); err != nil {
		x.logger.Errorf("node=%s failed to resync actors after event=%s: %v (hint: check cluster connectivity)", x.String(), eventType, err)
	}

	x.logger.Debugf("node=%s resynced actors after event=%s", x.String(), eventType)

	if x.grains.Len() > 0 {
		x.logger.Debugf("node=%s resyncing grains after event=%s node=%s", x.String(), eventType, nodeAddress)

		if err := x.resyncGrains(); err != nil {
			x.logger.Errorf("node=%s failed to resync grains after event=%s: %v (hint: check cluster connectivity)", x.String(), eventType, err)
		}

		x.logger.Debugf("node=%s resynced grains after event=%s", x.String(), eventType)
	}
}

// recordDeparture records nodeAddress as a recent departure and returns how many
// distinct nodes have departed within the correlated-departure window (including
// this one). It is the correlated-failure signal for resyncAfterClusterEvent.
// It tolerates a nil tracker (some test doubles construct the system directly)
// by treating the current departure as the only one.
func (x *actorSystem) recordDeparture(nodeAddress string) int {
	if x.recentDepartures == nil {
		return 1
	}

	x.recentDepartures.Set(nodeAddress, types.Unit{})
	return x.recentDepartures.ActiveLen()
}

// shouldRebalance returns true when the current node can perform the cluster rebalancing
func (x *actorSystem) shouldRebalance(peerState *internalpb.PeerState) bool {
	return peerState != nil &&
		x.InCluster() &&
		!proto.Equal(peerState, new(internalpb.PeerState)) &&
		(len(peerState.GetActors()) != 0 ||
			len(peerState.GetGrains()) != 0)
}

// configPID constructs a PID provided the actor name and the actor kind
// this is a utility function used when spawning actors
func (x *actorSystem) configPID(ctx context.Context, name string, actor Actor, opts ...SpawnOption) (*PID, error) {
	spawnConfig := newSpawnConfig(opts...)
	if err := spawnConfig.Validate(); err != nil {
		return nil, err
	}

	return x.configPIDAt(ctx, x.actorAddress(name), actor, spawnConfig)
}

// configPIDAt constructs a PID at addr, an address this system minted for the
// actor, from the actor kind and a validated spawn config.
func (x *actorSystem) configPIDAt(ctx context.Context, addr *address.Address, actor Actor, spawnConfig *spawnConfig) (*PID, error) {
	// controller companions never relocate on their own: they hold incarnation
	// state and constructor-bound PIDs, so only the endpoint relocates and the
	// spawn transaction rebuilds a fresh controller next to it
	if spawnConfig.reliableCompanion != nil {
		spawnConfig.relocatable = false
	}

	if !spawnConfig.isSystem {
		// you should not create a system-based actor or
		// use the system actor naming convention pattern
		if isSystemName(addr.Name()) {
			return nil, gerrors.ErrReservedName
		}
	}

	// newPID validates the address
	supervisor := spawnConfig.supervisor
	if supervisor == nil {
		supervisor = x.defaultSupervisor
	}

	// nil for the default dispatcher only on a system built by hand in a test
	dispatcher := x.dispatcherNamed(spawnConfig.dispatcher)
	if dispatcher == nil && spawnConfig.dispatcher != "" {
		return nil, gerrors.NewErrDispatcherNotFound(spawnConfig.dispatcher)
	}

	// the settings every actor inherits from the system travel as one value;
	// the options below carry what this spawn config adds
	settings := pidSettings{
		actorSystem:        x,
		initMaxRetries:     x.actorInitMaxRetries,
		initTimeout:        spawnConfig.initTimeout,
		remoting:           x.remoting,
		passivationManager: x.passivator,
		metricProvider:     x.metricProvider,
		supervisor:         supervisor,
		mailbox:            spawnConfig.mailbox,
		dispatcher:         dispatcher,
		relocationDisabled: !spawnConfig.relocatable,
	}

	var pidOpts []pidOption

	// set the actor as a system actor when necessary
	if spawnConfig.isSystem {
		pidOpts = append(pidOpts, asSystemActor())
	}

	// define the actor as singleton when necessary
	if spawnConfig.asSingleton {
		pidOpts = append(pidOpts, asSingleton())
		// this should always be set when the actor is a singleton
		// no need to check for nil because it is always set when the actor is a singleton
		// and it is not possible to spawn a singleton actor without a singleton spec
		pidOpts = append(pidOpts, withSingletonSpec(spawnConfig.singletonSpec))
	}

	// enable stash
	if spawnConfig.enableStash {
		pidOpts = append(pidOpts, withStash())
	}

	// enable reentrancy when configured
	if spawnConfig.reentrancy != nil {
		pidOpts = append(pidOpts, withReentrancy(spawnConfig.reentrancy))
	}

	// set the role
	if spawnConfig.role != nil {
		pidOpts = append(pidOpts, withRole(pointer.Deref(spawnConfig.role, "")))
	}

	// set the dependencies when defined
	if spawnConfig.dependencies != nil {
		for _, dependency := range spawnConfig.dependencies {
			x.registry.Register(dependency)
		}
		pidOpts = append(pidOpts, withDependencies(spawnConfig.dependencies...))
	}

	// set the reliable-delivery endpoint settings when defined
	if spawnConfig.reliableDelivery != nil {
		if err := x.rejectReliablePeerTopology(spawnConfig.reliableDelivery); err != nil {
			return nil, err
		}

		pidOpts = append(pidOpts, withReliableDelivery(spawnConfig.reliableDelivery))
	}

	// retain the durable queue instance for controller creation and recovery
	if spawnConfig.durableQueue != nil {
		pidOpts = append(pidOpts, withDurableQueue(spawnConfig.durableQueue))
	}

	if spawnConfig.durableWorkQueue != nil {
		pidOpts = append(pidOpts, withDurableWorkQueue(spawnConfig.durableWorkQueue))
	}

	// mark the actor as an endpoint-owned reliable-delivery controller when defined
	if spawnConfig.reliableCompanion != nil {
		pidOpts = append(pidOpts, withReliableCompanion(spawnConfig.reliableCompanion))
	}

	strategy := spawnConfig.passivationStrategy
	if strategy == nil {
		// reliable endpoints and their controllers must not passivate: the
		// delivery session dies with the actor
		if spawnConfig.reliableDelivery != nil || spawnConfig.reliableCompanion != nil {
			strategy = passivation.NewLongLivedStrategy()
		} else {
			strategy = x.defaultPassivationStrategy
		}
	}
	settings.passivationStrategy = strategy

	return newPID(ctx, addr, actor, &settings, pidOpts...)
}

// tree returns the actors tree
func (x *actorSystem) tree() *tree {
	return x.actors
}

// getRemoteWatchRegistry returns the remote watch registry.
func (x *actorSystem) getRemoteWatchRegistry() *remoteWatchRegistry {
	return x.remoteWatches
}

// getRemoteWatchTimeout returns the deadline applied to remote
// PID.Watch / PID.UnWatch RPCs.
func (x *actorSystem) getRemoteWatchTimeout() time.Duration {
	return x.remoteWatchTimeout
}

// getInitTimeout returns the actor system's default init timeout
func (x *actorSystem) getInitTimeout() time.Duration {
	return x.actorInitTimeout
}

// getDefaultSupervisor returns the supervisor given to actors spawned without
// one: the one configured with WithDefaultSupervisor, or the built-in default.
func (x *actorSystem) getDefaultSupervisor() *sup.Supervisor {
	return x.defaultSupervisor
}

// getCluster returns the cluster engine
func (x *actorSystem) getCluster() cluster.Cluster {
	x.locker.RLock()
	cluster := x.cluster
	x.locker.RUnlock()
	return cluster
}

// getNodeRoles returns the roles advertised by the local node. It returns nil
// when clustering is disabled or no roles were configured, in which case the
// node is treated as eligible for any role-less relocation target.
func (x *actorSystem) getNodeRoles() []string {
	if x.clusterNode == nil {
		return nil
	}

	return x.clusterNode.Roles
}

// clusterReadTimeout returns the user-configured cluster read timeout, or
// fallback when clustering is not configured or the value is unset.
func (x *actorSystem) clusterReadTimeout(fallback time.Duration) time.Duration {
	if x.clusterConfig != nil && x.clusterConfig.readTimeout > 0 {
		return x.clusterConfig.readTimeout
	}

	return fallback
}

// actorAddress returns the actor address provided the actor name. It mints a
// fresh incarnation identity: use it only when creating the actor, and
// actorReference everywhere else.
func (x *actorSystem) actorAddress(name string) *address.Address {
	return address.New(name, x.name, x.remoteConfig.BindAddr(), x.remoteConfig.BindPort())
}

// actorReference returns the address of the named actor without minting an
// incarnation identity, for lookup keys and references.
func (x *actorSystem) actorReference(name string) *address.Address {
	return address.NewReference(name, x.name, x.remoteConfig.BindAddr(), x.remoteConfig.BindPort())
}

// localActor resolves a lookup name against the local actor tree. The name is
// either an actor's qualified name or a bare child name. The qualified name is
// tried first because it names exactly one actor: a top-level actor by its
// name, a child by parent/child. The bare name comes second so that a child
// still resolves by its own name on this node, and when several children share
// that name the most recently spawned one is returned. An actor that has left
// the tree is not found, so the PID returned with true is never nil.
func (x *actorSystem) localActor(name string) (*PID, bool) {
	if pid, ok := x.actors.pidByQualifiedName(name); ok {
		return pid, true
	}

	return x.actors.pidByName(name)
}

// topLevelActor resolves name to a top-level actor of the local tree only: its
// qualified name must be its own name. Spawn paths use it to find an actor
// already running under the name they create, so neither a child that shares
// the name nor a child whose qualified name is passed as the name can satisfy
// them; an invalid name is then rejected when the actor is configured.
func (x *actorSystem) topLevelActor(name string) (*PID, bool) {
	pid, ok := x.actors.pidByQualifiedName(name)
	if !ok || pid.Name() != name {
		return nil, false
	}

	return pid, true
}

// spawnRootGuardian creates the rootGuardian guardian
func (x *actorSystem) spawnRootGuardian(ctx context.Context) error {
	actorName := reservedName(rootGuardianType)
	x.rootGuardian, _ = x.configPID(ctx, actorName, newRootGuardian(), asSystem(), WithLongLived())
	// rootGuardian is the rootGuardian node of the actors tree
	if err := x.actors.addRootNode(x.rootGuardian); err != nil {
		return err
	}

	x.rootGuardian.firePostStart()
	return nil
}

// spawnSystemGuardian creates the system guardian
func (x *actorSystem) spawnSystemGuardian(ctx context.Context) error {
	actorName := reservedName(systemGuardianType)
	x.systemGuardian, _ = x.configPID(ctx,
		actorName,
		newSystemGuardian(),
		asSystem(),
		WithLongLived(),
		WithSupervisor(sup.NewSupervisor(
			sup.WithStrategy(sup.OneForOneStrategy),
			sup.WithAnyErrorDirective(sup.EscalateDirective),
		)))

	// systemGuardian is a child actor of the rootGuardian actor
	return x.attachSystemActor(x.rootGuardian, x.systemGuardian)
}

// spawnUserGuardian creates the user guardian
func (x *actorSystem) spawnUserGuardian(ctx context.Context) error {
	actorName := reservedName(userGuardianType)
	x.userGuardian, _ = x.configPID(ctx,
		actorName,
		newUserGuardian(),
		asSystem(),
		WithLongLived(),
		WithSupervisor(sup.NewSupervisor(
			sup.WithStrategy(sup.OneForOneStrategy),
			sup.WithAnyErrorDirective(sup.EscalateDirective),
		)))

	// userGuardian is a child actor of the rootGuardian actor
	return x.attachSystemActor(x.rootGuardian, x.userGuardian)
}

// spawnDeathWatch creates the deathWatch actor
func (x *actorSystem) spawnDeathWatch(ctx context.Context) error {
	actorName := reservedName(deathWatchType)
	// define the supervisor strategy to use
	supervisor := sup.NewSupervisor(
		sup.WithStrategy(sup.OneForOneStrategy),
		sup.WithAnyErrorDirective(sup.EscalateDirective),
	)

	// a failed cluster-registry cleanup (clusterCleanupError) is usually a
	// transient hiccup while the cluster digests a membership change, so
	// DeathWatch resumes and keeps processing terminations instead of
	// escalating and stopping an otherwise healthy node (issue #1337). The
	// rule is registered after construction because a catch-all directive
	// passed as an option supersedes every specific rule set alongside it.
	supervisor.SetDirectiveByType(errorType(new(clusterCleanupError)), sup.ResumeDirective)

	x.deathWatch, _ = x.configPID(ctx,
		actorName,
		newDeathWatch(),
		asSystem(),
		WithLongLived(),
		WithSupervisor(supervisor),
	)

	// the deathWatch is a child actor of the system guardian
	return x.attachSystemActor(x.systemGuardian, x.deathWatch)
}

// spawnRelocator creates the actor responsible for re-deploying actors when a node leaves the cluster
func (x *actorSystem) spawnRelocator(ctx context.Context) error {
	if x.clusterEnabled.Load() && x.relocationEnabled.Load() {
		actorName := reservedName(rebalancerType)

		// define the supervisor strategy to use
		supervisor := sup.NewSupervisor(
			sup.WithStrategy(sup.OneForOneStrategy),
			sup.WithDirective(&gerrors.PanicError{}, sup.RestartDirective),
			sup.WithDirective(&runtime.PanicNilError{}, sup.RestartDirective),
			sup.WithDirective(&gerrors.RebalancingError{}, sup.RestartDirective),
			sup.WithDirective(&gerrors.InternalError{}, sup.ResumeDirective),
			sup.WithDirective(&gerrors.SpawnError{}, sup.ResumeDirective),
		)

		x.relocator, _ = x.configPID(ctx,
			actorName,
			newRelocator(x.remoting),
			asSystem(),
			WithLongLived(),
			WithSupervisor(supervisor),
		)
		// the relocator is a child actor of the system guardian
		return x.attachSystemActor(x.systemGuardian, x.relocator)
	}
	return nil
}

// spawnDeadletter creates the deadletter synthetic actor
func (x *actorSystem) spawnDeadletter(ctx context.Context) error {
	actorName := reservedName(deadletterType)
	x.deadletter, _ = x.configPID(ctx,
		actorName,
		newDeadLetter(),
		asSystem(),
		WithLongLived(),
		WithSupervisor(
			sup.NewSupervisor(
				sup.WithStrategy(sup.OneForOneStrategy),
				sup.WithAnyErrorDirective(sup.ResumeDirective),
			),
		),
	)
	// the deadletter is a child actor of the system guardian
	return x.attachSystemActor(x.systemGuardian, x.deadletter)
}

// checkSpawnPreconditions rejects a spawn before the actor is built when its
// name is already registered in the cluster. It is the first line of the name
// uniqueness rule, not the whole of it: two spawns of one name can both pass
// this read, and the registry write in putActorOnCluster, which claims the
// name, then decides between them. actorName is a top-level name, which is
// also the actor's qualified name and registry key.
func (x *actorSystem) checkSpawnPreconditions(ctx context.Context, actorName string) error {
	// here we make sure in cluster mode that the given actor is uniquely created
	if x.clusterEnabled.Load() {
		exists, err := x.cluster.ActorExists(ctx, actorName)
		if err != nil {
			return err
		}

		if exists {
			return gerrors.NewErrActorAlreadyExists(actorName)
		}
	}

	return nil
}

// checkOrdinarySpawnPreconditions is checkSpawnPreconditions for a spawn that
// is not a singleton: a name found taken passes when the node holding it has
// left the cluster (see departedClaim), so a name left behind by a crashed
// owner can be spawned again; the spawn's publication then writes over the
// claim (see putActorOnCluster). Singleton spawns keep the plain check; their
// conflict handler resolves the record itself and a singleton claim is never
// taken over.
func (x *actorSystem) checkOrdinarySpawnPreconditions(ctx context.Context, actorName string) error {
	err := x.checkSpawnPreconditions(ctx, actorName)
	if !errors.Is(err, gerrors.ErrActorAlreadyExists) {
		return err
	}

	// a claim that cannot be resolved keeps the conflict the check already
	// found, so a taken name never fails with a registry error instead
	_, free, cerr := x.departedClaim(ctx, actorName)
	if cerr != nil {
		x.logger.Warnf("node=%s could not resolve the registry claim of actor=%s: %v (hint: the name is reported as taken)", x.String(), actorName, cerr)
		return err
	}

	if !free {
		return err
	}

	return nil
}

// departedClaim reports whether the registry name qualifiedName is free to
// claim on behalf of a spawn that found it taken, and returns the record a
// node that is no longer a cluster member still holds when the name is free
// only by writing over that record. Such a claim is left behind by an owner
// that died without running its shutdown, and the spawn writes its own record
// over it (see cluster.ReplaceActor), fenced by the incarnation the record
// carries, so a name that another incarnation takes in between is left to its
// new owner. Crash recovery on the leader releases such claims too, but only
// once its quiescence gate opens and only when it runs at all, so a spawn that
// meets the claim first never fails on a dead owner. A name that is not found
// is free with no record. A singleton claim is never taken over, the leader
// re-arbitrates singletons on demand. A claim held by this node is taken
// while the local actor under the name is the incarnation the record names;
// otherwise it was left by a stopped incarnation whose record the death watch
// has not removed yet, and it is free with its record like a departed node's
// claim. A claim held by a live member is taken, and so is one whose owner
// cannot be checked because the membership read failed, which keeps the
// conflict the caller would have reported anyway.
func (x *actorSystem) departedClaim(ctx context.Context, qualifiedName string) (*internalpb.Actor, bool, error) {
	existing, err := x.getCluster().GetActor(ctx, qualifiedName)
	if err != nil {
		if errors.Is(err, cluster.ErrActorNotFound) {
			return nil, true, nil
		}

		return nil, false, err
	}

	if existing.GetSingleton() != nil {
		return nil, false, nil
	}

	owner, err := address.Parse(existing.GetAddress())
	if err != nil {
		return nil, false, err
	}

	if owner.Host() == x.Host() && owner.Port() == x.Port() {
		// a stopped actor leaves the tree before its stop returns, so the
		// record is live only while the local actor under the name is the
		// incarnation the record names
		if pid, ok := x.actors.pidByQualifiedName(qualifiedName); ok && pid.incarnationID() == existing.GetIncarnationId() {
			return nil, false, nil
		}

		return existing, true, nil
	}

	alive, err := x.isEndpointAlive(ctx, owner.Host(), owner.Port())
	if err != nil {
		x.logger.Warnf("node=%s could not check the membership of node=%s holding actor=%s: %v (hint: the name is reported as taken)", x.String(), owner.HostPort(), qualifiedName, err)
		return nil, false, nil
	}

	if alive {
		return nil, false, nil
	}

	return existing, true, nil
}

// cleanupCluster cleans up the cluster
func (x *actorSystem) cleanupCluster(ctx context.Context, pids []*PID) error {
	eg, ctx := errgroup.WithContext(ctx)

	// Remove the records these actors own from the cluster; a record that
	// another incarnation owns by now is the live one and stays
	for _, pid := range pids {
		eg.Go(func() error {
			actorName := pid.getAddress().QualifiedName()
			reowned, err := x.cluster.RemoveActor(ctx, actorName, pid.incarnationID())
			if err != nil {
				x.logger.Errorf("failed to remove actor=%s from cluster: %v (hint: check cluster connectivity)", actorName, err)
				return err
			}

			if reowned != nil {
				x.logger.Debugf("actor=%s record is owned by another incarnation, left in cluster", actorName)
			} else {
				x.logger.Debugf("actor=%s removed from cluster", actorName)
			}

			// A reliable endpoint's controller companion carries a reserved
			// name, so it is absent from pids and the per-actor death watch
			// removal is disabled while the system stops. Withdraw its record
			// here or it outlives the node in the registry. The companion name
			// embeds the endpoint's incarnation, so no other activation can own
			// the record and the removal needs no fence.
			if pid.reliableDelivery() != nil {
				companionName := reliableCompanionName(pid.reliableDelivery().role(), pid.incarnationID())
				if _, err := x.cluster.RemoveActor(ctx, companionName, cluster.AnyIncarnation); err != nil {
					x.logger.Errorf("failed to remove reliable controller=%s of endpoint=%s from cluster: %v (hint: check cluster connectivity)", companionName, actorName, err)
					return err
				}

				x.logger.Debugf("reliable controller=%s removed from cluster", companionName)
			}

			return nil
		})
	}

	// Release all grains from the cluster registry if any, only while their
	// records still name this node
	if x.grains.Len() > 0 {
		node := address.FormatHostPort(x.Host(), x.Port())
		for _, grain := range x.grains.Values() {
			eg.Go(func() error {
				if _, err := x.cluster.ReleaseGrain(ctx, grain.identity.String(), node); err != nil {
					x.logger.Errorf("failed to release grain=%s from the cluster registry: %v (hint: check cluster connectivity)", grain.identity.String(), err)
					return err
				}
				x.logger.Debugf("grain=%s released from the cluster registry", grain.identity.String())
				return nil
			})
		}
	}

	return eg.Wait()
}

// getSetDeadlettersCount gets and sets the deadletter count
func (x *actorSystem) getSetDeadlettersCount(ctx context.Context) {
	var (
		to      = x.getDeadletter()
		from    = x.getSystemGuardian()
		message = new(commands.DeadlettersCountRequest)
	)
	if to.IsRunning() {
		// ask the deadletter actor for the count
		// using the system-wide ask timeout
		// note: no need to check for error because this call is internal
		reply, _ := from.Ask(ctx, to, message, x.askTimeout)
		// Be defensive: if the actor is shutting down or a call was timed out and a late
		// response got dropped, reply can be nil or an unexpected type.
		if deadlettersCount, ok := reply.(*commands.DeadlettersCountResponse); ok && deadlettersCount != nil {
			x.deadlettersCounter.Store(uint64(deadlettersCount.TotalCount))
		}
	}
}

// shutdownCluster takes this node out of the cluster: it hands the peer state
// to its peers, withdraws the registry records of the given actors and of the
// node's grains, leaves membership and closes the cluster store. Every step
// runs whatever the previous ones returned, and the node's cluster state is
// cleared in all cases, so a failed step is reported without leaving the
// stopped node marked as clustered.
//
// The withdrawal of the registry records is best effort and never fails the
// shutdown, here for the actors and in grainPID.deactivate for the grains. The registry is spread over the cluster nodes, so the removal of a
// record fails when the node that holds it is gone or is stopping at the same
// time, which is what happens when several nodes, or the whole cluster, stop
// together. A record that stays behind names a node that is about to leave
// membership, and the cluster is built to live with such a record, as it has
// to after a crash: a lookup hides it (see getActorRecord), a spawn of the
// name writes over it (see departedClaim), and so does the recreation of a
// relocated actor (see putActorOnCluster).
func (x *actorSystem) shutdownCluster(ctx context.Context, actors []*PID, peerState *internalpb.PeerState) error {
	if x.clusterEnabled.Load() {
		var err error

		if x.cluster != nil {
			// Persist peer state to all cluster peers before leaving membership.
			// This ensures state is available for relocation when NodeLeft event
			// is processed. Errors are returned but we proceed with shutdown to
			// ensure resources are freed (chain uses WithRunAll).
			if err = chain.
				New(chain.WithRunAll(), chain.WithContext(ctx)).
				AddContextRunnerIf(peerState != nil, func(cctx context.Context) error { return x.persistPeerStateToPeers(cctx, peerState) }).
				AddContextRunner(func(cctx context.Context) error {
					if cleanupErr := x.cleanupCluster(cctx, actors); cleanupErr != nil {
						x.logger.Warnf("node=%s left registry records behind: %v (hint: they name a node that is leaving, so lookups skip them and the next spawn of a name replaces its record)", x.PeersAddress(), cleanupErr)
					}

					return nil
				}).
				AddContextRunner(func(cctx context.Context) error { return x.cluster.Stop(cctx) }).
				AddContextRunnerIf(x.clusterStore != nil, func(_ context.Context) error { return x.clusterStore.Close() }).
				Run(); err != nil {
				x.logger.Errorf("failed to shutdown cleanly: %v (hint: check actor PostStop)", err)
			}
		}

		x.clusterEnabled.Store(false)
		x.pubsubEnabled.Store(false)

		// drop any in-flight relocation jobs; their workers are stopped with
		// the actor tree and the cluster store is already closed
		x.relocationJobsLocker.Lock()
		x.relocationJobs = make(map[string]*internalpb.PeerState)
		x.relocationJobsLocker.Unlock()

		x.peerRemotingPorts.Reset()
		x.relocatingEndpoints.Reset()
		x.recentDepartures.Reset()

		return err
	}
	return nil
}

func (x *actorSystem) shutdownRemoting(ctx context.Context) error {
	if x.remotingEnabled.Load() {
		if x.remoting != nil {
			x.remoting.Close()
		}

		// Close the fan-out queue after the coalescer has finished its final
		// flushes so late errors still get a chance to be recorded. The drain
		// goroutine itself is best-effort: the dead-letter actor may already
		// be stopped by this point (its Shutdown runs earlier in the
		// coordinated sequence), in which case deadLetterRemoteMessage bails
		// out cleanly.
		x.stopCoalescedFailureDrain()

		if x.remoteServer != nil {
			timeout, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()

			// Extract deadline from context as duration
			deadline, _ := timeout.Deadline()
			shutdownTimeout := time.Until(deadline)

			if err := x.stopRemoteServer(shutdownTimeout); err != nil {
				x.logger.Errorf("failed to shutdown remote server: %v (hint: check remoting bind port, connections)", err)
				return err
			}
			x.remotingEnabled.Store(false)
			x.remoteServer = nil
		}
	}
	return nil
}

// runShutdownHooks executes all registered shutdown hooks in the CoordinatedShutdown instance.
// nolint: gocyclo
func (x *actorSystem) runShutdownHooks(ctx context.Context) (err error) {
	hooks := x.shutdownHooks
	if len(hooks) == 0 {
		// No hooks to run, return nil
		return nil
	}

	var errs []error
	// add some recovery mechanism to handle panics
	defer func() {
		if r := recover(); r != nil {
			switch v, ok := r.(error); {
			case ok:
				var pe *gerrors.PanicError
				if errors.As(v, &pe) {
					err = pe
					return
				}

				// this is a normal error just wrap it with some stack trace
				// for rich logging purpose
				pc, fn, line, _ := runtime.Caller(2)
				err = gerrors.NewPanicError(
					fmt.Errorf("%w at %s[%s:%d]", v, runtime.FuncForPC(pc).Name(), fn, line),
				)

			default:
				// we have no idea what panic it is. Enrich it with some stack trace for rich
				// logging purpose
				pc, fn, line, _ := runtime.Caller(2)
				err = gerrors.NewPanicError(
					fmt.Errorf("%#v at %s[%s:%d]", r, runtime.FuncForPC(pc).Name(), fn, line),
				)
			}
		}
	}()

	for _, hook := range hooks {
		if hook == nil {
			continue
		}
		err := hook.Execute(ctx, x)
		if err == nil {
			continue
		}

		recovery := hook.Recovery()
		if recovery == nil {
			// If no recovery strategy is defined, we treat it as a failure.
			return err
		}

		switch recovery.Strategy() {
		case ShouldFail:
			return err
		case ShouldRetryAndFail:
			if retryErr := runWithRetry(ctx, hook, x, recovery); retryErr != nil {
				return retryErr
			}
		case ShouldSkip:
			errs = append(errs, err)
		case ShouldRetryAndSkip:
			if retryErr := runWithRetry(ctx, hook, x, recovery); retryErr != nil {
				errs = append(errs, retryErr)
			}
		}
	}
	if len(errs) > 0 {
		return multierr.Combine(errs...)
	}
	return nil
}

// evictionLoop runs the system wide eviction until stop is closed. stop is
// the signal of the run that started the loop, so a loop of a stopped run
// never picks up the signal of the next one.
func (x *actorSystem) evictionLoop(stop <-chan types.Unit) {
	x.logger.Info("start the system wide eviction loop")
	x.logger.Debugf("system eviction policy=%s", x.evictionStrategy.String())
	var clock *ticker.Ticker
	tickerStopSig := make(chan types.Unit, 1)
	clock = ticker.New(x.evictionInterval)
	clock.Start()

	go func() {
		for {
			select {
			case <-clock.Ticks:
				x.runEviction()
			case <-stop:
				tickerStopSig <- types.Unit{}
				return
			}
		}
	}()

	<-tickerStopSig
	clock.Stop()
	x.logger.Info("system wide eviction loop stopped")
}

// runEviction returns the eviction function based on the eviction strategy
func (x *actorSystem) runEviction() {
	ctx := context.Background()
	var actors []*PID
	switch x.evictionStrategy.Policy() {
	case LRU:
		actors = x.getLRUActors(x.evictionStrategy.Limit(), x.evictionStrategy.Percentage())
	case LFU:
		actors = x.getLFUActors(x.evictionStrategy.Limit(), x.evictionStrategy.Percentage())
	case MRU:
		actors = x.getMRUActors(x.evictionStrategy.Limit(), x.evictionStrategy.Percentage())
	default:
	}

	for _, actor := range actors {
		if err := actor.Shutdown(ctx); err != nil {
			x.logger.Errorf("failed to shutdown actor=%s: %v (hint: check PostStop)", actor.Name(), err)
		}
	}
}

// getLRUActors identifies and returns the least recently used actors.
// The LRU algorithm is triggered when the number of items reaches or exceeds the threshold.
// It sorts items primarily by LatestActivityTime (ascending) and then by ProcessedCount (ascending)
// to determine the least recently used.
// percentageToReturn: The percentage of items to return (e.g., 20 for 20%).
func (x *actorSystem) getLRUActors(threshold uint64, percentageToReturn int) []*PID {
	total := x.NumActors()
	if total <= threshold {
		return nil
	}

	actors := x.localActors()
	evictions := make([]*PID, len(actors))
	copy(evictions, actors)

	sort.Slice(evictions, func(i, j int) bool {
		if evictions[i].LatestActivityTime().Unix() != evictions[j].LatestActivityTime().Unix() {
			return evictions[i].LatestActivityTime().Unix() < evictions[j].LatestActivityTime().Unix()
		}

		return evictions[i].ProcessedCount() < evictions[j].ProcessedCount()
	})

	evictionCount := computeEvictionCount(total, threshold, len(evictions), percentageToReturn)
	return evictions[:evictionCount]
}

// getLFUActors identifies and returns the least frequently used actors
// The LFU algorithm is triggered when the number of items reaches or exceeds the threshold.
// It sorts actors primarily by ProcessedCount (ascending) and then by LatestActivityTime (ascending)
// to determine the least frequently used.
// percentageToReturn: The percentage of items to return (e.g., 20 for 20%).
func (x *actorSystem) getLFUActors(threshold uint64, percentageToReturn int) []*PID {
	total := x.NumActors()
	if total <= threshold {
		return nil
	}

	actors := x.localActors()
	evictions := make([]*PID, len(actors))
	copy(evictions, actors)

	sort.Slice(evictions, func(i, j int) bool {
		if evictions[i].ProcessedCount() != evictions[j].ProcessedCount() {
			return evictions[i].ProcessedCount() < evictions[j].ProcessedCount()
		}

		return evictions[i].LatestActivityTime().Unix() < evictions[j].LatestActivityTime().Unix()
	})

	evictionCount := computeEvictionCount(total, threshold, len(evictions), percentageToReturn)
	return evictions[:evictionCount]
}

// getMRUActors identifies and returns the most recently used actors.
// The MRU algorithm is triggered when the number of actors reaches or exceeds the threshold.
// It sorts items primarily by LatestActivityTime (descending) and then by ProcessedCount (descending)
// to determine the most recently used.
// percentageToReturn: The percentage of actors to return (e.g., 20 for 20%)
func (x *actorSystem) getMRUActors(threshold uint64, percentageToReturn int) []*PID {
	total := x.NumActors()
	if total <= threshold {
		return nil
	}

	actors := x.localActors()
	evictions := make([]*PID, len(actors))
	copy(evictions, actors)

	sort.Slice(evictions, func(i, j int) bool {
		if evictions[i].LatestActivityTime().Unix() != evictions[j].LatestActivityTime().Unix() {
			return evictions[i].LatestActivityTime().Unix() > evictions[j].LatestActivityTime().Unix()
		}

		return evictions[i].ProcessedCount() > evictions[j].ProcessedCount()
	})

	evictionCount := computeEvictionCount(total, threshold, len(evictions), percentageToReturn)
	return evictions[:evictionCount]
}

// passivationManager returns the passivation manager
func (x *actorSystem) passivationManager() *passivationManager {
	x.locker.RLock()
	passivator := x.passivator
	x.locker.RUnlock()
	return passivator
}

// dispatcherNamed returns the worker pool called name: the default pool for
// the empty name, the pool declared with WithDispatcherPool otherwise, and nil
// when no pool of that name was declared. The dispatchers are created in
// NewActorSystem and started in Start; callers must not assume one is running
// outside of that lifecycle window.
func (x *actorSystem) dispatcherNamed(name string) *dispatcher {
	if name == "" {
		return x.dispatcher
	}

	return x.dispatchers[name]
}

// startDispatchers starts the default pool and every named pool. A stopped
// dispatcher cannot run again: signalStop closed its ready queue and its
// supervision consumer for good, and workers of the previous run may still be
// finishing their last turn on it. A Start that follows a Stop or a failed
// Start therefore gets fresh pools of the same sizes.
func (x *actorSystem) startDispatchers() {
	x.dispatcher = x.dispatcher.renewed()
	x.dispatcher.start()

	// a fresh map, published with one write, as the default dispatcher is: a
	// spawn that reads the map while a restart replaces it must never see a
	// map being written
	renewed := make(map[string]*dispatcher, len(x.dispatchers))
	for name, pool := range x.dispatchers {
		pool = pool.renewed()
		renewed[name] = pool
		pool.start()
	}

	x.dispatchers = renewed
}

// stopDispatchers signals the default pool and every named pool to stop,
// without waiting for their workers: see signalStop.
func (x *actorSystem) stopDispatchers() {
	x.dispatcher.signalStop()
	for _, pool := range x.dispatchers {
		pool.signalStop()
	}
}

// registerMetrics registers the OTel callbacks reporting system-level and
// per-actor metrics. A single callback observes every actor in the tree, so
// registrations stay constant regardless of the actor population.
//
// The instruments are created here, in the order their callbacks are
// registered, so a meter that refuses an instrument fails the start with the
// first refusal rather than partway through a registration.
func (x *actorSystem) registerMetrics() error {
	if x.metricProvider == nil || x.metricProvider.Meter() == nil {
		return nil
	}

	meter := x.metricProvider.Meter()

	systemMetrics, err := metric.NewActorSystemMetric(meter)
	if err != nil {
		return err
	}

	if x.relocationMetric, err = metric.NewRelocationMetric(meter); err != nil {
		return err
	}

	if err := x.registerSystemMetricsCallback(meter, systemMetrics); err != nil {
		return err
	}

	actorMetrics, err := metric.NewActorMetric(meter)
	if err != nil {
		return err
	}

	if err := x.registerActorMetricsCallback(meter, actorMetrics); err != nil {
		return err
	}

	schedulerMetrics, err := metric.NewSchedulerMetric(meter)
	if err != nil {
		return err
	}

	if err := x.registerSchedulerMetricsCallback(meter, schedulerMetrics); err != nil {
		return err
	}

	if !x.clusterEnabled.Load() {
		return nil
	}

	clusterMetrics, err := metric.NewClusterMetric(meter)
	if err != nil {
		return err
	}

	return x.registerClusterMetricsCallback(meter, clusterMetrics)
}

// registerSystemMetricsCallback registers the callback reporting the
// system-level instruments. Their attribute set names the actor system and
// nothing else, so it is built once here rather than per scrape.
func (x *actorSystem) registerSystemMetricsCallback(meter otelmetric.Meter, metrics *metric.ActorSystemMetric) error {
	observeOptions := []otelmetric.ObserveOption{
		otelmetric.WithAttributes(attribute.String("actor.system", x.Name())),
	}

	registration, err := meter.RegisterCallback(func(ctx context.Context, observer otelmetric.Observer) error {
		return x.observeSystemMetrics(ctx, observer, metrics, observeOptions)
	}, metrics.PIDsCount(),
		metrics.Uptime(),
		metrics.PeersCount(),
		metrics.DeadlettersCount(),
		metrics.SpawnedCount(),
		metrics.StoppedCount(),
		metrics.PassivatedCount(),
		metrics.GrainsCount(),
	)

	return x.keepMetricRegistration(registration, err)
}

// observeSystemMetrics reports the state of the actor system as a whole for one
// scrape: its live actor count, its live grain count, its uptime, the size of
// its cluster, its dead-letter total, and the lifecycle totals of every actor
// kind it has seen.
func (x *actorSystem) observeSystemMetrics(ctx context.Context, observer otelmetric.Observer, metrics *metric.ActorSystemMetric, options []otelmetric.ObserveOption) error {
	peersCount, err := x.observedPeersCount(ctx)
	if err != nil {
		return err
	}

	// the dead-letter total is refreshed by the per-actor callback's single
	// request to the deadletter actor (see deadletterSnapshot) and by
	// ActorSystem.Metric, so a scrape reads it without a request of its own
	observer.ObserveInt64(metrics.PIDsCount(), int64(x.actorsCounter.Load()), options...)
	observer.ObserveInt64(metrics.GrainsCount(), int64(x.grains.Len()), options...)
	observer.ObserveInt64(metrics.Uptime(), x.Uptime(), options...)
	observer.ObserveInt64(metrics.PeersCount(), peersCount, options...)
	observer.ObserveInt64(metrics.DeadlettersCount(), int64(x.deadlettersCounter.Load()), options...)

	x.observeActorKindLifecycles(observer, metrics)
	return nil
}

// observedPeersCount returns the number of cluster members for this scrape, or
// zero for a system running outside a cluster. A membership lookup that fails
// fails the whole scrape: reporting a fabricated zero would read as a cluster
// that lost every peer.
func (x *actorSystem) observedPeersCount(ctx context.Context) (int64, error) {
	if !x.clusterEnabled.Load() || x.cluster == nil {
		return 0, nil
	}

	peers, err := x.cluster.Members(ctx)
	if err != nil {
		return 0, err
	}

	return int64(len(peers)), nil
}

// observeActorKindLifecycles reports the spawn, stop and passivation totals
// once per actor kind, using the attribute set cached with the kind's counters.
func (x *actorSystem) observeActorKindLifecycles(observer otelmetric.Observer, metrics *metric.ActorSystemMetric) {
	x.actorKinds.Range(func(_ string, counters *actorKindMetrics) {
		observer.ObserveInt64(metrics.SpawnedCount(), counters.spawned.Load(), counters.observeOptions...)
		observer.ObserveInt64(metrics.StoppedCount(), counters.stopped.Load(), counters.observeOptions...)
		observer.ObserveInt64(metrics.PassivatedCount(), counters.passivated.Load(), counters.observeOptions...)
	})
}

// registerSchedulerMetricsCallback registers the callback reporting the
// scheduler instruments. The observations are plain loads of the scheduler's
// counters, which the scheduling API calls maintain on their success paths.
func (x *actorSystem) registerSchedulerMetricsCallback(meter otelmetric.Meter, metrics *metric.SchedulerMetric) error {
	observeOptions := []otelmetric.ObserveOption{
		otelmetric.WithAttributes(attribute.String("actor.system", x.Name())),
	}

	registration, err := meter.RegisterCallback(func(_ context.Context, observer otelmetric.Observer) error {
		observer.ObserveInt64(metrics.ScheduledCount(), x.scheduler.scheduledCount.Load(), observeOptions...)
		observer.ObserveInt64(metrics.CancelledCount(), x.scheduler.cancelledCount.Load(), observeOptions...)
		return nil
	}, metrics.ScheduledCount(), metrics.CancelledCount())

	return x.keepMetricRegistration(registration, err)
}

// registerClusterMetricsCallback registers the callback reporting the cluster
// membership instruments. The observations are plain loads of the counters the
// cluster events loop maintains, so a scrape never touches the cluster engine.
func (x *actorSystem) registerClusterMetricsCallback(meter otelmetric.Meter, metrics *metric.ClusterMetric) error {
	observeOptions := []otelmetric.ObserveOption{
		otelmetric.WithAttributes(attribute.String("actor.system", x.Name())),
	}

	registration, err := meter.RegisterCallback(func(_ context.Context, observer otelmetric.Observer) error {
		observer.ObserveInt64(metrics.MembersJoinedCount(), int64(x.membersJoinedCount.Load()), observeOptions...)
		observer.ObserveInt64(metrics.MembersLeftCount(), int64(x.membersLeftCount.Load()), observeOptions...)
		return nil
	}, metrics.MembersJoinedCount(), metrics.MembersLeftCount())

	return x.keepMetricRegistration(registration, err)
}

// registerActorMetricsCallback registers the single callback that reports every
// per-actor instrument, in whichever cardinality mode the system was built with.
func (x *actorSystem) registerActorMetricsCallback(meter otelmetric.Meter, metrics *metric.ActorMetric) error {
	registration, err := meter.RegisterCallback(func(ctx context.Context, observer otelmetric.Observer) error {
		deadletterCounts := x.deadletterSnapshot(ctx)

		// the low cardinality mode collapses the live population into one
		// observation per actor kind, so it takes over the per-actor pass
		// entirely.
		if x.metricLowCardinality {
			x.observeActorKinds(observer, metrics, deadletterCounts)
			return nil
		}

		x.observeEachActor(observer, metrics, deadletterCounts)
		return nil
	}, metrics.ChildrenCount(),
		metrics.StashSize(),
		metrics.RestartCount(),
		metrics.ProcessedCount(),
		metrics.LastReceivedDuration(),
		metrics.Uptime(),
		metrics.DeadlettersCount(),
		metrics.FailureCount(),
		metrics.ReinstateCount(),
		metrics.UnhandledCount(),
		metrics.MailboxSize(),
	)

	return x.keepMetricRegistration(registration, err)
}

// keepMetricRegistration records a callback registration so that shutdown can
// unregister it. It passes the registration error through, so a registering
// method can return it directly.
func (x *actorSystem) keepMetricRegistration(registration otelmetric.Registration, err error) error {
	if err != nil || registration == nil {
		return err
	}

	x.locker.Lock()
	x.metricRegistrations = append(x.metricRegistrations, registration)
	x.locker.Unlock()
	return nil
}

// unregisterMetrics removes the callbacks this Start registered with the
// meter, so a stopped system is observed no more and a later Start registers
// them once. Errors are logged: the meter is shared with the application and
// an unregistration that fails leaves nothing for the system to do.
func (x *actorSystem) unregisterMetrics() {
	x.locker.Lock()
	registrations := x.metricRegistrations
	x.metricRegistrations = nil
	x.locker.Unlock()

	for _, registration := range registrations {
		if err := registration.Unregister(); err != nil {
			x.logger.Warnf("failed to unregister a metrics callback: %v", err)
		}
	}
}

// deadletterSnapshot asks the deadletter actor once per scrape for a snapshot of
// the per-address, per-message-type counts, indexed by receiver address.
//
// Asking it per running actor would flood a single mailbox with one request per
// actor per collection. A lookup on a nil map yields no entries, so a failed ask
// degrades to reporting zero deadletters for that scrape.
func (x *actorSystem) deadletterSnapshot(ctx context.Context) map[string][]commands.DeadletterCount {
	deadletter := x.getDeadletter()
	if deadletter == nil || !deadletter.IsRunning() {
		return nil
	}

	resp, err := x.getSystemGuardian().Ask(ctx, deadletter, &commands.DeadlettersSnapshotRequest{}, x.askTimeout)
	if err != nil {
		return nil
	}

	snapshot, ok := resp.(*commands.DeadlettersSnapshotResponse)
	if !ok || snapshot == nil {
		return nil
	}

	// the same request carries the total every receiver included, which the
	// system-level callback reports
	x.deadlettersCounter.Store(uint64(snapshot.TotalCount))

	counts := make(map[string][]commands.DeadletterCount, len(snapshot.Counts))
	for _, entry := range snapshot.Counts {
		counts[entry.Address] = append(counts[entry.Address], entry)
	}

	return counts
}

// observeEachActor reports the per-actor instruments once per actor, which is
// the default mode: one time series per live actor, identified by the attribute
// set cached on the PID at spawn.
func (x *actorSystem) observeEachActor(observer otelmetric.Observer, metrics *metric.ActorMetric, deadletterCounts map[string][]commands.DeadletterCount) {
	for _, pid := range x.actors.pidList() {
		if pid.observeOptions() == nil {
			continue
		}

		// actor.mailbox.size is reported before the live-only gate below: a
		// suspended or mid-restart actor whose backlog keeps growing is exactly
		// the saturation this metric exists to expose, and the gate would hide
		// it. System actors stay out of it, mirroring their exclusion from the
		// per-kind mode.
		if !pid.isStateSet(systemState) {
			observer.ObserveInt64(metrics.MailboxSize(), pid.observedMailboxSize(), pid.observeOptions()...)
		}

		if !pid.IsRunning() {
			continue
		}

		// snapshot once: a restart's reset() can zero the count between reads.
		// Skipping until PostStart is processed keeps a mid-restart scrape from
		// reporting processed.count as -1
		processed := int64(pid.ProcessedCount())
		if processed < 1 {
			continue
		}

		observer.ObserveInt64(metrics.ChildrenCount(), int64(pid.ChildrenCount()), pid.observeOptions()...)
		observer.ObserveInt64(metrics.StashSize(), int64(pid.StashSize()), pid.observeOptions()...)
		observer.ObserveInt64(metrics.RestartCount(), int64(pid.RestartCount()), pid.observeOptions()...)
		observer.ObserveInt64(metrics.ProcessedCount(), processed-1, pid.observeOptions()...)
		observer.ObserveInt64(metrics.LastReceivedDuration(), pid.LatestProcessedDuration().Milliseconds(), pid.observeOptions()...)
		observer.ObserveInt64(metrics.Uptime(), pid.Uptime(), pid.observeOptions()...)
		observer.ObserveInt64(metrics.FailureCount(), int64(pid.failureCount.Load()), pid.observeOptions()...)
		observer.ObserveInt64(metrics.ReinstateCount(), int64(pid.reinstateCount.Load()), pid.observeOptions()...)
		observer.ObserveInt64(metrics.UnhandledCount(), pid.unhandledCount.Load(), pid.observeOptions()...)
		observeDeadletters(observer, metrics.DeadlettersCount(), pid, deadletterCounts[pid.address.String()])
	}
}

// actorKindAggregate accumulates the per-actor instrument values of a single
// actor kind for the span of one scrape. It exists only in the low cardinality
// mode, where every live actor of a kind collapses into one observation per
// instrument.
type actorKindAggregate struct {
	// the counters below are plain sums over the live actors of the kind.
	children   int64
	stashed    int64
	restarts   int64
	processed  int64
	failures   int64
	reinstates int64
	unhandled  int64
	// uptime holds the age of the oldest live actor of the kind. The time
	// gauges cannot be summed, and a kind is as old as its longest running
	// member.
	uptime int64
	// lastReceived holds the shortest time since any actor of the kind
	// processed a message, which is what answers whether the kind is still
	// active.
	lastReceived int64
	// deadletters counts the messages the kind dropped, per message type. It
	// stays nil for a kind that dropped nothing, which is reported as a single
	// zero without the message.type attribute.
	deadletters map[string]int64
	// mailboxSize sums the backlog of every actor of the kind, including the
	// suspended and mid-restart ones the other instruments skip. A growing
	// backlog behind a suspended actor is the saturation the metric exists to
	// expose, so it is reported whatever the actor's lifecycle state.
	mailboxSize int64
	// live records whether any actor of the kind passed the full per-actor gate:
	// running and past its PostStart. A kind whose actors are all suspended
	// reports actor.mailbox.size alone, and the max and min reductions below
	// stay unseeded until the first such actor arrives.
	live bool
}

// accumulate folds one live actor into its kind's aggregate, applying the
// reduction each instrument calls for. The processed count is passed in rather
// than read again because the caller already snapshotted it to gate on it, and
// a restart could zero it between two reads.
func (a *actorKindAggregate) accumulate(pid *PID, processed int64, deadletters []commands.DeadletterCount) {
	if !a.live {
		// the max and min reductions are seeded from the first live actor of
		// the kind, so they start from a real reading instead of from zero,
		// which no min could ever fall below.
		a.live = true
		a.uptime = pid.Uptime()
		a.lastReceived = pid.LatestProcessedDuration().Milliseconds()
	}

	a.children += int64(pid.ChildrenCount())
	a.stashed += int64(pid.StashSize())
	a.restarts += int64(pid.RestartCount())
	a.processed += processed - 1
	a.failures += int64(pid.failureCount.Load())
	a.reinstates += int64(pid.reinstateCount.Load())
	a.unhandled += pid.unhandledCount.Load()
	a.uptime = max(a.uptime, pid.Uptime())
	a.lastReceived = min(a.lastReceived, pid.LatestProcessedDuration().Milliseconds())

	if len(deadletters) > 0 && a.deadletters == nil {
		a.deadletters = make(map[string]int64, len(deadletters))
	}

	for _, entry := range deadletters {
		a.deadletters[entry.MessageType] += entry.Count
	}
}

// observeActorKinds reports the per-actor instruments once per actor kind,
// which is what the low cardinality mode buys in exchange for the per-actor
// series.
//
// The tree is walked once, folding every live actor into its kind's aggregate
// under the same gate the per-actor mode applies: running, and past its
// PostStart. Only actor.mailbox.size relaxes that gate, so a kind whose actors
// are all suspended still reports the backlog piling up behind them. Each kind
// is then observed with the attribute set already cached alongside its lifecycle
// counters, so the scrape builds attributes for no kind it has not already seen.
// The aggregates are scratch and live for one scrape.
func (x *actorSystem) observeActorKinds(observer otelmetric.Observer, metrics *metric.ActorMetric, deadletterCounts map[string][]commands.DeadletterCount) {
	aggregates := make(map[string]*actorKindAggregate)

	for _, pid := range x.actors.pidList() {
		if !pid.metricsEnabled {
			continue
		}

		// System actors are left out of the per-kind series: aggregating the
		// runtime's own machinery tells an operator nothing, and registering
		// their kinds through actorKindMetricsOf below would make the lifecycle
		// callback emit zero-valued series for kinds the lifecycle counters
		// deliberately exclude.
		if pid.isStateSet(systemState) {
			continue
		}

		aggregate, ok := aggregates[pid.metricKind()]
		if !ok {
			aggregate = &actorKindAggregate{}
			aggregates[pid.metricKind()] = aggregate
		}

		// the backlog counts whatever the actor's lifecycle state, which is what
		// keeps a suspended actor's growing mailbox visible.
		aggregate.mailboxSize += pid.observedMailboxSize()

		if !pid.IsRunning() {
			continue
		}

		// snapshot once: a restart's reset() can zero the count between
		// reads. Skipping until PostStart is processed keeps a mid-restart
		// scrape from reporting processed.count as -1
		processed := int64(pid.ProcessedCount())
		if processed < 1 {
			continue
		}

		aggregate.accumulate(pid, processed, deadletterCounts[pid.address.String()])
	}

	for kind, aggregate := range aggregates {
		options := x.actorKindMetricsOf(kind).observeOptions

		observer.ObserveInt64(metrics.MailboxSize(), aggregate.mailboxSize, options...)

		// a kind with no actor past the full gate reports its backlog and
		// nothing else, exactly as a suspended actor does in the default mode.
		if !aggregate.live {
			continue
		}

		observer.ObserveInt64(metrics.ChildrenCount(), aggregate.children, options...)
		observer.ObserveInt64(metrics.StashSize(), aggregate.stashed, options...)
		observer.ObserveInt64(metrics.RestartCount(), aggregate.restarts, options...)
		observer.ObserveInt64(metrics.ProcessedCount(), aggregate.processed, options...)
		observer.ObserveInt64(metrics.LastReceivedDuration(), aggregate.lastReceived, options...)
		observer.ObserveInt64(metrics.Uptime(), aggregate.uptime, options...)
		observer.ObserveInt64(metrics.FailureCount(), aggregate.failures, options...)
		observer.ObserveInt64(metrics.ReinstateCount(), aggregate.reinstates, options...)
		observer.ObserveInt64(metrics.UnhandledCount(), aggregate.unhandled, options...)
		observeKindDeadletters(observer, metrics.DeadlettersCount(), options, aggregate.deadletters)
	}
}

// observeKindDeadletters reports actor.deadletters.count for a single actor
// kind, mirroring the per-actor contract one level up.
//
// Every message type the kind dropped gets its own observation, identified by
// the kind's cached attribute set plus a message.type attribute. A kind that has
// dropped nothing reports a single zero without the message.type attribute,
// which keeps every live kind present in the series.
func observeKindDeadletters(observer otelmetric.Observer, instrument otelmetric.Int64ObservableCounter, kindOptions []otelmetric.ObserveOption, counts map[string]int64) {
	if len(counts) == 0 {
		observer.ObserveInt64(instrument, 0, kindOptions...)
		return
	}

	// the kind's cached options are reused for every entry; only the trailing
	// message.type attribute changes, so the scrape builds one slice per kind
	// instead of one per message type.
	options := make([]otelmetric.ObserveOption, len(kindOptions)+1)
	copy(options, kindOptions)

	for messageType, count := range counts {
		options[len(options)-1] = otelmetric.WithAttributes(attribute.String("message.type", messageType))
		observer.ObserveInt64(instrument, count, options...)
	}
}

// observeDeadletters reports actor.deadletters.count for a single actor.
//
// Every message type the actor dropped gets its own observation, identified by
// the actor's cached attribute set plus a message.type attribute, so an
// operator reading the number also sees which messages produced it. An actor
// that has dropped nothing reports a single zero without the message.type
// attribute, which keeps every live actor present in the series.
func observeDeadletters(observer otelmetric.Observer, instrument otelmetric.Int64ObservableCounter, pid *PID, entries []commands.DeadletterCount) {
	if len(entries) == 0 {
		observer.ObserveInt64(instrument, 0, pid.observeOptions()...)
		return
	}

	// the actor's cached options are reused for every entry; only the trailing
	// message.type attribute changes, so the scrape builds one slice per actor
	// instead of one per message type.
	options := make([]otelmetric.ObserveOption, len(pid.observeOptions())+1)
	copy(options, pid.observeOptions())

	for _, entry := range entries {
		options[len(options)-1] = otelmetric.WithAttributes(attribute.String("message.type", entry.MessageType))
		observer.ObserveInt64(instrument, entry.Count, options...)
	}
}

// recordRelocationMetrics records the outcome of a single departed node's
// relocation: the wall-clock duration plus how many actors and grains were
// relocated versus failed. It is a no-op when OpenTelemetry metrics are not
// enabled, so the relocation worker can call it unconditionally.
func (x *actorSystem) recordRelocationMetrics(ctx context.Context, departed string, duration time.Duration, relocated, failed int) {
	if x.relocationMetric == nil {
		return
	}

	attrs := otelmetric.WithAttributes(
		attribute.String("actor.system", x.Name()),
		attribute.String("relocation.node", departed),
	)

	// An aborted relocation carries no meaningful wall-clock duration (nothing
	// ran); recording its zero would skew the histogram toward instant
	// rebalances, so only genuine durations are sampled.
	if duration > 0 {
		x.relocationMetric.Duration().Record(ctx, duration.Milliseconds(), attrs)
	}

	x.relocationMetric.Relocated().Add(ctx, int64(relocated), attrs)
	x.relocationMetric.Failed().Add(ctx, int64(failed), attrs)
}

// reportAbortedRelocation performs the shared accounting for a relocation that
// cannot run to completion: the leader could not enumerate peers, the worker
// failed to spawn, or the worker died abnormally. It applies the same rule as
// the normal per-item path so the same outage produces the same failure count
// regardless of where it aborts:
//
//   - every relocatable actor is a failure (none were recreated);
//   - relocation-disabled grains are lost with the node by design and are
//     never reported;
//   - eager grains are failures (none were reactivated);
//   - lazy grains have their stale directory entry released locally so the next
//     TellGrain/AskGrain re-activates them on a survivor; only a lazy grain
//     whose release fails is a failure, because its entry still points at the
//     dead node until a message or an activation for the grain meets the dead
//     owner and releases it.
//
// It publishes the RelocationFailed event and records the relocation metrics.
// Deleting the peer-state snapshot and releasing the relocation job stay with
// the caller, since those steps differ between the abort sites.
func (x *actorSystem) reportAbortedRelocation(ctx context.Context, pid *PID, peersAddress string, peerState *internalpb.PeerState, elapsed time.Duration, cause error) {
	departedNode := address.FormatHostPort(peerState.GetHost(), int(peerState.GetRemotingPort()))

	// The abort runs precisely when the cluster is already unhealthy (peers
	// unreachable or the worker dead), and it executes inside the relocator's
	// message handler, so the directory cleanup is bounded and fanned out
	// rather than issued as unbounded sequential round trips: a grain whose
	// release cannot complete within the budget is reported as failed instead
	// of stalling the relocator's mailbox.
	rctx, cancel := context.WithTimeout(ctx, abortedRelocationCleanupTimeout)
	defer cancel()

	var mu sync.Mutex
	failedGrains := make(map[string]*internalpb.Grain)

	eg := new(errgroup.Group)
	eg.SetLimit(defaultRelocationConcurrency)

	for id, grain := range peerState.GetGrains() {
		// an eager grain is reported as failed, since it was to be recreated
		// and was not; a relocation-disabled grain is never recreated, so its
		// entry is released like a lazy grain's whatever its eager flag says
		if grain.GetEagerRelocation() && !grain.GetDisableRelocation() {
			failedGrains[id] = grain
			continue
		}

		eg.Go(func() error {
			if err := x.releaseGrainForLazyRelocation(rctx, grain, departedNode); err != nil {
				x.logger.Errorf("node=%s failed to release lazy grain=%s directory entry on aborted relocation: %v (hint: grain may be unreachable until re-registered; check cluster quorum)", x.String(), grain.GetGrainId().GetValue(), err)

				mu.Lock()
				failedGrains[id] = grain
				mu.Unlock()
			}
			return nil
		})
	}

	_ = eg.Wait()

	publishRelocationFailed(pid, peersAddress, peerState.GetActors(), failedGrains, cause)
	x.recordRelocationMetrics(ctx, peersAddress, elapsed, 0, len(peerState.GetActors())+len(failedGrains))
}

// recordRelocationHandoff records that a name-based send was buffered and
// retried while its target was being relocated onto a surviving node. It is a
// no-op when OpenTelemetry metrics are not enabled, so the send path can call
// it unconditionally.
func (x *actorSystem) recordRelocationHandoff(ctx context.Context) {
	if x.relocationMetric == nil {
		return
	}

	x.relocationMetric.Buffered().Add(ctx, 1, otelmetric.WithAttributes(
		attribute.String("actor.system", x.Name()),
	))
}

// preShutdown builds the peer state snapshot for cluster persistence.
// This snapshot includes all actors and grains currently active on this node.
// The actual persistence to remote peers happens later in shutdownCluster
// to ensure proper ordering: persist state before leaving membership.
func (x *actorSystem) preShutdown() (*internalpb.PeerState, error) {
	if !x.relocationEnabled.Load() {
		x.logger.Debugf("relocation disabled; skipping peer state build node=%s", x.PeersAddress())
		return nil, nil
	}

	if !x.clusterEnabled.Load() || x.cluster == nil {
		x.logger.Debugf("node=%s not in cluster; skipping peer state build", x.PeersAddress())
		return nil, nil
	}

	actors := x.localActors()
	grains := x.grains.Values()

	wireActors := make(map[string]*internalpb.Actor, len(actors))
	for _, actor := range actors {
		if !actor.IsRelocatable() {
			continue // actor is not relocatable, skip it
		}

		// localActors walks the actor tree, and a stopped actor stays in the
		// tree until DeathWatch processes its Terminated message. That removal
		// is asynchronous, so an actor the user shut down just before Stop, or
		// one whose shutdown is still in progress, can still be listed here.
		// Relocating it would resurrect an actor that was deliberately stopped
		// on another node, so only actors that are still alive are snapshotted.
		if !actor.isStateSet(runningState) || actor.isStateSet(stoppingState) {
			continue
		}

		wireActor, err := actor.toSerialize()
		if err != nil {
			return nil, err
		}
		wireActors[actor.ID()] = wireActor
	}

	wireGrains := make(map[string]*internalpb.Grain, len(grains))
	for _, grain := range grains {
		wireGrain, err := grain.toWireGrain()
		if err != nil {
			return nil, err
		}
		wireGrains[grain.getIdentity().String()] = wireGrain
	}

	peerState := &internalpb.PeerState{}
	peerState.SetHost(x.Host())
	peerState.SetPeersPort(int32(x.clusterNode.PeersPort)) // nolint
	peerState.SetRemotingPort(int32(x.Port()))             // nolint
	peerState.SetActors(wireActors)
	peerState.SetGrains(wireGrains)

	return peerState, nil
}

// persistPeerStateToPeers hands the peer state to cluster peers via RPC.
// This is called during shutdown before leaving membership to ensure state
// is available for relocation.
//
// The peers are tried oldest first, defaultReplicationFactor at a time (see
// replicatePeerState). The oldest peers are the most likely to be or become
// the leader, so the first group is normally the only one contacted. The next
// group is only tried when every peer of the group before it is leaving the
// cluster itself (see isPeerLeaving): a peer that is leaving cannot take the
// state, and a younger peer that keeps running can.
//
// It returns nil once a group took the state, and also when every listed peer
// is leaving: no node is left to take the state, the same outcome as a node
// with no peers. It returns the error of the first group that failed for
// another reason.
func (x *actorSystem) persistPeerStateToPeers(ctx context.Context, peerState *internalpb.PeerState) error {
	if peerState == nil {
		return nil
	}

	peers, err := x.selectOldestPeers(ctx, math.MaxInt)
	if err != nil {
		x.logger.Errorf("node=%s failed to get cluster peers: %v (hint: check cluster connectivity)", x.PeersAddress(), err)
		return err
	}

	if len(peers) == 0 {
		x.logger.Debugf("node=%s found no cluster peers to persist state", x.PeersAddress())
		return nil
	}

	for start := 0; start < len(peers); start += defaultReplicationFactor {
		group := peers[start:min(start+defaultReplicationFactor, len(peers))]

		leaving, err := x.replicatePeerState(ctx, group, peerState)
		if !leaving {
			return err
		}
	}

	// Every listed peer is leaving the cluster: membership still lists them,
	// but no node is left to relocate this node's actors and grains
	x.logger.Warnf("node=%s did not replicate its state: all %d listed peers are leaving the cluster", x.PeersAddress(), len(peers))

	return nil
}

// replicatePeerState sends the peer state to the given peers in parallel and
// reports how the group answered.
//
// It implements quorum-based replication with early termination:
//   - Returns successfully once quorum (majority) acknowledges
//   - Cancels remaining RPCs after quorum to avoid unnecessary waiting
//   - Accepts partial success if at least one peer receives the state
//
// leaving is true, and the error nil, when every peer of the group answered
// that it is leaving the cluster (see isPeerLeaving): none of them took the
// state and none of them failed, so the caller may try other peers. Otherwise
// leaving is false and the error tells whether the state was handed over.
func (x *actorSystem) replicatePeerState(ctx context.Context, peers []*cluster.Peer, peerState *internalpb.PeerState) (leaving bool, err error) {
	peerAddr := x.PeersAddress()
	totalPeers := len(peers)
	x.logger.Debugf("node=%s replicating state to peers=%d", peerAddr, totalPeers)

	// Create a cancellable context for early termination after quorum
	rpcCtx, cancelRPCs := context.WithCancel(ctx)
	defer cancelRPCs()

	// Channel to collect results from all goroutines
	// Each goroutine sends exactly one result (nil for success, error for failure)
	results := make(chan error, totalPeers)

	// Launch parallel RPCs to all selected peers
	for _, peer := range peers {
		go func() {
			err := x.remoting.PersistPeerState(rpcCtx, peer.Host, peer.RemotingPort, peerState)

			switch {
			case err == nil:
				x.logger.Debugf("node=%s persisted peer state to peer=%s:%d", peerAddr, peer.Host, peer.RemotingPort)
			case isPeerLeaving(err):
				x.logger.Debugf("node=%s skipped peer=%s:%d for its peer state: the peer is leaving the cluster", peerAddr, peer.Host, peer.RemotingPort)
			default:
				x.logger.Errorf("node=%s failed to persist peer state to peer=%s:%d: %v (hint: check peer reachability)", peerAddr, peer.Host, peer.RemotingPort, err)
			}

			results <- err
		}()
	}

	// Collect results with early termination on quorum
	var (
		successCount int
		leavingCount int
		lastErr      error
	)

	for range totalPeers {
		select {
		case err := <-results:
			switch {
			case err == nil:
				successCount++
				if successCount >= defaultReplicationQuorum {
					// Quorum reached - cancel remaining RPCs and return success
					cancelRPCs()
					x.logger.Debugf("node=%s replication quorum reached peers=%d/%d", peerAddr, successCount, totalPeers)
					return false, nil
				}
			case isPeerLeaving(err):
				// A peer that is leaving cannot take the state, but it did
				// not fail either: it is counted apart from the failures
				leavingCount++
			case !errors.Is(err, context.Canceled):
				// Don't count context cancellation as a real failure
				lastErr = err
			}
		case <-ctx.Done():
			// Parent context cancelled (e.g., shutdown timeout)
			x.logger.Warnf("node=%s replication interrupted: %v (successes=%d/%d)", peerAddr, ctx.Err(), successCount, totalPeers)
			if successCount > 0 {
				return false, nil // Partial success is acceptable
			}
			return false, fmt.Errorf("replication interrupted: %w", ctx.Err())
		}
	}

	// All RPCs completed without reaching quorum
	if successCount > 0 {
		x.logger.Warnf("node=%s partial replication: peers=%d/%d acknowledged", peerAddr, successCount, totalPeers)
		return false, nil // Partial success is acceptable
	}

	if leavingCount == totalPeers {
		return true, nil
	}

	// Complete failure
	if lastErr != nil {
		return false, fmt.Errorf("failed to replicate state to any peer: %w", lastErr)
	}

	return false, fmt.Errorf("failed to replicate state to any peer")
}

// isPeerLeaving reports whether err shows that a peer is leaving the cluster
// itself, or has already left it. A stopping node turns clustering off and
// then remoting, and answers on the connections it already has open until its
// remoting server shuts down, so it refuses a peer state with
// ErrClusterDisabled or ErrRemotingDisabled. Its remoting server then closes
// those connections, so a peer state sent on one of them as it closes ends
// with the connection loss (EOF, a reset, or a closed duplex session), and a
// new connection to it is refused: a node that is running always listens on
// its remoting port and keeps its peers' connections open, so a refused or
// closed connection means the peer is gone. Such a peer is not a node the
// state could have been handed to, which sets it apart from a peer that failed
// to store the state. A peer that does not answer in time is not counted as
// leaving: it may be a running node behind a network fault.
func isPeerLeaving(err error) bool {
	return errors.Is(err, gerrors.ErrRemotingDisabled) ||
		errors.Is(err, gerrors.ErrClusterDisabled) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, inet.ErrDuplexClosed)
}

// selectOldestPeers returns up to k peers sorted by age (oldest first).
//
// This function is used during graceful shutdown to select peers for state
// replication. The oldest peers are chosen because:
//
//   - Leadership in this cluster is determined by node age (oldest = coordinator)
//   - The oldest peers are most likely to remain as leader or become leader
//     after the current node leaves
//   - Replicating to the oldest peers ensures the state is available to
//     whichever node becomes leader after topology changes
//
// Parameters:
//   - ctx: Context for the cluster membership query
//   - k: Maximum number of peers to return (typically 3 for quorum-based replication)
//
// Returns:
//   - Up to k peers sorted by CreatedAt ascending (oldest first)
//   - nil slice if no peers exist (single-node cluster)
//   - All available peers if fewer than k exist
//   - Error if cluster membership query fails
//
// Complexity: O(n log n) where n is the cluster size, which is negligible
// for typical cluster sizes (< 100 nodes).
func (x *actorSystem) selectOldestPeers(ctx context.Context, k int) ([]*cluster.Peer, error) {
	peers, err := x.cluster.Peers(ctx)
	if err != nil {
		return nil, err
	}

	n := len(peers)

	// Edge case: No peers (single node cluster)
	if n == 0 {
		x.logger.Debug("no peers available, skipping state replication")
		return nil, nil
	}

	// Edge case: Fewer peers than k
	if n < k {
		x.logger.Debugf("only %d peers available, replicating to all", n)
		// Still sort for consistency
		sort.Slice(peers, func(i, j int) bool {
			return peers[i].CreatedAt < peers[j].CreatedAt
		})
		return peers, nil
	}

	// Normal case: k or more peers
	sort.Slice(peers, func(i, j int) bool {
		return peers[i].CreatedAt < peers[j].CreatedAt
	})

	return peers[:k], nil
}

func computeEvictionCount(total, threshold uint64, totalEvictions, percentageToReturn int) int {
	requiredToEvict := int(total - threshold)
	percentageBasedEvict := (totalEvictions * percentageToReturn) / 100
	toReturn := maxInt(requiredToEvict, percentageBasedEvict)

	// Ensure at least 1 item is returned if there are actors over the threshold
	// and the percentage is non-zero, but the calculation resulted in 0.
	if toReturn == 0 && requiredToEvict > 0 && percentageToReturn > 0 {
		toReturn = 1
	}

	// Ensure toReturn does not exceed the total number of actors available
	if toReturn > totalEvictions {
		toReturn = totalEvictions
	}
	return toReturn
}

func runWithRetry(ctx context.Context, hook ShutdownHook, sys *actorSystem, recovery *ShutdownHookRecovery) error {
	retries, delay := recovery.Retry()
	retrier := retry.NewRetrier(retries, delay, delay)
	return retrier.RunContext(ctx, func(ctx context.Context) error {
		return hook.Execute(ctx, sys)
	})
}

// getServer creates an instance of http server
// maxInt returns the maximum of two integers. Helper for calculation.
func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// reservedName returns the reserved actor's name
func reservedName(nameType nameType) string {
	return reservedNames[nameType]
}
