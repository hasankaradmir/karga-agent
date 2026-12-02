// Package health holds the rules of karga's own health checks (tcp, http): how often a workload is
// checked, how long its start period lasts, and when failed checks make it unhealthy.
package health

import (
	"time"

	"github.com/hasankaradmir/karga-sdk/resource"
)

// RestartLimit is how many restarts while waiting make a workload fail: as many as failed checks
// by default.
const RestartLimit = 3

// Retries is how many failed checks in a row make a workload unhealthy: the health check's
// retries, 3 by default.
func Retries(hc *resource.HealthCheck) int {
	if hc.Retries > 0 {
		return hc.Retries
	}
	return 3
}

// Interval is how long after one check the next is due: the health check's interval, 2s by default.
func Interval(hc *resource.HealthCheck) time.Duration { return durationOr(hc.Interval, 2*time.Second) }

// StartPeriod is how long after a workload is first seen running its failed checks do not count.
func StartPeriod(hc *resource.HealthCheck) time.Duration { return durationOr(hc.StartPeriod, 0) }

// Timeout bounds one check: the health check's timeout, 2s by default.
func Timeout(hc *resource.HealthCheck) time.Duration { return durationOr(hc.Timeout, 2*time.Second) }

func durationOr(s string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(s); err == nil && d > 0 {
		return d
	}
	return def
}

// Verdict is what a check's result makes of a workload.
type Verdict int

// The verdicts.
const (
	// Pending: not healthy yet, and not unhealthy either (in its start period, or below Retries).
	Pending Verdict = iota
	// Healthy: the check passed.
	Healthy
	// Unhealthy: Retries checks in a row failed after the start period.
	Unhealthy
)

// Tracker follows the checks of one workload while karga waits for it to be ready.
type Tracker struct {
	runningSince time.Time
	next         time.Time
	// Failures counts the failed checks after the start period.
	Failures int
	// LastErr is the last check's error; nil after a check that passed.
	LastErr error
}

// NewTracker starts tracking a workload first seen running at now.
func NewTracker(now time.Time) *Tracker { return &Tracker{runningSince: now} }

// Due reports whether a check is due at now. When it is, the next one is set an interval later,
// whatever this one finds.
func (t *Tracker) Due(hc *resource.HealthCheck, now time.Time) bool {
	if now.Before(t.next) {
		return false
	}
	t.next = now.Add(Interval(hc))
	return true
}

// Record takes the result of a check made at now. A failure in the start period does not count; a
// passed check does not reset Failures (the workload is ready and no longer tracked).
func (t *Tracker) Record(hc *resource.HealthCheck, now time.Time, err error) Verdict {
	if t.LastErr = err; err == nil {
		return Healthy
	}
	if now.Sub(t.runningSince) < StartPeriod(hc) {
		return Pending
	}
	t.Failures++
	if t.Failures >= Retries(hc) {
		return Unhealthy
	}
	return Pending
}
