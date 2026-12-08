package control

import (
	"testing"
	"time"
)

func instant(t *testing.T, text string) time.Time {
	t.Helper()

	parsed, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		t.Fatal(err)
	}

	return parsed
}

func TestEdgeRefreshTrackerKeepsTheNewestGeneration(t *testing.T) {
	now := instant(t, "2026-08-11T12:00:00.000Z")
	tracker := NewEdgeRefreshTracker(func() time.Time { return now })

	tracker.Report(5)
	first := now
	now = instant(t, "2026-08-11T12:01:00.000Z")
	tracker.Report(4)
	if latest, reported := tracker.Latest(); !reported || latest != (EdgeRefreshStatus{Generation: 5, RefreshedAt: first}) {
		t.Errorf("after an older report: %+v", latest)
	}

	// The same generation again refreshes the time.
	tracker.Report(5)
	if latest, _ := tracker.Latest(); latest != (EdgeRefreshStatus{Generation: 5, RefreshedAt: now}) {
		t.Errorf("after an equal report: %+v", latest)
	}
}

func TestEdgeRefreshTrackerIgnoresInvalidReports(t *testing.T) {
	tracker := NewEdgeRefreshTracker(time.Now)

	tracker.Report(-1)
	if _, reported := tracker.Latest(); reported {
		t.Error("a negative generation was recorded")
	}
}

func TestEdgeRefreshTrackerWantsAReportUntilItHoldsAFreshOne(t *testing.T) {
	now := instant(t, "2026-08-11T12:00:00.000Z")
	tracker := NewEdgeRefreshTracker(func() time.Time { return now })

	if directive := tracker.DirectiveFor(3); directive != EdgeReportWanted {
		t.Errorf("before any report: %q", directive)
	}

	tracker.Report(3)
	for generation, want := range map[int64]EdgeRefreshDirective{3: EdgeReportCurrent, 2: EdgeReportCurrent, 4: EdgeReportWanted} {
		if directive := tracker.DirectiveFor(generation); directive != want {
			t.Errorf("generation %d: %q, want %q", generation, directive, want)
		}
	}

	now = instant(t, "2026-08-11T12:04:59.999Z")
	if directive := tracker.DirectiveFor(3); directive != EdgeReportCurrent {
		t.Errorf("just inside the liveness window: %q", directive)
	}
	now = instant(t, "2026-08-11T12:05:00.000Z")
	if directive := tracker.DirectiveFor(3); directive != EdgeReportWanted {
		t.Errorf("at the liveness window: %q", directive)
	}
}

func TestEdgeRefreshTrackerIsSafeForConcurrentUse(t *testing.T) {
	tracker := NewEdgeRefreshTracker(time.Now)

	done := make(chan struct{})
	for worker := range 8 {
		go func() {
			defer func() { done <- struct{}{} }()
			for generation := range int64(200) {
				tracker.Report(generation + int64(worker))
				tracker.DirectiveFor(generation)
				tracker.Latest()
			}
		}()
	}
	for range 8 {
		<-done
	}

	if latest, _ := tracker.Latest(); latest.Generation != 206 {
		t.Errorf("newest generation %d", latest.Generation)
	}
}
