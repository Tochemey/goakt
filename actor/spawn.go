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
	"math/rand/v2"
	"net"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	"github.com/tochemey/goakt/v4/datacenter"
	gerrors "github.com/tochemey/goakt/v4/errors"
	"github.com/tochemey/goakt/v4/extension"
	"github.com/tochemey/goakt/v4/internal/address"
	"github.com/tochemey/goakt/v4/internal/cluster"
	"github.com/tochemey/goakt/v4/internal/codec"
	"github.com/tochemey/goakt/v4/internal/internalpb"
	"github.com/tochemey/goakt/v4/internal/pointer"
	"github.com/tochemey/goakt/v4/internal/retry"
	"github.com/tochemey/goakt/v4/internal/strconvx"
	"github.com/tochemey/goakt/v4/internal/types"
	"github.com/tochemey/goakt/v4/remote"
	"github.com/tochemey/goakt/v4/supervisor"
)

// Spawn creates and starts a new actor in the local actor system.
//
// The actor will be registered under the given `name`, allowing other actors
// or components to send messages to it using the returned *PID. Without a
// cluster, if a running actor already holds the name in the local system, that
// actor is returned and no new actor is created. If the actor holding the name
// is not running, because it is suspended, stopping or restarting,
// ErrActorAlreadyExists is returned. In cluster mode a name identifies one actor
// across the cluster and the registry is checked first, so spawning a name that
// is taken returns ErrActorAlreadyExists, even when the actor holding it runs on
// this node: use ActorOf to get it.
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
// Once the actor system is shutting down, no actor is created on this node and
// ErrActorSystemNotStarted is returned.
//
// Parameters:
//   - ctx: A context used to control cancellation and timeouts during the spawn process.
//   - name: A unique identifier for the actor within the local actor system. It starts with a letter or a
//     digit, followed by letters, digits, '-', '_' or '.'. Leading and trailing spaces are accepted and kept as
//     part of the name, so "orders " and "orders" are two names: trim names that come from input.
//   - actor: An instance implementing the Actor interface, representing the behavior and lifecycle of the actor.
//   - opts: Optional SpawnOptions to customize the actor's behavior (e.g., dependency, mailbox, supervisor strategy).
//
// Returns:
//   - *PID: A pointer to the Process ID of the spawned actor, used for message passing.
//   - error: An error if the actor could not be spawned (e.g., name conflict, invalid configuration).
//
// Example:
//
//	pid, err := system.Spawn(ctx, "user-service", NewUserActor())
//	if err != nil {
//	    log.Fatalf("Failed to spawn actor: %v", err)
//	}
//
// Note: For cluster placement strategies (e.g., Random, LeastLoad), use SpawnOn instead.
func (x *actorSystem) Spawn(ctx context.Context, name string, actor Actor, opts ...SpawnOption) (*PID, error) {
	if !x.Running() {
		return nil, gerrors.ErrActorSystemNotStarted
	}

	// first we need to create the spawn configuration
	config := newSpawnConfig(opts...)
	if err := config.Validate(); err != nil {
		return nil, err
	}

	if config.host != nil || config.port != nil {
		// check whether remoting is enabled
		if !x.remotingEnabled.Load() {
			return nil, gerrors.ErrRemotingDisabled
		}

		// remote placement of a reliable endpoint requires cluster resolution
		// and excludes an explicit peer address: reject instead of spawning
		// an endpoint that never connects or silently dropping the setting
		if err := config.rejectReliableRemotePlacement(x.clusterEnabled.Load()); err != nil {
			return nil, err
		}

		// we are spawning the actor on a remote node
		addr, err := x.remoting.RemoteSpawn(ctx, *config.host, *config.port, &remote.SpawnRequest{
			Name:                name,
			Kind:                types.Name(actor),
			Relocatable:         config.relocatable,
			PassivationStrategy: config.passivationStrategy,
			Dependencies:        config.dependencies,
			EnableStashing:      config.enableStash,
			Reentrancy:          config.reentrancy,
			Supervisor:          config.supervisor,
			Role:                config.role,
			InitTimeout:         pointer.Deref(config.initTimeout, 0),
			ReliableDelivery:    config.reliableDelivery.toRemoteSpec(),
			Dispatcher:          config.dispatcher,
		})
		if err != nil {
			return nil, err
		}

		address, err := address.Parse(pointer.Deref(addr, ""))
		if err != nil {
			return nil, fmt.Errorf("failed to parse address: %w", err)
		}

		return newRemotePID(address, x.remoting), nil
	}

	// the address is minted once: its string keys the activation and, when
	// this call is the one that spawns, the PID carries it
	addr := x.actorAddress(name)
	return x.runSpawnActivation(ctx, addr.String(), func() (*PID, error) {
		// check some preconditions
		if err := x.checkOrdinarySpawnPreconditions(ctx, name); err != nil {
			return nil, err
		}

		// only a top-level actor: a child that shares the name is not this actor
		if holder, exist := x.topLevelActor(name); exist {
			return nameResolver(holder, name)
		}

		pid, err := x.configPIDAt(ctx, addr, actor, config)
		if err != nil {
			return nil, err
		}

		// add the given actor to the tree, supervise it and publish it to the cluster
		return x.completeSpawn(ctx, x.getUserGuardian(), pid)
	})
}

