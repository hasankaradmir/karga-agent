package deployment

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/application/gateway"
	"github.com/hasankaradmir/karga-agent/internal/application/platform"
	"github.com/hasankaradmir/karga-agent/internal/application/progress"
	"github.com/hasankaradmir/karga-agent/internal/application/releaseproxy"
	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// run is one Execute: its request, what the phases learned so far, and whether it disrupted what
// was running (stopped, removed or created a workload, a proxy, the gateway's routes).
type run struct {
	e   *Env
	rt  ports.Runtime
	req ExecRequest

	svcs  releaseproxy.Services
	paths map[planning.Key]string // materialized Config and Secret files
	owned map[string]bool

	disrupted bool
	down      []string          // workloads whose replaced container's successor did not get ready
	changed   []planning.Change // recreated workloads; changed[:waited] are ready
	waited    int
	proxyDone bool
	waitAll   bool // the proxy changed: every workload behind it is waited for
}

// report records the outcome of a change's step and wraps its error with the change.
func (r *run) report(ctx context.Context, c planning.Change, action string, err error) error {
	st := release.Step{Kind: c.Kind, Name: c.Name, Action: action, Status: release.StepDone}
	switch {
	case err != nil:
		st.Status, st.Error = release.StepFailed, err.Error()
		progress.Report(ctx, c.Kind, c.Name, progress.PhaseFailed, "%s: %v", action, err)
	case r.pending(c):
		// A recreated workload is done once it is ready: waitChanged says so.
		progress.Report(ctx, c.Kind, c.Name, progress.PhaseStart, "%s started", action)
	default:
		progress.Report(ctx, c.Kind, c.Name, progress.PhaseDone, "%s", action)
	}
	if serr := r.req.OnStep(c, st); serr != nil {
		return errors.Join(err, serr)
	}
	if err != nil {
		return fmt.Errorf("%s %q: %w", c.Kind, c.Name, err)
	}
	return nil
}

// reporter is report bound to ctx, for helpers that report several changes.
func (r *run) reporter(ctx context.Context) func(planning.Change, string, error) error {
	return func(c planning.Change, action string, err error) error { return r.report(ctx, c, action, err) }
}

// prepare checks the plan can run and gets everything it needs before anything running changes:
// pre-flight, the Config and Secret files, the images, the release's objects.
func (r *run) prepare(ctx context.Context) error {
	info, err := r.rt.Info(ctx)
	if err != nil {
		return err
	}
	if err := r.e.preflightLocked(ctx, r.rt, info, r.req); err != nil {
		return err
	}
	if r.paths, err = r.e.materials.Materialize(r.req.Release, r.req.Revision, r.req.Resources); err != nil {
		return err
	}
	r.svcs = releaseproxy.ServicesOf(r.req.Resources)
	for _, c := range r.req.Plan.Changes {
		if c.Action != planning.ActionCreate && c.Action != planning.ActionUpdate {
			continue
		}
		if w, ok := workloadOf(c); ok {
			progress.Report(ctx, c.Kind, c.Name, progress.PhasePull, "image %s (%s)", w.Image, w.PullPolicy)
			if err := r.pull(ctx, c.Kind, c.Name, w.Image, w.PullPolicy); err != nil {
				return fmt.Errorf("%s %q: %w", c.Kind, c.Name, err)
			}
		}
		if c.Kind == planning.KindProxy {
			if err := r.pull(ctx, c.Kind, c.Name, c.Proxy.Image, "if-not-present"); err != nil {
				return fmt.Errorf("%s %q: %w", c.Kind, c.Name, err)
			}
		}
	}
	if len(r.svcs.Published()) > 0 {
		if err := r.pull(ctx, "Gateway", gateway.ContainerName, r.e.platform.Proxies.Container().Image, "if-not-present"); err != nil {
			return fmt.Errorf("gateway: %w", err)
		}
	}
	r.owned, err = managedObjects(ctx, r.rt, r.req.Release)
	return err
}

// removeWorkloads removes the workloads the plan deletes.
func (r *run) removeWorkloads(ctx context.Context) error {
	for _, c := range r.req.Plan.Changes {
		if c.Action == planning.ActionDelete && c.Kind == resource.KindWorkload {
			r.disrupted = true
			if err := r.report(ctx, c, planning.ActionDelete, ports.RemoveWorkload(ctx, r.rt, c.Applied.RuntimeName)); err != nil {
				return err
			}
		}
	}
	return nil
}

