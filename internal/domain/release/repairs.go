package release

import (
	"slices"
	"sync"
	"time"
)

// Repair backoff: the first pause, the longest, and how many failures within RepairWindow make karga
// give up.
const (
	RepairFirstDelay = 10 * time.Second
	RepairMaxDelay   = 5 * time.Minute
	RepairWindow     = 10 * time.Minute
	RepairMaxFails   = 5
)

type repair struct {
	failures []time.Time
	delay    time.Duration
	next     time.Time
	lastErr  string
	probes   int       // consecutive failed tcp/http checks
	fixed    time.Time // the last repair that succeeded
}

// RepairKey names what a repair is for: a release and, in it, "Kind/name" or "gateway".
type RepairKey struct{ Release, What string }

// RepairHistory is the reconciler's memory of its repairs, per release, then per what; it lives as
// long as the server. It decides when a repair may run again: each backs off (10s doubling to 5m),
// and after 5 failures in 10 minutes karga gives up on it until the user acts on the release.
type RepairHistory struct {
	mu sync.Mutex
	m  map[string]map[string]*repair
}

func (r *RepairHistory) get(key RepairKey) *repair {
	if r.m == nil {
		r.m = map[string]map[string]*repair{}
	}
	if r.m[key.Release] == nil {
		r.m[key.Release] = map[string]*repair{}
	}
	if r.m[key.Release][key.What] == nil {
		r.m[key.Release][key.What] = &repair{}
	}
	return r.m[key.Release][key.What]
}

// Reset forgets the failures of a release (the user acted on it).
func (r *RepairHistory) Reset(rel string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.m, rel)
}

func (r *RepairHistory) recent(p *repair, now time.Time) int {
	n := 0
	for _, t := range p.failures {
		if now.Sub(t) < RepairWindow {
			n++
		}
	}
	return n
}

// Allowed says whether key may be repaired now, and whether karga gave up on it.
func (r *RepairHistory) Allowed(key RepairKey, now time.Time) (ok, gaveUp bool, lastErr string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.get(key)
	if r.recent(p, now) >= RepairMaxFails {
		return false, true, p.lastErr
	}
	return !now.Before(p.next), false, ""
}

// Done records how a repair of key ended at now: a success resets its probes and pause (Relapsed
// counts it as failed if it does not stay up), a failure counts and pauses it longer.
func (r *RepairHistory) Done(key RepairKey, now time.Time, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.get(key)
	if err == nil {
		// The pause keeps growing until it stays repaired (relapsed): a container that crashes
		// again at once is not restarted in a loop.
		p.next, p.probes, p.fixed = time.Time{}, 0, now
		return
	}
	r.fail(p, now, err.Error())
}

// fail counts a failure of p at now and pauses its next repair longer.
func (r *RepairHistory) fail(p *repair, now time.Time, why string) {
	p.failures = append(slices.DeleteFunc(p.failures, func(t time.Time) bool { return now.Sub(t) >= RepairWindow }), now)
	p.delay = min(max(2*p.delay, RepairFirstDelay), RepairMaxDelay)
	p.next, p.lastErr = now.Add(p.delay), why
}

// Relapsed is called when key needs a repair again: within RepairWindow of the last one that
// succeeded, that one counts as failed (it did not stay up), so a crash loop backs off and is given
// up on; later, the pause starts over.
func (r *RepairHistory) Relapsed(key RepairKey, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.get(key)
	switch {
	case p.fixed.IsZero():
	case now.Sub(p.fixed) < RepairWindow:
		r.fail(p, now, "it was gone or stopped again within "+RepairWindow.String()+" of its last repair")
	default:
		p.delay = 0
	}
	p.fixed = time.Time{}
}

// ProbeFailed counts a failed tcp/http check and says whether retries is reached.
func (r *RepairHistory) ProbeFailed(key RepairKey, retries int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.get(key)
	p.probes++
	return p.probes >= retries
}

// ProbeOK resets the failed checks of key.
func (r *RepairHistory) ProbeOK(key RepairKey) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.get(key).probes = 0
}

// Next is the earliest time a repair of rel that is waiting out its backoff may run again (zero if none).
func (r *RepairHistory) Next(rel string, now time.Time) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	var at time.Time
	for _, p := range r.m[rel] {
		if !p.next.After(now) || r.recent(p, now) >= RepairMaxFails {
			continue
		}
		if at.IsZero() || p.next.Before(at) {
			at = p.next
		}
	}
	return at
}

// GaveUp lists what karga stopped repairing in a release.
func (r *RepairHistory) GaveUp(rel string, now time.Time) map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]string{}
	for what, p := range r.m[rel] {
		if r.recent(p, now) >= RepairMaxFails {
			out[what] = p.lastErr
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