// SpawnNamedFromFunc creates and starts an actor whose behavior is defined by the given receive function,
// registering it under the provided name. This is a lightweight alternative to implementing the [Actor]
// interface when only message handling logic is required.
//
// The receiveFunc is invoked for every message the actor receives. Optional lifecycle hooks and a custom
// mailbox can be supplied through opts:
//   - [WithPreStart] runs a hook before the actor starts processing messages.
//   - [WithPostStop] runs a hook after the actor has stopped.
//   - [WithFuncMailbox] overrides the default mailbox.
//
// The name must be unique within the actor system. Without a cluster, if an actor with the same name
// already exists and is running, that actor is returned and no new actor is created. If it is not running,
// because it is suspended, stopping or restarting, ErrActorAlreadyExists is returned. In cluster mode a
// taken name always returns ErrActorAlreadyExists, even when the actor holding it runs on this node.
//
// The created actor is not relocatable: when running in a cluster it will not be redeployed to another node
// if its host node leaves the cluster.
//
// It returns the [PID] of the spawned actor, or an error if the actor system is not running, the
// preconditions fail, or the actor cannot be initialized.
func (x *actorSystem) SpawnNamedFromFunc(ctx context.Context, name string, receiveFunc ReceiveFunc, opts ...FuncOption) (*PID, error) {
	if !x.Running() {
		return nil, gerrors.ErrActorSystemNotStarted
	}

	config := newFuncConfig(opts...)
	actor := newFuncActor(name, receiveFunc, config)

	return x.runSpawnActivation(ctx, x.actorReference(name).String(), func() (*PID, error) {
		// check some preconditions
		if err := x.checkOrdinarySpawnPreconditions(ctx, name); err != nil {
			return nil, err
		}

		// only a top-level actor: a child that shares the name is not this actor
		if holder, exist := x.topLevelActor(name); exist {
			return nameResolver(holder, name)
		}

		pid, err := x.configPID(ctx, name, actor, WithMailbox(config.mailbox), WithRelocationDisabled())
		if err != nil {
			return nil, err
		}

		return x.completeSpawn(ctx, x.userGuardian, pid)
	})
}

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
//     RoundRobin, Random, Local, LeastLoad, HashBased. Placement uses cluster.Members and thus stays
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
// ⚠️ Note: WithMailbox applies only when the actor is placed on this node. A mailbox is a Go value
// and does not travel: an actor placed on another node, or re-created there by relocation, runs on
// the default mailbox.
func (x *actorSystem) SpawnOn(ctx context.Context, name string, actor Actor, opts ...SpawnOption) (*PID, error) {
	if !x.Running() {
		return nil, gerrors.ErrActorSystemNotStarted
	}

	config := newSpawnConfig(opts...)

	// a cross-datacenter reliable endpoint could never resolve its controller
	// pair: the peer endpoint and the cluster registry live in the local
	// cluster, so reject instead of spawning an endpoint that can never flow
	if config.reliableDelivery != nil && config.dataCenter != nil {
		return nil, errors.New("reliable delivery endpoints cannot be placed on another data center")
	}

	// here we are sending the message to a datacenter
	if config.dataCenter != nil {
		return x.spawnOnDatacenter(ctx, name, actor, config)
	}

	// check some preconditions
	if err := x.checkOrdinarySpawnPreconditions(ctx, name); err != nil {
		return nil, err
	}

	if !x.InCluster() {
		return x.Spawn(ctx, name, actor, opts...)
	}

	// cluster placement resolves through the registry, which an explicit peer
	// address excludes; the placement wire never carries the address, so
	// reject instead of silently dropping it on a remote node
	if err := config.rejectReliableRemotePlacement(x.clusterEnabled.Load()); err != nil {
		return nil, err
	}

	peers, err := x.cluster.Members(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch cluster nodes: %w", err)
	}

	if len(peers) == 0 {
		return x.Spawn(ctx, name, actor, opts...)
	}

	peers, err = x.filterPeersByRole(peers, config.role)
	if err != nil {
		return nil, err
	}

	peer, err := x.selectPlacementPeer(ctx, name, peers, config)
	if err != nil {
		return nil, err
	}

	// spawn the actor on the local node
	if peer == nil {
		return x.Spawn(ctx, name, actor, opts...)
	}

	request := &remote.SpawnRequest{
		Name:                name,
		Kind:                types.Name(actor),
		Singleton:           nil,
		Relocatable:         config.relocatable,
		PassivationStrategy: config.passivationStrategy,
		Dependencies:        config.dependencies,
		EnableStashing:      config.enableStash,
		Reentrancy:          config.reentrancy,
		Supervisor:          config.supervisor,
		Role:                config.role,
		InitTimeout:         pointer.Deref(config.initTimeout, 0),
		ReliableDelivery:    config.reliableDelivery.toRemoteSpec(),
		Dispatcher:          config.dispatcher,
	}

	addr, err := x.remoting.RemoteSpawn(ctx, peer.Host, peer.RemotingPort, request)
	if err != nil {
		return nil, err
	}

	address, err := address.Parse(pointer.Deref(addr, ""))
	if err != nil {
		return nil, fmt.Errorf("failed to parse address: %w", err)
	}

	return newRemotePID(address, x.remoting), nil
}

// SpawnFromFunc creates and starts an actor whose behavior is defined by the given receive function,
// generating a unique name automatically. This is a lightweight alternative to implementing the [Actor]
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
// It returns the [PID] of the spawned actor, or an error if the actor system is not running, the preconditions fail, or the
// actor cannot be initialized.
func (x *actorSystem) SpawnFromFunc(ctx context.Context, receiveFunc ReceiveFunc, opts ...FuncOption) (*PID, error) {
	return x.SpawnNamedFromFunc(ctx, uuid.NewString(), receiveFunc, opts...)
}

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
func (x *actorSystem) SpawnRouter(ctx context.Context, name string, poolSize int, routeesKind Actor, opts ...RouterOption) (*PID, error) {
	router := newRouter(poolSize, routeesKind, x.logger, opts...)
	return x.Spawn(ctx, name, router,
		WithRelocationDisabled(),
		WithLongLived(),
		asSystem(),
		WithSupervisor(
			supervisor.NewSupervisor(supervisor.WithAnyErrorDirective(supervisor.ResumeDirective)),
		))
}