// removeProxies removes proxies that go away or are recreated: they release the workloads'
// aliases first.
func (r *run) removeProxies(ctx context.Context) error {
	for _, c := range r.req.Plan.Changes {
		if c.Kind == planning.KindProxy && (c.Action == planning.ActionDelete || c.Strategy == planning.ProxyRecreate) {
			r.disrupted = true
			if err := r.report(ctx, c, planning.ActionDelete, r.e.proxies.Remove(ctx, r.rt, r.req.Release, c, c.Action == planning.ActionDelete)); err != nil {
				return err
			}
		}
	}
	return nil
}

// pull makes image available; while Docker pulls it, every WaitEvery it reports how far it got.
func (r *run) pull(ctx context.Context, kind resource.Kind, name, image, policy string) error {
	var current, total atomic.Int64
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		start := time.Now()
		tick := time.NewTicker(r.e.waitEvery())
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				took := time.Since(start).Round(time.Second)
				if t := total.Load(); t > 0 {
					progress.Report(ctx, kind, name, progress.PhasePull, "pulling %s: %s/%s (%s)", image, bytesOf(current.Load()), bytesOf(t), took)
				} else {
					progress.Report(ctx, kind, name, progress.PhasePull, "pulling %s (%s)", image, took)
				}
			}
		}
	})
	if r.req.PullTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.req.PullTimeout)
		defer cancel()
	}
	err := r.rt.EnsureImage(ctx, image, policy, func(c, t int64) { current.Store(c); total.Store(t) })
	close(done)
	wg.Wait() // no progress event after this returns
	return err
}

// bytesOf writes n bytes as Docker does: kB, MB or GB (powers of 1000).
func bytesOf(n int64) string {
	switch {
	case n >= 1e9:
		return fmt.Sprintf("%.1fGB", float64(n)/1e9)
	case n >= 1e6:
		return fmt.Sprintf("%.0fMB", float64(n)/1e6)
	default:
		return fmt.Sprintf("%.0fkB", float64(n)/1e3)
	}
}

// pending reports whether c is a recreated workload not waited for yet.
func (r *run) pending(c planning.Change) bool {
	return slices.ContainsFunc(r.changed[r.waited:], func(w planning.Change) bool { return w.Kind == c.Kind && w.Name == c.Name })
}

// waitPending waits for the recreated workloads not waited for yet.
func (r *run) waitPending(ctx context.Context) error {
	if r.waited == len(r.changed) {
		return nil
	}
	down, err := r.e.waitChanged(ctx, r.rt, r.req.Release, r.changed[r.waited:], r.req.Timeout, r.reporter(ctx))
	r.waited = len(r.changed)
	r.down = append(r.down, down...)
	return err
}

// proxyUp starts or changes the release proxy, once: after the workloads before it are ready,
// pointing at what runs now (at the end, or before the first workload that depends on a Service).
func (r *run) proxyUp(ctx context.Context) error {
	if r.proxyDone {
		return nil
	}
	r.proxyDone = true
	for _, c := range r.req.Plan.Changes {
		if c.Kind != planning.KindProxy || (c.Action != planning.ActionCreate && c.Action != planning.ActionUpdate) {
			continue
		}
		r.disrupted, r.waitAll = true, true
		if c.Strategy == planning.ProxyReplace {
			progress.Report(ctx, c.Kind, c.Name, progress.PhaseCreate, "starting %s next to %s", c.RuntimeName, c.Applied.RuntimeName)
		}
		if err := r.report(ctx, c, c.Action, r.e.proxies.Create(ctx, r.rt, r.req.proxyRequest(), c, r.svcs, r.owned)); err != nil {
			return err
		}
	}
	return nil
}

// proxy is the release proxy that serves now: until proxyUp, the one that ran before the plan.
func (r *run) proxy() string {
	for _, c := range r.req.Plan.Changes {
		if c.Kind == planning.KindProxy && c.Action != planning.ActionDelete {
			if !r.proxyDone && c.Applied != nil {
				return c.Applied.RuntimeName
			}
			return c.RuntimeName
		}
	}
	return ""
}

// retireProxy drains and removes the proxy a replaced one took over from, once the gateway routes
// to the new one: in the release's networks both answer to the Services' names until then.
func (r *run) retireProxy(ctx context.Context) error {
	for _, c := range r.req.Plan.Changes {
		if c.Kind != planning.KindProxy || c.Strategy != planning.ProxyReplace {
			continue
		}
		old := c.Applied.RuntimeName
		progress.Report(ctx, c.Kind, c.Name, progress.PhaseDrain, "waiting up to %s for connections to %s to finish", platform.ProxyDrainTimeout, old)
		if done, err := r.e.platform.Proxies.Drain(ctx, r.e.ProxyAdminDir(r.req.Release, old), true, platform.ProxyDrainTimeout); err != nil || !done {
			progress.Report(ctx, c.Kind, c.Name, progress.PhaseDrain, "%s still had connections (%v); they are closed", old, err)
		}
		progress.Report(ctx, c.Kind, c.Name, progress.PhaseStop, "stopping %s", old)
		if err := r.e.proxies.Remove(ctx, r.rt, r.req.Release, c, false); err != nil {
			return fmt.Errorf("%s %q: %w", c.Kind, c.Name, err)
		}
	}
	return nil
}

