package deployment

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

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
	if err := r.pullImages(ctx); err != nil {
		return err
	}
	r.owned, err = managedObjects(ctx, r.rt, r.req.Release)
	return err
}

// pullImages pulls the images of the workloads and the proxy the plan creates or updates, and the
// gateway's when the release publishes a Service.
func (r *run) pullImages(ctx context.Context) error {
	for _, c := range r.req.Plan.Changes {
		if c.Action == planning.ActionCreate || c.Action == planning.ActionUpdate {
			if err := r.pullFor(ctx, c); err != nil {
				return fmt.Errorf("%s %q: %w", c.Kind, c.Name, err)
			}
		}
	}
	if len(r.svcs.Published()) > 0 {
		if err := r.pull(ctx, "Gateway", gateway.ContainerName, r.e.platform.Proxies.Container().Image, "if-not-present"); err != nil {
			return fmt.Errorf("gateway: %w", err)
		}
	}
	return nil
}

// pullFor pulls the image change c needs: its workload's, or the proxy's.
func (r *run) pullFor(ctx context.Context, c planning.Change) error {
	if w, ok := workloadOf(c); ok {
		progress.Report(ctx, c.Kind, c.Name, progress.PhasePull, "image %s (%s)", w.Image, w.PullPolicy)
		if err := r.pull(ctx, c.Kind, c.Name, w.Image, w.PullPolicy); err != nil {
			return err
		}
	}
	if c.Kind == planning.KindProxy {
		return r.pull(ctx, c.Kind, c.Name, c.Proxy.Image, "if-not-present")
	}
	return nil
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
		var final bool
		if final, err = r.applyWorkload(ctx, c, s, lbl); final {
			return err
		}
	}
	// Config and Secret have no runtime object: they were materialized in prepare.
	return r.report(ctx, c, c.Action, err)
}

// applyWorkload replaces workload c's container (strategy replace) or recreates it. final says err
// is the change's outcome already, reported: a replace that failed before touching anything keeps
// the previous container, and the workloads recreated earlier are waited for as on success.
func (r *run) applyWorkload(ctx context.Context, c planning.Change, s *resource.WorkloadSpec, lbl map[string]string) (final bool, err error) {
	lbl[ports.LabelDigest] = c.Digest
	if c.Action == planning.ActionUpdate && c.Strategy == resource.StrategyReplace {
		touched, rerr := r.replaceWorkload(ctx, c, s, lbl)
		r.disrupted = r.disrupted || touched
		if rerr != nil && !touched {
			_ = r.req.OnStep(c, release.Step{Kind: c.Kind, Name: c.Name, Action: c.Action, Status: release.StepKept, Error: rerr.Error()})
			err := fmt.Errorf("%s %q: %w (the previous container is still running)", c.Kind, c.Name, rerr)
			// Workloads recreated earlier in this plan are waited for like on success: ones that do not
			// become ready are stopped and reported failed, so the next plan recreates them.
			return true, errors.Join(err, r.waitPending(ctx))
		}
		return false, rerr
	}
	r.disrupted = true
	err = r.recreateWorkload(ctx, c, s, lbl)
	r.changed = append(r.changed, c)
	if err == nil {
		err = r.routeRecreated(ctx, c)
	}
	return false, err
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