// SpawnSingleton creates (or ensures the existence of) a cluster-wide singleton actor.
//
// A singleton actor exists at most once in the cluster for a given name. Actor names are the
// cluster-wide identity, so spawning a singleton reserves its name in the cluster registry like
// any other actor. Several singletons of the same kind can coexist under different names. When
// WithSingletonRole is used, the role acts as a placement filter only; it is not part of the
// singleton's identity.
//
// Preconditions:
//   - The actor system must be running (ErrActorSystemNotStarted).
//   - Clustering must be enabled (ErrClusterDisabled).
//
// Placement:
//   - Without a role: the singleton is hosted on the cluster coordinator (leader). If the caller
//     is not the leader, it delegates by issuing a RemoteSpawn to the leader.
//   - With a role: the singleton is hosted on the oldest member that advertises the role. If the
//     caller is not the chosen host, it delegates by issuing a RemoteSpawn to that member.
//
// Idempotency and collisions:
//   - If the requested name is already bound to the same singleton (same kind/role and marked as singleton
//     in cluster metadata), the call succeeds and returns the existing singleton's PID. This makes
//     concurrent callers more resilient under cluster state propagation delays.
//   - Otherwise, if the requested name is already taken, SpawnSingleton returns ErrActorAlreadyExists.
//
// Retries:
// When spawn retries are configured, transient conditions (e.g. quorum errors, leader/engine
// unavailability, temporary lack of eligible role members, or Connect Unavailable/DeadlineExceeded)
// are retried until the retry budget is exhausted or the context is done.
//
// Registry visibility:
// SpawnSingleton only returns once the singleton's registry record is written
// to the cluster store: a successful call means the singleton is immediately
// resolvable by name and reachable from any node. When the registry write
// fails, the actor is stopped, so a failed spawn leaves nothing behind.
//
// Operational guidance:
// SpawnSingleton is safe to call from any cluster member; it will resolve the correct host and
// delegate as needed. For operational simplicity, you may still prefer invoking it from a single
// control-plane location to reduce contention and make failure modes easier to reason about.
//
// Errors:
//   - ErrActorSystemNotStarted, ErrClusterDisabled when the system is not ready.
//   - ErrActorAlreadyExists when the requested name is already used by another actor.
//   - ErrWriteQuorum, ErrReadQuorum, ErrClusterQuorum when a quorum-related failure occurs.
//   - Other errors are returned as-is (e.g., no eligible members for a role, remoting failures).
func (x *actorSystem) SpawnSingleton(ctx context.Context, name string, actor Actor, opts ...ClusterSingletonOption) (*PID, error) {
	if !x.Running() {
		return nil, gerrors.ErrActorSystemNotStarted
	}

	if !x.InCluster() {
		return nil, gerrors.ErrClusterDisabled
	}

	cl := x.getCluster()
	cfg := newClusterSingletonConfig(opts...)
	role := strings.TrimSpace(pointer.Deref(cfg.Role(), ""))
	retries, err := strconvx.Int2Int32(cfg.numberOfRetries)
	if err != nil {
		return nil, err
	}

	return x.retrySpawnSingleton(ctx, cfg, types.Name(actor), role, name, func(ctx context.Context) (*PID, error) {
		if role != "" {
			return x.spawnSingletonWithRole(ctx, cl, name, actor, role, cfg.spawnTimeout, cfg.waitInterval, retries, cfg.supervisor)
		}

		// Resolve the cluster coordinator and spawn locally if it's us; otherwise delegate via RemoteSpawn.
		return x.spawnSingletonOnLeader(ctx, cl, name, actor, cfg.spawnTimeout, cfg.waitInterval, retries, cfg.supervisor)
	})
}

// retrySpawnSingleton runs spawnFn with retries according to cfg.
//
// SpawnSingleton always builds a non-nil cfg via newClusterSingletonConfig, so cfg is assumed non-nil.
// This helper exists to keep the SpawnSingleton happy-path readable and to centralize retry semantics.
func (x *actorSystem) retrySpawnSingleton(ctx context.Context, cfg *clusterSingletonConfig, kind, role, actorName string, spawnFn func(context.Context) (*PID, error)) (*PID, error) {
	retryCtx := ctx
	if cfg.spawnTimeout > 0 {
		var cancel context.CancelFunc
		retryCtx, cancel = context.WithTimeout(ctx, cfg.spawnTimeout)
		defer cancel()
	}

	var pid *PID
	// confirmedAddr is populated by the conflict handler when it verifies (via the
	// cluster registry) that the name is already bound to the singleton we intended.
	// It lets us resolve the idempotent-success PID from the address we already read,
	// instead of issuing a second lookup that could momentarily observe the record as
	// missing and surface a misleading ErrActorNotFound from this creation call.
	var confirmedAddr string
	retrier := retry.NewRetrier(cfg.numberOfRetries, cfg.waitInterval, cfg.spawnTimeout)
	if err := retrier.RunContext(retryCtx, func(ctx context.Context) error {
		var err error
		pid, err = spawnFn(ctx)
		if err != nil {
			return x.spawnSingletonRetryError(ctx, err, kind, role, actorName, &confirmedAddr)
		}
		return nil
	}); err != nil {
		return nil, cluster.NormalizeQuorumError(err)
	}

	// A successful retrier run can still leave pid == nil: when a spawn attempt returns
	// ErrActorAlreadyExists and spawnSingletonRetryError downgrades it to success (the name
	// is already bound to the singleton we intended), the attempt produced no PID. This is
	// the idempotent-success path — the singleton exists (created concurrently, by a prior
	// call, or on the leader), so resolve a usable reference to it rather than returning nil.
	if pid == nil {
		return x.resolveExistingSingleton(ctx, actorName, confirmedAddr)
	}

	return pid, nil
}

// resolveExistingSingleton returns a usable PID for a singleton that already exists,
// as confirmed on the idempotent-success path of retrySpawnSingleton.
//
// It prefers a live local PID when the singleton is hosted on this node. Otherwise it
// builds a remote reference from confirmedAddr, the address captured while confirming
// the name conflict, avoiding a redundant cluster read and the propagation race it can
// lose. Only when no address was captured (e.g. the record became visible after an
// ambiguous, retryable state) does it fall back to resolving by name via ActorOf.
//
// The singleton has already been confirmed to exist on this path, so a not-found result
// from the fallback lookup is a transient resolution failure, not a genuine absence. It
// is therefore never surfaced as ErrActorNotFound: a creation call must not tell the
// caller the actor it just created does not exist.
func (x *actorSystem) resolveExistingSingleton(ctx context.Context, actorName, confirmedAddr string) (*PID, error) {
	// only a top-level actor: a child that shares the name is not the singleton
	if pid, ok := x.topLevelActor(actorName); ok && !pid.IsStopping() {
		return pid, nil
	}

	if strings.TrimSpace(confirmedAddr) != "" {
		addr, err := address.Parse(confirmedAddr)
		if err != nil {
			return nil, err
		}
		return newRemotePID(addr, x.remoting), nil
	}

	pid, err := x.ActorOf(ctx, actorName)
	if err != nil {
		if errors.Is(err, gerrors.ErrActorNotFound) {
			// Deliberately break the ErrActorNotFound chain (no %w): the singleton was
			// confirmed to exist, so callers creating a singleton must never receive a
			// not-found error describing the actor they just created.
			return nil, fmt.Errorf("singleton %q is registered but its address could not be resolved", actorName)
		}
		return nil, err
	}
	return pid, nil
}

