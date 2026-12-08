// Package jobapi is Control's Preview Job surface: submissions and reads for
// applications (v1 and v2), Source Purge, and the claim, heartbeat, complete,
// and fail routes the Executors call.
package jobapi

import (
	"context"
	"time"

	"shutter/internal/clock"
	"shutter/internal/control"
	"shutter/internal/jobs"
	"shutter/internal/protocol"
	"shutter/internal/purge"
	"shutter/internal/registry"
	"shutter/internal/resolvers"
	"shutter/internal/telemetry"
)

// ClaimLocatorLifetime is how long a locator presigned at claim time stays
// valid: the processing lease plus room for a large download. A retry gets a
// fresh one.
const ClaimLocatorLifetime = time.Hour

// Dispatcher wakes Executors for a job a submission made runnable, or for a
// retry Control just scheduled.
type Dispatcher interface {
	// Dispatch requests a drain of kind now.
	Dispatch(kind protocol.PreviewKind)
	// ScheduleDispatch requests a drain of kind once at has passed.
	ScheduleDispatch(kind protocol.PreviewKind, at time.Time)
}

// SourcePurger deletes everything Shutter derived from one source.
type SourcePurger interface {
	Purge(ctx context.Context, source purge.Source) error
}

// Runtime is what the job routes run against. Purge and Resolvers are
// interfaces: leave them unset for a feature the deployment lacks, rather than
// assigning a nil pointer, which an interface does not compare equal to nil.
type Runtime struct {
	Logger    telemetry.Logger
	Lifecycle jobs.Lifecycle
	Now       clock.Clock
	Registry  registry.Registry
	// ExecutorToken returns the bearer token of the kind's Executor, "" when
	// that Executor is not configured.
	ExecutorToken func(kind protocol.PreviewKind) string
	Dispatch      Dispatcher
	// Purge is nil when Source Purge is not configured.
	Purge SourcePurger
	// Resolvers resolves a resolver source's locator when an Executor claims
	// its job (ADR 0027); nil when not configured.
	Resolvers resolvers.Service
}

// Register adds the job routes to the router.
func Register(router *control.Router, runtime Runtime) {
	register(router, runtime)
}
