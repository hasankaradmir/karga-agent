// Package readiness answers whether workloads are ready and healthy: it waits for new containers
// as a deployment does, and checks a running one once for status and repairs. tcp and http health
// checks are run by karga itself, so the image needs no tool: karga connects to the container's
// network address, which needs Linux with a local Docker.
package readiness

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"time"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/application/platform"
	"github.com/hasankaradmir/karga-agent/internal/application/progress"
	"github.com/hasankaradmir/karga-agent/internal/domain/health"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// Target is a container to wait for; Spec decides how its health is checked.
type Target struct {
	Name string
	Spec *resource.WorkloadSpec
}

// Checker checks workloads' readiness and health on a platform.
type Checker struct {
	platform    *platform.Platform
	poll, every time.Duration
}

// New returns the checker of platform. A wait looks at the workloads every poll and reports that
// it still waits every every.
func New(platform *platform.Platform, poll, every time.Duration) *Checker {
	return &Checker{platform: platform, poll: poll, every: every}
}

func kargaProbes(s *resource.WorkloadSpec) bool {
	return s != nil && s.HealthCheck != nil && s.HealthCheck.Type != resource.HealthExec
}

// Unreachable says why karga could not reach the health check port of s, or "".
func (c *Checker) Unreachable(s *resource.WorkloadSpec) string {
	if !kargaProbes(s) || c.platform.Supported() {
		return ""
	}
	return fmt.Sprintf("healthCheck type %s needs Linux with a local, rootful Docker (karga checks the container's address); use type exec", s.HealthCheck.Type)
}

// address is where karga reaches the health check port of a running container.
func (c *Checker) address(st ports.WorkloadStatus, s *resource.WorkloadSpec) (string, error) {
	port := s.HealthCheck.Port
	if !c.platform.Supported() {
		return "", errors.New(c.Unreachable(s))
	}
	for _, n := range slices.Sorted(maps.Keys(st.IPs)) {
		return net.JoinHostPort(st.IPs[n], strconv.Itoa(port)), nil
	}
	return "", fmt.Errorf("workload %s has no network address to check port %d on", st.Name, port)
}

// check runs one tcp or http check against addr.
func (c *Checker) check(ctx context.Context, hc *resource.HealthCheck, addr string) error {
	return c.platform.Probe.Probe(ctx, ports.Probe{Type: hc.Type, Addr: addr, Path: hc.Path, Timeout: health.Timeout(hc)})
}

// Probe checks a running workload once: "healthy", "unhealthy" or "unknown" (unreachable).
func (c *Checker) Probe(ctx context.Context, st ports.WorkloadStatus, s *resource.WorkloadSpec) string {
	if !kargaProbes(s) || st.State != ports.StateRunning {
		return st.Health
	}
	addr, err := c.address(st, s)
	if err != nil {
		return "unknown"
	}
	if c.check(ctx, s.HealthCheck, addr) != nil {
		return ports.HealthUnhealthy
	}
	return ports.HealthHealthy
}

// WaitReady waits until every target is ready: healthy by Docker (exec) or by karga's check (tcp,
// http), or running without a health check. A karga check is tried every interval once the
// container runs; after startPeriod, retries failures in a row make it unhealthy. It returns the
// targets that did not become ready.
func (c *Checker) WaitReady(ctx context.Context, rt ports.Runtime, targets []Target, timeout time.Duration) ([]string, error) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	pending := slices.Clone(targets)
	w := &waiting{probes: map[string]*health.Tracker{}, restarts: map[string]int{}}
	start, lastReport := time.Now(), time.Now()
	for {
		report := time.Since(lastReport) >= c.every
		if report {
			lastReport = time.Now()
		}
		still, err := c.look(ctx, rt, w, pending)
		if err != nil {
			return targetNames(pending), err
		}
		if pending = still; len(pending) == 0 {
			return nil, nil
		}
		if report {
			reportWaiting(ctx, pending, w.probes, w.last, start)
		}
		select {
		case <-ctx.Done():
			return targetNames(pending), ctx.Err()
		case <-deadline.C:
			return targetNames(pending), w.notReady(timeout)
		case <-time.After(c.poll):
		}
	}
}

// waiting is what a wait keeps between its looks: each target's checks and restart count when
// first seen, and the status of the last target not ready.
type waiting struct {
	probes   map[string]*health.Tracker
	restarts map[string]int
	last     ports.WorkloadStatus
}