// spawnSingletonRetryError decides how a singleton spawn failure should be handled by the retrier.
//
// It maps `err` to one of the following outcomes:
//
//   - Success (return nil):
//   - When the spawn failed with ErrActorAlreadyExists, but the name is already bound to the
//     singleton we intended (idempotent behavior: the singleton exists, so spawning is effectively done).
//   - Terminal failure (return retry.Stop(err)):
//   - ErrSingletonAlreadyExists (emitted by hosts running an older goakt version; do not retry).
//   - Context cancellation/deadline (stop with ctx.Err()).
//   - Any non-transient error.
//   - Retry (return err):
//   - Transient cluster/remoting conditions such as quorum errors, leader/engine unavailability,
//     temporary absence of eligible role members, or Connect Unavailable/DeadlineExceeded.
//
// `kind` and `role` identify the singleton we attempted to spawn. They are used to disambiguate
// name collisions (ErrActorAlreadyExists) by comparing against the registry record bound to the name.
//
// confirmedAddr is an out-parameter: when the error is downgraded to idempotent success because
// the name is already bound to the singleton we intended, it is set to that singleton's address so
// the caller can resolve its PID without a second cluster lookup.
func (x *actorSystem) spawnSingletonRetryError(ctx context.Context, err error, kind, role, actorName string, confirmedAddr *string) error {
	if errors.Is(err, gerrors.ErrSingletonAlreadyExists) { //nolint:staticcheck // old-version hosts still emit it during a rolling upgrade
		// Terminal: emitted by an old-version host during a mixed-version rolling upgrade; don't retry.
		return retry.Stop(err)
	}

	if errors.Is(err, gerrors.ErrActorAlreadyExists) {
		return x.handleSingletonNameConflict(ctx, err, kind, role, actorName, confirmedAddr)
	}

	if isContextDone(ctx) {
		return retry.Stop(ctx.Err())
	}

	if shouldRetrySpawnSingleton(err) {
		return err
	}

	return retry.Stop(err)
}

// handleSingletonNameConflict resolves ErrActorAlreadyExists during singleton spawns.
//
// The error can be caused by:
//   - A true name collision (the name is already used by a different actor), or
//   - A propagation race where the singleton was created elsewhere and its registry record is not yet visible.
//
// This handler disambiguates those cases by checking cluster actor metadata by name: when the
// name is bound to the singleton we intended (same kind/role + singleton flag), the spawn is
// effectively done.
//
// It returns:
//   - nil: treat as success (idempotent); confirmedAddr is set to the singleton's address
//   - retry.Stop(err): terminal failure
//   - err: retryable (within the configured retry budget)
func (x *actorSystem) handleSingletonNameConflict(ctx context.Context, err error, kind, role, actorName string, confirmedAddr *string) error {
	if strings.TrimSpace(actorName) == "" {
		return retry.Stop(err)
	}

	// Defensive: avoid doing lookups when the caller context is already done.
	if isContextDone(ctx) {
		return retry.Stop(ctx.Err())
	}

	existing, gerr := x.cluster.GetActor(ctx, actorName)
	if gerr == nil && existing != nil {
		actualRole := strings.TrimSpace(pointer.Deref(proto.ValueOrNil(existing.HasRole(), existing.GetRole), ""))
		if existing.GetSingleton() != nil && existing.GetType() == kind && actualRole == role {
			// The name is already bound to the singleton we wanted: treat as success/idempotent.
			// Hand back the address we just read so the caller can resolve the PID directly.
			if confirmedAddr != nil {
				*confirmedAddr = existing.GetAddress()
			}
			return nil
		}
		// Name is taken by another actor (or a different singleton): stop.
		return retry.Stop(err)
	}

	if gerr != nil && !errors.Is(gerr, cluster.ErrActorNotFound) {
		if shouldRetrySpawnSingleton(gerr) {
			return gerr
		}
		return retry.Stop(gerr)
	}

	// Ambiguous: the spawn reported ErrActorAlreadyExists but the registry record is not visible
	// yet. Treat as retryable to allow cluster propagation to settle within the configured retry budget.
	return err
}

func isContextDone(ctx context.Context) bool {
	return ctx.Err() != nil
}

func shouldRetrySpawnSingleton(err error) bool {
	if cluster.IsQuorumError(err) {
		return true
	}

	if errors.Is(err, gerrors.ErrLeaderNotFound) || errors.Is(err, cluster.ErrEngineNotRunning) {
		return true
	}

	if isNoRoleMembersError(err) {
		return true
	}

	// Leader-delegated transient conditions. When SpawnSingleton is delegated to the
	// coordinator over the network (spawnSingletonOnLeader -> RemoteSpawn), the leader's
	// transient failures are serialized to proto codes and de-serialized by the client
	// (checkProtoError) into these error values rather than their locally-detected
	// equivalents. Without recognizing them here, a node calling SpawnSingleton during
	// membership churn (e.g. a rolling restart) would fail terminally instead of retrying
	// within its budget until the cluster settles:
	//   - ErrRemoteSendFailure: CODE_UNAVAILABLE, mapped (spawnErrorToProto) from leader
	//     quorum errors, ErrLeaderNotFound, ErrEngineNotRunning, and no-role-members.
	//   - ErrRequestTimeout:     CODE_DEADLINE_EXCEEDED on the leader.
	//   - ErrAddressNotFound:    CODE_NOT_FOUND from a stale coordinator view or a singleton
	//     not yet placed while membership is reconciling.
	//   - ErrInvalidResponse:    the contacted leader is shutting down or the caller's
	//     coordinator view is stale, so the reply is neither a typed error nor a spawn
	//     response with a non-empty address.
	if errors.Is(err, gerrors.ErrRemoteSendFailure) ||
		errors.Is(err, gerrors.ErrRequestTimeout) ||
		errors.Is(err, gerrors.ErrAddressNotFound) ||
		errors.Is(err, gerrors.ErrInvalidResponse) {
		return true
	}

	// Retry on non-Connect timeouts as well (can happen depending on call stack).
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	// Retry on network timeouts/temporary errors.
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}

	// Retry on connection refused — the leader may be restarting.
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}

	return false
}

