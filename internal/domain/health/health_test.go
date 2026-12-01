package health

import (
	"errors"
	"testing"
	"time"

	"github.com/hasankaradmir/karga-sdk/resource"
)

func TestDefaults(t *testing.T) {
	hc := &resource.HealthCheck{}
	if Retries(hc) != 3 || Interval(hc) != 2*time.Second || StartPeriod(hc) != 0 || Timeout(hc) != 2*time.Second {
		t.Errorf("defaults: %d %s %s %s", Retries(hc), Interval(hc), StartPeriod(hc), Timeout(hc))
	}
	hc = &resource.HealthCheck{Retries: 5, Interval: "3s", StartPeriod: "10s", Timeout: "bad"}
	if Retries(hc) != 5 || Interval(hc) != 3*time.Second || StartPeriod(hc) != 10*time.Second || Timeout(hc) != 2*time.Second {
		t.Errorf("set: %d %s %s %s", Retries(hc), Interval(hc), StartPeriod(hc), Timeout(hc))
	}
}

// A check is due at once, then an interval after the last one that was due.
func TestDue(t *testing.T) {
	hc := &resource.HealthCheck{Interval: "2s"}
	t0 := time.Unix(1000, 0)
	tr := NewTracker(t0)
	for _, c := range []struct {
		at   time.Duration
		want bool
	}{{0, true}, {time.Second, false}, {2 * time.Second, true}, {3 * time.Second, false}, {5 * time.Second, true}} {
		if got := tr.Due(hc, t0.Add(c.at)); got != c.want {
			t.Errorf("Due at +%s = %v", c.at, got)
		}
	}
}

func TestRecord(t *testing.T) {
	fail := errors.New("refused")
	t0 := time.Unix(1000, 0)
	type check struct {
		at   time.Duration
		err  error
		want Verdict
	}
	for _, c := range []struct {
		name   string
		hc     *resource.HealthCheck
		checks []check
		fails  int
	}{
		{"the third failure is unhealthy", &resource.HealthCheck{}, []check{{0, fail, Pending}, {2 * time.Second, fail, Pending}, {4 * time.Second, fail, Unhealthy}}, 3},
		{"failures in the start period do not count", &resource.HealthCheck{StartPeriod: "5s", Retries: 1},
			[]check{{0, fail, Pending}, {4 * time.Second, fail, Pending}, {5 * time.Second, fail, Unhealthy}}, 1},
		{"a pass is healthy", &resource.HealthCheck{}, []check{{0, fail, Pending}, {2 * time.Second, nil, Healthy}}, 1},
		{"a pass does not reset the failures", &resource.HealthCheck{}, []check{{0, fail, Pending}, {1, nil, Healthy}, {2, fail, Pending}, {3, fail, Unhealthy}}, 3},
	} {
		tr := NewTracker(t0)
		for i, k := range c.checks {
			if got := tr.Record(c.hc, t0.Add(k.at), k.err); got != k.want {
				t.Errorf("%s: check %d = %v, want %v", c.name, i, got, k.want)
			}
			if tr.LastErr != k.err {
				t.Errorf("%s: check %d: LastErr %v", c.name, i, tr.LastErr)
			}
		}
		if tr.Failures != c.fails {
			t.Errorf("%s: Failures = %d, want %d", c.name, tr.Failures, c.fails)
		}
	}
}