// look looks at each pending target once and returns those not ready yet.
func (c *Checker) look(ctx context.Context, rt ports.Runtime, w *waiting, pending []Target) ([]Target, error) {
	var still []Target
	for _, t := range pending {
		ready, st, err := c.targetReady(ctx, rt, t, w.probes, w.restarts)
		if err != nil {
			return nil, err
		}
		if !ready {
			still, w.last = append(still, t), st
		}
	}
	return still, nil
}

// notReady is the error of a wait that timed out: the last check's error of the last target not
// ready, or its state and health.
func (w *waiting) notReady(timeout time.Duration) error {
	if tr := w.probes[w.last.Name]; tr != nil && tr.LastErr != nil {
		return fmt.Errorf("workload %s not ready after %s: %w", w.last.Name, timeout, tr.LastErr)
	}
	return fmt.Errorf("workload %s not ready after %s (state %q, health %q)", w.last.Name, timeout, w.last.State, w.last.Health)
}

// targetReady reports whether target t is ready, and its status; an error says it never will be
// (it exited, is unhealthy, or keeps restarting).
func (c *Checker) targetReady(ctx context.Context, rt ports.Runtime, t Target, probes map[string]*health.Tracker, restarts map[string]int) (bool, ports.WorkloadStatus, error) {
	st, err := rt.GetWorkload(ctx, t.Name)
	if err != nil {
		return false, st, err
	}
	// A container that keeps crashing is not slow to start: Docker restarts it, so it is
	// rarely seen exited, and waiting for the timeout only lengthens the outage.
	if base, seen := restarts[t.Name]; !seen {
		restarts[t.Name] = st.RestartCount
	} else if n := st.RestartCount - base; n >= health.RestartLimit {
		return false, st, fmt.Errorf("workload %s keeps restarting (%d restarts, last exit code %d)", t.Name, n, st.ExitCode)
	}
	switch {
	case st.State == ports.StateExited || st.State == "dead":
		return false, st, fmt.Errorf("workload %s exited with code %d before becoming ready", t.Name, st.ExitCode)
	case st.Health == ports.HealthUnhealthy:
		return false, st, fmt.Errorf("workload %s is unhealthy", t.Name)
	case st.State == ports.StateRunning && kargaProbes(t.Spec):
		ready, err := c.checkTarget(ctx, st, t.Spec, probes, t.Name)
		return ready, st, err
	case st.State == ports.StateRunning && (st.Health == ports.HealthHealthy || st.Health == ports.HealthNone):
		return true, st, nil
	}
	return false, st, nil
}

// reportWaiting says what each pending target waits for: its check's last error, its health, or
// its start.
func reportWaiting(ctx context.Context, pending []Target, probes map[string]*health.Tracker, last ports.WorkloadStatus, start time.Time) {
	for _, t := range pending {
		why := "starting"
		if tr := probes[t.Name]; tr != nil && tr.LastErr != nil {
			why = tr.LastErr.Error()
		} else if t.Name == last.Name && last.Health != "" && last.Health != ports.HealthNone {
			why = "health " + last.Health
		}
		progress.Report(ctx, "Workload", t.Name, progress.PhaseWait, "waiting for %s to be ready (%s, %s)", t.Name, why, time.Since(start).Round(time.Second))
	}
}

func targetNames(ts []Target) []string {
	var out []string
	for _, t := range ts {
		out = append(out, t.Name)
	}
	return out
}

// checkTarget runs target name's karga check when one is due, and leaves the verdict to its
// health.Tracker.
func (c *Checker) checkTarget(ctx context.Context, st ports.WorkloadStatus, s *resource.WorkloadSpec, probes map[string]*health.Tracker, name string) (bool, error) {
	hc := s.HealthCheck
	now := time.Now()
	tr := probes[name]
	if tr == nil {
		tr = health.NewTracker(now)
		probes[name] = tr
	}
	if !tr.Due(hc, now) {
		return false, nil
	}
	addr, err := c.address(st, s)
	if err != nil {
		return false, err
	}
	switch tr.Record(hc, now, c.check(ctx, hc, addr)) {
	case health.Healthy:
		return true, nil
	case health.Unhealthy:
		return false, fmt.Errorf("workload %s is unhealthy: %s check on %s failed %d times: %w", name, hc.Type, addr, tr.Failures, tr.LastErr)
	case health.Pending:
	}
	return false, nil
}