type errNoRoleMembers struct {
	role string
}

func (e errNoRoleMembers) Error() string {
	return fmt.Sprintf("no cluster members found with role %s", e.role)
}

func isNoRoleMembersError(err error) bool {
	var noRole errNoRoleMembers
	return errors.As(err, &noRole)
}

func (x *actorSystem) spawnSingletonWithRole(ctx context.Context, cl cluster.Cluster, name string, actor Actor, role string, spawnTimeout, waitInterval time.Duration, retries int32, singletonSupervisor *supervisor.Supervisor) (*PID, error) {
	// fetch all cluster members
	members, err := cl.Members(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch cluster members: %w", err)
	}

	filtered := make([]*cluster.Peer, 0, len(members))
	for _, peer := range members {
		if peer.HasRole(role) {
			filtered = append(filtered, peer)
		}
	}

	if len(filtered) == 0 {
		return nil, errNoRoleMembers{role: role}
	}

	// find the oldest node in the filtered peers
	sort.Slice(filtered, func(i int, j int) bool {
		return filtered[i].CreatedAt < filtered[j].CreatedAt
	})

	leader := filtered[0]
	if leader.PeerAddress() != x.clusterNode.PeersAddress() {
		var (
			actorType = types.Name(actor)
			host      = leader.Host
			port      = leader.RemotingPort
		)

		addr, err := x.remoting.RemoteSpawn(ctx, host, port, &remote.SpawnRequest{
			Name: name,
			Kind: actorType,
			Singleton: &remote.SingletonSpec{
				SpawnTimeout: spawnTimeout,
				WaitInterval: waitInterval,
				MaxRetries:   retries,
			},
			Role:       new(role),
			Supervisor: singletonSupervisor,
		})

		if err != nil {
			return nil, err
		}

		address, err := address.Parse(pointer.Deref(addr, ""))
		if err != nil {
			return nil, fmt.Errorf("failed to parse address: %w", err)
		}

		return newRemotePID(address, x.remoting), nil
	}

	pid, err := x.spawnSingletonOnLocal(ctx, name, actor, new(role), spawnTimeout, waitInterval, retries, singletonSupervisor)
	if err != nil {
		return nil, err
	}

	return pid, nil
}

// runSpawnActivation serializes concurrent local spawns that share the same actor
// identity (key). Concurrent callers coalesce onto a single execution and share its
// result, so a given name yields exactly one PID even under heavy concurrency,
// keeping name-based spawns (regular, function-based, singleton, and children)
// idempotent. When key is empty the function runs without coordination.
//
// Every local spawn goes through here, so this is where one is refused with
// ErrActorSystemNotStarted once the system is shutting down. Shutdown stops each
// actor after its children: actors still running could otherwise add children as
// fast as it stops them, and it would not return.
//
// The winning caller runs fn on its own goroutine and returns its result. The
// wait of the other callers is context-aware: a caller whose ctx expires stops
// waiting and returns ctx.Err() while the in-flight spawn completes undisturbed
// for the remaining callers. Because fn runs under the winning caller's context,
// a waiter can inherit a failure caused by the winner's context rather than its
// own; when that happens (shared context error, own context still live) the
// waiter retries once instead of failing with a cancellation that was never its
// own.
//
// fn must not spawn an actor with the same identity from within (e.g. from the
// actor's PreStart): such a re-entrant call coalesces onto its own in-flight
// execution and only unblocks with an error once the caller's context expires.
func (x *actorSystem) runSpawnActivation(ctx context.Context, key string, fn func() (*PID, error)) (*PID, error) {
	if x.isStopping() {
		return nil, gerrors.ErrActorSystemNotStarted
	}

	if key == "" {
		return fn()
	}

	// A context that is already done must not start (or join) a spawn nobody
	// will wait for.
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	retried := false
	for {
		pid, shared, err := x.spawnActivation.run(ctx, key, fn)
		if err != nil {
			if !retried && shared && ctx.Err() == nil &&
				(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
				retried = true
				continue
			}
			return nil, err
		}

		return pid, nil
	}
}

func (x *actorSystem) spawnSingletonOnLocal(ctx context.Context, name string, actor Actor, role *string, spawnTimeout, waitInterval time.Duration, retries int32, singletonSupervisor *supervisor.Supervisor) (*PID, error) {
	// Normalize role once
	singletonRole := strings.TrimSpace(pointer.Deref(role, ""))

	if singletonSupervisor == nil {
		singletonSupervisor = defaultSingletonSupervisor()
	}

	return x.runSpawnActivation(ctx, x.actorReference(name).String(), func() (*PID, error) {
		// check some preconditions
		if err := x.checkSpawnPreconditions(ctx, name); err != nil {
			return nil, err
		}

		// A running local instance already satisfies the singleton contract; return
		// it instead of creating (and immediately discarding) a duplicate.
		// only a top-level actor: a child that shares the name is not the singleton
		if holder, exist := x.topLevelActor(name); exist {
			return nameResolver(holder, name)
		}

		pid, err := x.configPID(ctx, name, actor,
			WithLongLived(),
			withSingleton(&singletonSpec{
				SpawnTimeout: spawnTimeout,
				WaitInterval: waitInterval,
				MaxRetries:   retries,
			}),
			WithRole(singletonRole),
			WithSupervisor(singletonSupervisor),
		)
		if err != nil {
			return nil, err
		}

		// add the given actor to the tree, supervise it and publish it to the cluster
		return x.completeSpawn(ctx, x.singletonManager, pid)
	})
}

