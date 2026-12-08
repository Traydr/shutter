// Package clock is Control's notion of now. Every timestamp Control stores or
// writes to a response has millisecond precision, the precision of the
// JavaScript services that share its database and its wire formats, so a value
// read back from Postgres equals the value that was written.
package clock

import "time"

// Clock reports the current time.
type Clock func() time.Time

// System is the wall clock, in UTC, truncated to the millisecond.
func System() time.Time {
	return time.Now().UTC().Truncate(time.Millisecond)
}

// Fixed is a clock that always reports one instant, for tests.
func Fixed(instant time.Time) Clock {
	return func() time.Time { return instant }
}

// ISO writes an instant the way JavaScript's Date.toISOString does: UTC with
// exactly three fractional digits. Wire formats that carry a timestamp use it,
// because their readers validate the shape.
func ISO(instant time.Time) string {
	return instant.UTC().Format("2006-01-02T15:04:05.000Z")
}
