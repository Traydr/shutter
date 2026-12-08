package control

import (
	"sync"
	"time"

	"shutter/internal/clock"
)

// EdgeRefreshStatus is the newest registry generation the Edge has said it
// serves, and when it said so.
type EdgeRefreshStatus struct {
	Generation  int64
	RefreshedAt time.Time
}

// EdgeReportLiveness is how long a report stays fresh enough that Control does
// not ask the Edge for another one. An Edge isolate that already serves a
// snapshot names its generation on every snapshot read, which refreshes the
// status for free; this bounds how stale RefreshedAt gets when only fresh
// isolates read.
const EdgeReportLiveness = 5 * time.Minute

// EdgeRefreshDirective tells the Edge whether Control wants a refresh report,
// in the `x-shutter-edge-report` header of a snapshot read.
type EdgeRefreshDirective string

const (
	EdgeReportWanted  EdgeRefreshDirective = "wanted"
	EdgeReportCurrent EdgeRefreshDirective = "current"
)

// EdgeRefreshTracker remembers the Edge's latest report. It lives in memory:
// a restarted Control simply asks again.
type EdgeRefreshTracker struct {
	now clock.Clock

	mutex  sync.Mutex
	latest *EdgeRefreshStatus
}

// NewEdgeRefreshTracker builds a tracker that reads the time from now.
func NewEdgeRefreshTracker(now clock.Clock) *EdgeRefreshTracker {
	return &EdgeRefreshTracker{now: now}
}

// Report records that the Edge serves generation. A negative generation, or
// one older than the newest reported, is ignored.
func (tracker *EdgeRefreshTracker) Report(generation int64) {
	if generation < 0 {
		return
	}

	tracker.mutex.Lock()
	defer tracker.mutex.Unlock()

	if tracker.latest != nil && generation < tracker.latest.Generation {
		return
	}
	tracker.latest = &EdgeRefreshStatus{Generation: generation, RefreshedAt: tracker.now()}
}

// Latest returns the newest report; false when the Edge has not reported yet.
func (tracker *EdgeRefreshTracker) Latest() (EdgeRefreshStatus, bool) {
	tracker.mutex.Lock()
	defer tracker.mutex.Unlock()

	if tracker.latest == nil {
		return EdgeRefreshStatus{}, false
	}

	return *tracker.latest, true
}

// DirectiveFor says whether Control wants the Edge to report applying
// generation: when it has no report yet, an older one, or none within the
// liveness window. Otherwise the snapshot read already told Control everything
// a report would.
func (tracker *EdgeRefreshTracker) DirectiveFor(generation int64) EdgeRefreshDirective {
	tracker.mutex.Lock()
	defer tracker.mutex.Unlock()

	latest := tracker.latest
	if latest == nil || latest.Generation < generation {
		return EdgeReportWanted
	}
	if tracker.now().Sub(latest.RefreshedAt) >= EdgeReportLiveness {
		return EdgeReportWanted
	}

	return EdgeReportCurrent
}