// nameResolver resolves a spawn against holder, the actor that holds its name
// in the local tree. A running holder is returned: spawning a taken name hands
// back the actor that owns it. A holder that is not running, because it is
// suspended, stopping, passivating or restarting, is alive or not gone yet, so
// the name is still taken: the spawn is refused with ErrActorAlreadyExists
// rather than starting a second actor the tree has no place for. A name whose
// actor has left the tree has no holder and is free: the callers' lookups do
// not find it.
func nameResolver(holder *PID, name string) (*PID, error) {
	if !holder.IsRunning() {
		return nil, gerrors.NewErrActorAlreadyExists(name)
	}

	return holder, nil
}

// defaultSingletonSupervisor returns the supervisor attached to singleton actors when
// the caller does not provide one via WithSingletonSupervisor. It stops the singleton
// on panics and internal errors so the cluster singleton lifecycle stays in the hands
// of the relocation machinery rather than a local restart loop.
func defaultSingletonSupervisor() *supervisor.Supervisor {
	return supervisor.NewSupervisor(
		supervisor.WithStrategy(supervisor.OneForOneStrategy),
		supervisor.WithDirective(&gerrors.PanicError{}, supervisor.StopDirective),
		supervisor.WithDirective(&gerrors.InternalError{}, supervisor.StopDirective),
		supervisor.WithDirective(&runtime.PanicNilError{}, supervisor.StopDirective),
	)
}

// spawnOnDatacenter spawns an actor on a remote data center by sending a RemoteSpawn
// request to one of that data center's advertised endpoints, chosen at random.
//
// It is used when SpawnOn is called with WithDataCenter; the target data center is
// identified by config.dataCenter (see datacenter.DataCenter and its ID method).
// The multi-DC control plane must be configured and the local data center controller
// must have a non-stale view of active data centers.
//
// Placement: The target is one of the target DC's DataCenterRecord.Endpoints, selected
// uniformly at random. There is no leader selection. Which node actually runs the actor
// is determined by what that DC registered: DataCenterRecord.Endpoints come from the
// target DC's datacenter.Config.Endpoints at registration time (typically by that DC's
// leader). If the target DC registered a single endpoint (e.g. its leader only), every
// spawn goes to that node; if it registered all nodes' remoting addresses, the actor
// is placed on a random node in that DC.
//
// Behavior:
//  1. Ensures the data center controller is ready (DataCenterReady); otherwise returns ErrDataCenterNotReady.
//  2. Loads active data center records from the controller; if the cache is stale, returns ErrDataCenterStaleRecords.
//  3. Looks up the target data center by config.dataCenter.ID() among records in DataCenterActive state.
//  4. Selects one remoting endpoint at random from that record's Endpoints (each element is "host:port").
//  5. Invokes RemoteSpawn to create the actor on the node listening at that endpoint.
//
// The actor kind must be registered on the target data center's actor systems; otherwise
// the remote node will return ErrTypeNotRegistered. The target data center runs its own
// cluster; this path performs cross-DC placement by design.
//
// Parameters:
//   - ctx: Context for cancellation and timeouts during the spawn process.
//   - name: Globally unique name for the actor (used both for placement and on the remote node).
//   - actor: Instance implementing the Actor interface; its registered kind is sent to the remote node.
//   - config: Spawn configuration; config.dataCenter must be set and used to resolve the target DC.
//
// Returns:
//   - error: ErrDataCenterNotReady, ErrDataCenterStaleRecords, or ErrDataCenterRecordNotFound when
//     the controller is unavailable, cache is stale, or the target DC is not active in the cache;
//     or an error from RemoteSpawn (e.g. ErrTypeNotRegistered, transport failures).
func (x *actorSystem) spawnOnDatacenter(ctx context.Context, name string, actor Actor, config *spawnConfig) (*PID, error) {
	if !x.DataCenterReady() {
		return nil, gerrors.ErrDataCenterNotReady
	}

	// get the datacenter controller
	controller := x.getDataCenterController()
	// grab the active datacenter using the controller
	activeRecords, stale := controller.ActiveRecords()
	if stale {
		if controller.FailOnStaleCache() {
			return nil, gerrors.ErrDataCenterStaleRecords
		}
		// Best-effort routing: proceed with stale cache but log warning
		x.logger.Warn("DC cache is stale, proceeding with best-effort cross-DC spawn")
	}

	// locate the target datacenter
	var dcRecord *datacenter.DataCenterRecord
	for _, record := range activeRecords {
		if record.State == datacenter.DataCenterActive && record.ID == config.dataCenter.ID() {
			dcRecord = new(record)
			break
		}
	}

	if dcRecord == nil {
		return nil, gerrors.ErrDataCenterRecordNotFound
	}

	// let us pick a random endpoint from the datacenter record endpoints
	// every datacenter record endpoints must be a valid TCP address
	endpoint := dcRecord.Endpoints[rand.IntN(len(dcRecord.Endpoints))] //nolint:gosec
	host, portStr, err := net.SplitHostPort(endpoint)
	if err != nil {
		return nil, fmt.Errorf("failed to split host and port from endpoint: %w", err)
	}

	port, err := strconv.Atoi(portStr)
	if err != nil {
		return nil, fmt.Errorf("failed to convert port to int: %w", err)
	}

	addr, err := x.remoting.RemoteSpawn(ctx, host, port, &remote.SpawnRequest{
		Name:                name,
		Kind:                types.Name(actor),
		Relocatable:         config.relocatable,
		PassivationStrategy: config.passivationStrategy,
		Dependencies:        config.dependencies,
		EnableStashing:      config.enableStash,
		Reentrancy:          config.reentrancy,
		InitTimeout:         pointer.Deref(config.initTimeout, 0),
		Dispatcher:          config.dispatcher,
	})

	if err != nil {
		return nil, err
	}

	address, err := address.Parse(pointer.Deref(addr, ""))
	if err != nil {
		return nil, fmt.Errorf("failed to parse address: %w", err)
	}

	return newRemotePID(address, x.remoting), nil
}

