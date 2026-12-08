// Package jobs is the Preview Job ledger: one row per Space, Source ID, and
// preview kind, holding only current operational state. It is not a media
// catalog; a Source Purge deletes the row.
package jobs

import (
	"context"
	"time"

	"shutter/internal/protocol"
)

// MaxAttempts is how many attempts one execution cycle gets.
const MaxAttempts = 5

// RetryDelays are the pauses after the first through fourth failed attempt.
var RetryDelays = []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour}

const (
	// ProcessingLease is how long a claim holds its job without a heartbeat.
	ProcessingLease = 15 * time.Minute
	// RetryWindow is how long after submission Shutter keeps retrying.
	RetryWindow = 23 * time.Hour
	// ClaimReleaseDelay is how long a released claim waits before it can be
	// claimed again: long enough that the jobs queued behind it go first.
	ClaimReleaseDelay = time.Minute
)

// Status is a Preview Job's durable state.
type Status string

const (
	StatusPending    Status = "pending"
	StatusProcessing Status = "processing"
	StatusReady      Status = "ready"
	StatusFailed     Status = "failed"
)

// Identity names one Preview Job.
type Identity struct {
	SpaceID  string
	SourceID string
	Kind     protocol.PreviewKind
}

// SourceIdentity names every job of one Source Object.
type SourceIdentity struct {
	SpaceID  string
	SourceID string
}

// Submission is a job to create or reactivate.
type Submission struct {
	Identity
	// SourceCapability is empty for a resolver source (ADR 0027): Control
	// resolves the locator at every claim.
	SourceCapability string
	// CapabilityExpiresAt bounds the retry window; nil for a resolver source.
	CapabilityExpiresAt *time.Time
}

// Claimed is one claimed attempt.
type Claimed struct {
	Identity
	// SourceCapability is empty for a resolver source.
	SourceCapability string
	ProcessingToken  string
	ExecutionCycle   int64
	AttemptNumber    int64
}

// Completion is the Master Preview an attempt produced.
type Completion struct {
	MasterKey  string
	Width      int64
	Height     int64
	ObjectETag string
}

// MasterPreview describes a ready job's stored output.
type MasterPreview struct {
	Width  int64
	Height int64
}

// View is a job as the API reports it. A job is represented as failed when
// FailureCode is set, as ready when Master is set, and by its Status otherwise.
type View struct {
	Identity
	Status         Status
	ExecutionCycle int64
	AttemptNumber  int64
	// FailureCode is set whenever the job is represented as failed: a failed
	// job (internal_invariant when its row names no code), and a ready job
	// whose output metadata is incomplete, which is internal_invariant too.
	FailureCode protocol.FailureCode
	// Master is set for a ready job whose output metadata is complete.
	Master *MasterPreview
}

// Disposition says what a submission did.
type Disposition string

const (
	Created     Disposition = "created"
	Existing    Disposition = "existing"
	Reactivated Disposition = "reactivated"
)

// SubmissionResult is the job after a submission.
type SubmissionResult struct {
	Disposition Disposition
	Job         View
}

// Failure is how an attempt failed.
type Failure struct {
	Retryable bool
	// Code is empty when the Executor named none.
	Code protocol.FailureCode
}

// FailureOutcome says what a reported failure did to the job.
type FailureOutcome int

const (
	FailureStale FailureOutcome = iota
	FailureRetryScheduled
	FailureTerminal
)

// FailureResult is a failure's outcome; NextAttemptAt is set when a retry was scheduled.
type FailureResult struct {
	Outcome       FailureOutcome
	NextAttemptAt time.Time
}

// Maintenance is what one sweep did and found.
type Maintenance struct {
	ExpiredPendingJobs int64
	RecoveredLeases    int64
	// RunnableKinds has one entry per runnable job, up to the sweep's limit.
	RunnableKinds []protocol.PreviewKind
}

// Lifecycle is the job ledger contract. A method that reports a stale attempt
// returns false with a nil error: the job is no longer that attempt's.
type Lifecycle interface {
	Submit(ctx context.Context, submission Submission, now time.Time) (SubmissionResult, error)
	// Read returns nil when the job does not exist.
	Read(ctx context.Context, identity Identity) (*View, error)
	// Claim returns nil when no job of the kind is runnable.
	Claim(ctx context.Context, kind protocol.PreviewKind, now time.Time) (*Claimed, error)
	Heartbeat(ctx context.Context, identity Identity, processingToken string, now time.Time) (accepted bool, err error)
	Complete(ctx context.Context, identity Identity, processingToken string, completion Completion, now time.Time) (accepted bool, err error)
	Fail(ctx context.Context, identity Identity, processingToken string, failure Failure, now time.Time) (FailureResult, error)
	// Release hands a claimed job back as pending without spending its attempt,
	// for a claim Control could not finish serving. It reports when the job can
	// be claimed again, or false for a stale attempt.
	Release(ctx context.Context, identity Identity, processingToken string, now time.Time) (nextAttemptAt time.Time, released bool, err error)
	Maintain(ctx context.Context, now time.Time, limit int) (Maintenance, error)
	// NextAttemptAt is the earliest retry later than after among the kind's pending jobs; nil when there is none.
	NextAttemptAt(ctx context.Context, kind protocol.PreviewKind, after time.Time) (*time.Time, error)
	// WithInvalidatedSource deletes every job of the source and runs
	// whileExclusive while holding the source's lock, so no submission or
	// completion for it lands in between.
	WithInvalidatedSource(ctx context.Context, source SourceIdentity, whileExclusive func(ctx context.Context) error) (invalidatedJobs int64, err error)
}
