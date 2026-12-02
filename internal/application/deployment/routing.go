// The routing steps of an Execute: the release proxy removed or recreated first, started once what
// it routes to is ready and pointed at what runs now; the gateway then; the replaced proxy drained last.

package deployment

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/application/gateway"
	"github.com/hasankaradmir/karga-agent/internal/application/platform"
	"github.com/hasankaradmir/karga-agent/internal/application/progress"
	"github.com/hasankaradmir/karga-agent/internal/application/releaseproxy"
	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
)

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

// routedWorkload is the workload whose routes the proxy must serve after change c: a changed
// workload behind a Service (every one when the proxy changed), or the workload of a changed Service.
func (r *run) routedWorkload(c planning.Change) string {
	if r.svcs.Behind(c.Name) && c.Kind == resource.KindWorkload && (r.waitAll || c.Action != planning.ActionUnchanged) {
		return c.Name
	}
	changedService := c.Kind == resource.KindService && c.Action != planning.ActionUnchanged && c.Action != planning.ActionDelete
	if s := r.svcs.Service(c.Name); changedService && s != nil {
		return s.Workload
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
		if w := r.routedWorkload(c); w != "" {
			if rev, err := releaseproxy.RevisionOf(ctx, r.rt, r.req.Plan.Containers(w)); err == nil {
				maps.Copy(want, releaseproxy.Want(r.svcs, w, planning.BackendAlias(w, rev)))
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