// selectPlacementPeer picks, among the candidate peers, the node SpawnOn places
// the actor named name on with the placement strategy of config. A nil peer
// means this node.
func (x *actorSystem) selectPlacementPeer(ctx context.Context, name string, peers []*cluster.Peer, config *spawnConfig) (*cluster.Peer, error) {
	switch config.placement {
	case Random:
		return peers[rand.IntN(len(peers))], nil //nolint:gosec
	case RoundRobin:
		return x.actorsRoundRobinPlacementPeer(ctx, peers)
	case LeastLoad:
		return x.leastLoadedPeer(ctx, peers)
	case HashBased:
		return x.hashBasedPlacementPeer(ctx, name, peers, config.role)
	default:
		return nil, nil
	}
}

// hashBasedPlacementPeer returns the node that owns the registry partition of
// name, or nil when this node owns it, so the actor is spawned where its
// registry record is written. An owner that does not advertise the required
// role, or that is no longer among the cluster members peers, is an error: the
// actor is never placed elsewhere, so a name always resolves to its owner. The
// partition table can still name a departed node until the routing table that
// follows its departure arrives, and the spawn then fails fast instead of
// sending a remote spawn to a node that is gone.
func (x *actorSystem) hashBasedPlacementPeer(ctx context.Context, name string, peers []*cluster.Peer, role *string) (*cluster.Peer, error) {
	owner, err := x.cluster.PartitionOwner(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve the partition owner of actor %s: %w", name, err)
	}

	ownerAddress := owner.PeerAddress()
	if role != nil && !owner.HasRole(*role) {
		return nil, fmt.Errorf("partition owner %s of actor %s does not advertise role %s", ownerAddress, name, *role)
	}

	if !slices.ContainsFunc(peers, func(peer *cluster.Peer) bool { return peer.PeerAddress() == ownerAddress }) {
		return nil, fmt.Errorf("partition owner %s of actor %s is no longer a cluster member", ownerAddress, name)
	}

	if ownerAddress == x.PeersAddress() {
		return nil, nil
	}

	return owner, nil
}

func (x *actorSystem) actorsRoundRobinPlacementPeer(ctx context.Context, peers []*cluster.Peer) (*cluster.Peer, error) {
	next, err := x.cluster.NextRoundRobinValue(ctx, cluster.ActorsRoundRobinKey)
	if err != nil {
		return nil, err
	}
	return peers[(next-1)%len(peers)], nil
}

// recreateActorFromWire recreates an actor on this node from its serialized wire
// representation, restoring its spawn-time configuration (supervisor, passivation,
// reentrancy, stashing, role and dependencies). It is used during cluster
// rebalancing to relocate actors hosted on a departed node.
//
// departedNode is the remoting address (host:port) of the node that left the
// cluster. A stale cluster registry entry still pointing at that address is
// removed before respawning; an entry pointing anywhere else means the actor has
// already been recreated by a concurrent relocation or a client spawn, so it is
// skipped. System actors, singleton actors and non-relocatable actors are always
// skipped before any registry mutation: singletons are recreated on the leader
// through recreateSingletonFromWire, and non-relocatable actors are lost with
// their node by design, so their registry entry must not be touched here. The
// one exception is a non-relocatable reliable endpoint, whose endpoint and
// controller records are withdrawn (never respawned) because they would
// otherwise keep the endpoint name reserved cluster-wide.
//
// A relocated reliable endpoint additionally releases the departed
// activation's controller record before the respawn: the companion identity
// is derived from the departed record's role and incarnation, so the release
// can never touch the fresh controller the respawn creates.
func (x *actorSystem) recreateActorFromWire(ctx context.Context, props *internalpb.Actor, departedNode string) error {
	addr, err := address.Parse(props.GetAddress())
	if err != nil {
		return gerrors.NewInternalError(err)
	}

	if isSystemName(addr.Name()) || props.GetSingleton() != nil {
		return nil
	}

	if !props.GetRelocatable() {
		// A non-relocatable reliable endpoint is lost with its node by design,
		// but its registry records must not outlive it, or they keep the
		// endpoint name reserved cluster-wide. Withdraw the endpoint and
		// controller records; ordinary non-relocatable actors keep their
		// historical registry semantics.
		if props.GetReliableDelivery() != nil {
			if _, rerr := x.releaseDepartedEntry(ctx, addr.QualifiedName(), departedNode); rerr != nil {
				x.logger.Errorf("failed to release registry record of the departed non-relocatable reliable endpoint=%s: %v", addr.Name(), rerr)
			}

			x.releaseDepartedReliableCompanion(ctx, props, departedNode)
		}

		return nil
	}

	proceed, err := x.releaseDepartedEntry(ctx, addr.QualifiedName(), departedNode)
	if err != nil || !proceed {
		return err
	}

	if props.GetReliableDelivery() != nil {
		x.releaseDepartedReliableCompanion(ctx, props, departedNode)
	}

	actor, err := x.reflection.instantiateActor(props.GetType())
	if err != nil {
		x.restoreDepartedEntry(ctx, props)
		return err
	}

	spawnOpts, err := x.wireSpawnOptions(props)
	if err != nil {
		x.restoreDepartedEntry(ctx, props)
		return err
	}

	if err := x.spawnRelocatedActor(ctx, addr.Name(), actor, departedNode, spawnOpts); err != nil {
		x.restoreDepartedEntry(ctx, props)
		return err
	}

	return nil
}