// otherChange is the failure of a change a dependency waited for, not of the dependent workload.
type otherChange struct{ error }

func (o otherChange) Unwrap() error { return o.error }

// dependencies waits until the Services workload c depends on are ready behind the proxy.
func (r *run) dependencies(ctx context.Context, c planning.Change, w *resource.WorkloadSpec) error {
	if len(w.DependsOn) == 0 {
		return nil
	}
	if err := r.waitPending(ctx); err != nil {
		return otherChange{err}
	}
	if err := r.proxyUp(ctx); err != nil {
		return err
	}
	if err := r.e.proxies.Write(ctx, r.rt, r.req.Release, r.req.Plan, r.svcs, nil); err != nil {
		return err
	}
	progress.Report(ctx, c.Kind, c.Name, progress.PhaseWait, "waiting for %s", strings.Join(w.DependsOn, ", "))
	want := map[string]string{}
	for _, d := range w.DependsOn {
		if dep := r.svcs.Service(d); dep != nil {
			rev, err := releaseproxy.RevisionOf(ctx, r.rt, r.req.Plan.Containers(dep.Workload))
			if err != nil {
				return fmt.Errorf("%s %q depends on service %s, whose workload %s does not run: %w", c.Kind, c.Name, d, dep.Workload, err)
			}
			maps.Copy(want, releaseproxy.Want(r.svcs, dep.Workload, planning.BackendAlias(dep.Workload, rev)))
		}
	}
	return platform.EnvoyErr(ctx, r.rt, r.proxy(), r.e.platform.Proxies.WaitReady(ctx, r.e.ProxyAdminDir(r.req.Release, r.proxy()), want, r.req.Timeout))
}

// apply creates and updates what the plan creates and updates, in order.
func (r *run) apply(ctx context.Context) error {
	for _, c := range r.req.Plan.Changes {
		if c.Kind == planning.KindProxy || (c.Action != planning.ActionCreate && c.Action != planning.ActionUpdate) {
			continue
		}
		if err := r.applyOne(ctx, c); err != nil {
			return err
		}
	}
	return nil
}

func (r *run) applyOne(ctx context.Context, c planning.Change) error {
	if w, ok := workloadOf(c); ok {
		if err := r.dependencies(ctx, c, w); err != nil {
			if o, ok := errors.AsType[otherChange](err); ok {
				return o.error // a workload c waited for failed: the error names it, not c
			}
			return fmt.Errorf("%s %q: %w", c.Kind, c.Name, err)
		}
	}
	name := release.RuntimeName(r.req.Release, c.Name)
	lbl := ports.ManagedLabels(r.req.Release, r.req.Revision, c.Kind, c.Name)
	var err error
	switch s := c.Resource.Spec.(type) {
	case *resource.NetworkSpec:
		err = ownedOK(r.owned, ports.ObjectNetwork, name,
			r.e.createNetwork(ctx, r.rt, ports.NetworkRequest{Name: name, Labels: lbl, Driver: s.Driver, Internal: s.Internal}))
	case *resource.VolumeSpec:
		err = ownedOK(r.owned, ports.ObjectVolume, name, r.rt.CreateVolume(ctx, VolumeRequest(r.req.Release, r.req.Revision, c.Name, s)))
	case *resource.WorkloadSpec:
		lbl[ports.LabelDigest] = c.Digest
		if c.Action == planning.ActionUpdate && c.Strategy == resource.StrategyReplace {
			touched, rerr := r.replaceWorkload(ctx, c, s, lbl)
			r.disrupted = r.disrupted || touched
			if rerr != nil && !touched {
				_ = r.req.OnStep(c, release.Step{Kind: c.Kind, Name: c.Name, Action: c.Action, Status: release.StepKept, Error: rerr.Error()})
				err := fmt.Errorf("%s %q: %w (the previous container is still running)", c.Kind, c.Name, rerr)
				// Workloads recreated earlier in this plan are waited for like on success: ones that do not
				// become ready are stopped and reported failed, so the next plan recreates them.
				return errors.Join(err, r.waitPending(ctx))
			}
			err = rerr
			break
		}
		r.disrupted = true
		err = r.recreateWorkload(ctx, c, s, lbl)
		r.changed = append(r.changed, c)
		if err == nil {
			err = r.routeRecreated(ctx, c)
		}
	}
	// Config and Secret have no runtime object: they were materialized in prepare.
	return r.report(ctx, c, c.Action, err)
}