// restoreDepartedEntry re-registers the original registry record after a failed
// respawn. releaseDepartedEntry removes the record before the respawn so the
// spawn's duplicate check does not see it; when the respawn then fails, that
// record is the actor's only remaining recovery source (a relocation retry or
// the node's own restart reconciliation), so dropping it would turn a transient
// failure into a permanent silent loss. Best-effort: a failed restore is logged
// loudly rather than propagated, the respawn error itself is what the caller
// reports. A name that another incarnation claimed while the respawn ran is
// left to its new owner: the restore must not undo a live activation.
func (x *actorSystem) restoreDepartedEntry(ctx context.Context, props *internalpb.Actor) {
	if err := x.cluster.PutActor(ctx, props); err != nil {
		if errors.Is(err, cluster.ErrActorAlreadyExists) {
			x.logger.Debugf("skipping restore of registry record for actor=%s after a failed respawn: the name is owned by another incarnation", props.GetAddress())
			return
		}

		x.logger.Errorf("failed to restore registry record for actor=%s after a failed respawn: %v (hint: the actor may be unrecoverable)", props.GetAddress(), err)
	}
}

// releaseDepartedEntry resolves the registry entry stored under qualifiedName
// and removes it when it still points at the departed node, reporting whether
// the caller should proceed with the respawn. It reports false without error
// when the entry points at another live node: the actor was already recreated
// there (concurrent relocation or a client respawn), so respawning it here
// would be a double spawn. Logged rather than silent so a rare stale entry (e.g. a lost
// replication write pointing at a previous owner) is diagnosable. A missing
// entry proceeds as-is. The removal is fenced by the incarnation the entry
// carried when it was read, so an entry that another incarnation claimed in
// between is left to its new owner and reported the same way.
func (x *actorSystem) releaseDepartedEntry(ctx context.Context, qualifiedName, departedNode string) (bool, error) {
	existing, err := x.cluster.GetActor(ctx, qualifiedName)

	switch {
	case err == nil:
		entry, perr := address.Parse(existing.GetAddress())
		if perr == nil && entry.HostPort() != departedNode {
			x.logger.Debugf("node=%s skipping relocation of actor=%s: registry entry points at %s, not departed node %s", x.String(), qualifiedName, entry.HostPort(), departedNode)
			return false, nil
		}

		reowned, rerr := x.cluster.RemoveActor(ctx, qualifiedName, existing.GetIncarnationId())
		if rerr != nil {
			return false, gerrors.NewInternalError(rerr)
		}

		if reowned != nil {
			x.logger.Debugf("node=%s skipping relocation of actor=%s: registry entry was claimed by another incarnation at %s", x.String(), qualifiedName, reowned.GetAddress())
			return false, nil
		}

		return true, nil
	case errors.Is(err, cluster.ErrActorNotFound):
		// no stale registry entry; proceed with the respawn
		return true, nil
	default:
		return false, gerrors.NewInternalError(err)
	}
}

// wireSpawnOptions rebuilds the spawn options carried by a serialized actor
// record so a relocated actor keeps its passivation, stashing, role,
// reentrancy, supervision, dependencies and reliable-delivery settings. A
// reliable producer record resolves its durable queue instance by ID among
// the reconstructed dependencies; a missing queue type fails reconstruction
// so the caller restores the departed record for a later relocation retry.
func (x *actorSystem) wireSpawnOptions(props *internalpb.Actor) ([]SpawnOption, error) {
	spawnOpts := []SpawnOption{
		WithPassivationStrategy(codec.DecodePassivationStrategy(props.GetPassivationStrategy())),
	}

	if props.GetInitTimeout() != nil {
		spawnOpts = append(spawnOpts, WithInitTimeout(props.GetInitTimeout().AsDuration()))
	}

	if props.GetEnableStash() {
		spawnOpts = append(spawnOpts, WithStashing())
	}

	if props.GetRole() != "" {
		spawnOpts = append(spawnOpts, WithRole(props.GetRole()))
	}

	if props.GetDispatcher() != "" {
		spawnOpts = append(spawnOpts, WithDispatcher(props.GetDispatcher()))
	}

	if props.GetReentrancy() != nil {
		spawnOpts = append(spawnOpts, WithReentrancy(codec.DecodeReentrancy(props.GetReentrancy())))
	}

	if props.GetSupervisor() != nil {
		if decoded := codec.DecodeSupervisor(props.GetSupervisor()); decoded != nil {
			spawnOpts = append(spawnOpts, WithSupervisor(decoded))
		}
	}

	var dependencies []extension.Dependency

	if len(props.GetDependencies()) > 0 {
		var err error

		dependencies, err = x.reflection.dependenciesFromProto(props.GetDependencies()...)
		if err != nil {
			return nil, err
		}

		spawnOpts = append(spawnOpts, WithDependencies(dependencies...))
	}

	if props.GetReliableDelivery() != nil {
		reliableOption, err := reliableSpawnOptionFromWire(props.GetReliableDelivery(), dependencies)
		if err != nil {
			return nil, err
		}

		spawnOpts = append(spawnOpts, reliableOption)
	}

	return spawnOpts, nil
}

// spawnRelocatedActor spawns a relocated actor, absorbing the spurious
// ErrActorAlreadyExists a stale replica read can produce. The registry delete
// in releaseDepartedEntry and the duplicate-name check inside Spawn
// (cluster.ActorExists) are not atomic across replicas: with replicaCount
// above 1 and a read quorum of 1, the check can hit a backup replica that has
// not yet applied the delete and still holds the record pointing at the
// departed node. On that signal the entry is re-resolved and the spawn retried
// briefly, so a stale replica read never turns a recoverable actor into a
// permanent relocation failure; a name genuinely owned by a live node is left
// alone.
func (x *actorSystem) spawnRelocatedActor(ctx context.Context, name string, actor Actor, departedNode string, spawnOpts []SpawnOption) error {
	var err error

	for attempt := 1; ; attempt++ {
		_, err = x.Spawn(ctx, name, actor, spawnOpts...)
		if err == nil || !errors.Is(err, gerrors.ErrActorAlreadyExists) {
			return err
		}

		proceed, rerr := x.releaseDepartedEntry(ctx, name, departedNode)
		if rerr != nil {
			return rerr
		}

		if !proceed {
			// genuinely re-owned by a live node (possibly this one via a
			// concurrent duplicate); the actor is not lost
			return nil
		}

		if attempt >= relocationSpawnMaxAttempts {
			return err
		}

		select {
		case <-ctx.Done():
			return err
		case <-time.After(relocationSpawnRetryBackoff):
		}
	}
}