// routeRecreated points the release proxy at a recreated workload as soon as it runs: no other
// container serves it, and its alias is its revision's, which the proxy may not route to yet (an
// upgrade that left the workload as it was kept the old one). Waiting for its health check left its
// Services unreachable all that time, and for good when it did not get ready. A plan that changes the
// proxy itself routes once it is up (proxyUp).
func (r *run) routeRecreated(ctx context.Context, c planning.Change) error {
	used := len(r.svcs.Targeting(c.Name)) > 0
	if !used || slices.ContainsFunc(r.req.Plan.Changes, func(p planning.Change) bool {
		return p.Kind == planning.KindProxy && (p.Action == planning.ActionCreate || p.Action == planning.ActionUpdate)
	}) {
		return nil
	}
	return r.e.proxies.Write(ctx, r.rt, r.req.Release, r.req.Plan, r.svcs, nil)
}

// routeProxy points the release proxy at what runs now and waits until it routes there.
func (r *run) routeProxy(ctx context.Context) error {
	if r.svcs.Empty() {
		return nil
	}
	if err := r.e.proxies.Write(ctx, r.rt, r.req.Release, r.req.Plan, r.svcs, nil); err != nil {
		return err
	}
	want := map[string]string{}
	for _, c := range r.req.Plan.Changes {
		changedService := c.Kind == resource.KindService && c.Action != planning.ActionUnchanged && c.Action != planning.ActionDelete
		if r.svcs.Behind(c.Name) && c.Kind == resource.KindWorkload && (r.waitAll || c.Action != planning.ActionUnchanged) {
			if rev, err := releaseproxy.RevisionOf(ctx, r.rt, r.req.Plan.Containers(c.Name)); err == nil {
				maps.Copy(want, releaseproxy.Want(r.svcs, c.Name, planning.BackendAlias(c.Name, rev)))
			}
		}
		if s := r.svcs.Service(c.Name); changedService && s != nil {
			if rev, err := releaseproxy.RevisionOf(ctx, r.rt, r.req.Plan.Containers(s.Workload)); err == nil {
				maps.Copy(want, releaseproxy.Want(r.svcs, s.Workload, planning.BackendAlias(s.Workload, rev)))
			}
		}
	}
	if len(want) == 0 {
		return nil
	}
	return platform.EnvoyErr(ctx, r.rt, r.proxy(), r.e.platform.Proxies.WaitReady(ctx, r.e.ProxyAdminDir(r.req.Release, r.proxy()), want, platform.ProxyReadyTimeout))
}

// expose updates what the gateway routes to the release and waits until it routes so.
func (r *run) expose(ctx context.Context) error {
	if !r.e.platform.Supported() {
		return nil
	}
	progress.Report(ctx, "Gateway", gateway.ContainerName, progress.PhaseSwitch, "updating the host gateway")
	gw := r.e.gateway(r.rt)
	targets, undo, err := gw.Expose(ctx, r.req.Release, r.proxy(), r.req.Resources, releaseproxy.Routes(r.svcs, r.paths))
	if err == nil {
		err = gw.Wait(ctx, r.req.Release, targets)
		if name, nerr := gw.Current(ctx); nerr == nil {
			err = platform.EnvoyErr(ctx, r.rt, name, err)
		}
		if err != nil {
			// What the gateway refused does not stay to be applied again by every later sync.
			err = errors.Join(err, undo(context.WithoutCancel(ctx)))
		}
	}
	if err != nil {
		r.disrupted = true
		return fmt.Errorf("gateway: %w", err)
	}
	return nil
}

// deleteRemoved deletes the networks and volumes (retention: delete) the plan removes, last first.
func (r *run) deleteRemoved(ctx context.Context) error {
	for _, c := range slices.Backward(r.req.Plan.Changes) {
		if c.Action != planning.ActionDelete || c.Kind == resource.KindWorkload || c.Kind == planning.KindProxy {
			continue
		}
		var err error
		switch c.Kind {
		case resource.KindNetwork:
			r.disrupted = true
			err = r.rt.DeleteNetwork(ctx, c.Applied.RuntimeName)
		case resource.KindVolume:
			if planning.VolumeRetention(c.Applied.Spec) == "delete" {
				r.disrupted = true
				err = r.rt.DeleteVolume(ctx, c.Applied.RuntimeName)
			}
		default: // Configs, Secrets and Services have no runtime object of their own to delete
		}
		if err := r.report(ctx, c, planning.ActionDelete, err); err != nil {
			return err
		}
	}
	return nil
}
