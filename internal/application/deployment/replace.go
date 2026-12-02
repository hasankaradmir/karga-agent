package deployment

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/application/platform"
	"github.com/hasankaradmir/karga-agent/internal/application/progress"
	"github.com/hasankaradmir/karga-agent/internal/application/readiness"
	"github.com/hasankaradmir/karga-agent/internal/application/releaseproxy"
	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// recreateWorkload recreates a workload: the old container goes first, so ports and names are free.
// Its anonymous volumes (image VOLUME paths no Volume covers) move to the new container, as docker
// compose does, so their data survives the update.
func (r *run) recreateWorkload(ctx context.Context, c planning.Change, s *resource.WorkloadSpec, lbl map[string]string) error {
	name := c.RuntimeName
	wr, err := r.e.workloadRequest(r.req.Release, c.Name, name, s, lbl, r.paths)
	if err != nil {
		return err
	}
	old, err := r.moveVolumes(ctx, c, &wr)
	if err != nil {
		return err
	}
	progress.Report(ctx, c.Kind, c.Name, progress.PhaseCreate, "creating %s", name)
	if err := r.createOwned(ctx, wr); err != nil {
		return err
	}
	if old != "" {
		progress.Report(ctx, c.Kind, c.Name, progress.PhaseStop, "stopping %s", old)
		if err := r.rt.StopWorkload(ctx, old, 0); err != nil && !errors.Is(err, ports.ErrNotFound) {
			return err
		}
	}
	err = r.rt.StartWorkload(ctx, name)
	if old != "" {
		err = errors.Join(err, r.rt.DeleteWorkload(ctx, old))
	}
	return err
}

// moveVolumes gives wr the anonymous volumes of the container c replaces and returns that container,
// to stop and delete once the new one is created; "" when there is none, or when it had wr's name:
// then it is gone already.
func (r *run) moveVolumes(ctx context.Context, c planning.Change, wr *ports.WorkloadRequest) (old string, err error) {
	if c.Applied != nil {
		old = c.Applied.RuntimeName
	}
	if old == wr.Name {
		// A repair of the same spec, or (rarely: 8 hex) a new digest with the old one's name: the
		// old container must go first.
		progress.Report(ctx, c.Kind, c.Name, progress.PhaseStop, "stopping and removing %s", old)
		wr.Mounts, err = takeOver(ctx, r.rt, old, wr.Mounts)
		return "", err
	}
	// The new container is created while the old one still runs: a spec Docker refuses leaves the
	// old one serving. Anonymous volumes move to it; only one of the two runs at a time.
	if old != "" {
		wr.Mounts, err = anonymousMounts(ctx, r.rt, old, wr.Mounts)
	}
	return old, err
}

// createOwned creates wr's container; one of that name left over from an interrupted operation of
// this release (it may hold the moved volumes) is taken over first.
func (r *run) createOwned(ctx context.Context, wr ports.WorkloadRequest) error {
	err := r.rt.CreateWorkload(ctx, wr)
	if errors.Is(err, ports.ErrConflict) && r.owned[ports.ObjectWorkload+"/"+wr.Name] {
		if wr.Mounts, err = takeOver(ctx, r.rt, wr.Name, wr.Mounts); err == nil {
			err = r.rt.CreateWorkload(ctx, wr)
		}
	}
	return err
}

// takeOver stops and deletes a container, keeping its anonymous volumes, and returns mounts with
// those volumes added at their paths (unless a mount already uses the path).
func takeOver(ctx context.Context, rt ports.Runtime, name string, mounts []ports.Mount) ([]ports.Mount, error) {
	st, err := rt.GetWorkload(ctx, name)
	if errors.Is(err, ports.ErrNotFound) {
		return mounts, nil
	}
	if err != nil {
		return mounts, err
	}
	if err := rt.StopWorkload(ctx, name, 0); err != nil && !errors.Is(err, ports.ErrNotFound) {
		return mounts, err
	}
	if err := rt.DeleteWorkload(ctx, name); err != nil {
		return mounts, err
	}
	return withAnonymous(st, mounts), nil
}

// anonymousMounts is withAnonymous for container name; a missing container adds none.
func anonymousMounts(ctx context.Context, rt ports.Runtime, name string, mounts []ports.Mount) ([]ports.Mount, error) {
	st, err := rt.GetWorkload(ctx, name)
	if errors.Is(err, ports.ErrNotFound) {
		return mounts, nil
	}
	if err != nil {
		return mounts, err
	}
	return withAnonymous(st, mounts), nil
}

// withAnonymous returns mounts with the anonymous volumes of st added at their paths (unless a
// mount already uses the path).
func withAnonymous(st ports.WorkloadStatus, mounts []ports.Mount) []ports.Mount {
	for _, a := range st.AnonymousVolumes {
		if !slices.ContainsFunc(mounts, func(m ports.Mount) bool { return m.Target == a.Target }) {
			mounts = append(mounts, ports.Mount{Type: ports.MountVolume, Source: a.Source, Target: a.Target})
		}
	}
	return mounts
}

// replaceWorkload updates a workload without downtime (ADR-0011): its clients reach it only
// through its Services, that is through the release proxy, so switching the proxy switches all of
// them, from the release's networks and through the gateway alike:
//  1. remove a leftover container of this release with the new name (an earlier attempt);
//  2. create the new container, named after its digest, with its revision's backend alias (nobody
//     resolves it yet), start it and wait until healthy; on failure stop it (kept for inspection)
//     and return untouched;
//  3. point the proxy at the new alias and wait until it routes there; on failure restore it;
//  4. wait until the proxy drained the old container (at most the drain timeout), stop it and
//     remove it. The new container keeps its name: nothing is renamed.
//
// A workload no Service targets receives no traffic: it is started next to the old one and the old
// one is stopped once the new one is healthy.
//
// touched reports whether anything that was serving traffic has been changed.
func (r *run) replaceWorkload(ctx context.Context, c planning.Change, s *resource.WorkloadSpec, lbl map[string]string) (touched bool, err error) {
	if err := r.startNext(ctx, c, s, lbl); err != nil {
		return false, err
	}
	if r.svcs.Behind(c.Name) {
		if touched, err := r.switchTraffic(ctx, c, s); err != nil {
			return touched, err
		}
	}
	old := c.Applied.RuntimeName
	progress.Report(ctx, c.Kind, c.Name, progress.PhaseStop, "stopping %s", old)
	if err := r.rt.StopWorkload(ctx, old, 0); err != nil && !errors.Is(err, ports.ErrNotFound) {
		return true, err
	}
	return true, ports.DeleteWorkload(ctx, r.rt, old)
}

// startNext starts workload c's new container next to the old one and waits until it is ready; one
// that does not get ready is stopped (kept for inspection). A leftover of an earlier attempt goes
// first.
func (r *run) startNext(ctx context.Context, c planning.Change, s *resource.WorkloadSpec, lbl map[string]string) error {
	next := c.RuntimeName
	if r.owned[ports.ObjectWorkload+"/"+next] {
		if err := ports.RemoveWorkload(ctx, r.rt, next); err != nil {
			return err
		}
	}
	wr, err := r.e.workloadRequest(r.req.Release, c.Name, next, s, lbl, r.paths)
	if err != nil {
		return err
	}
	progress.Report(ctx, c.Kind, c.Name, progress.PhaseCreate, "starting %s next to %s", next, c.Applied.RuntimeName)
	if err := r.rt.CreateWorkload(ctx, wr); err != nil {
		return err
	}
	if err := r.rt.StartWorkload(ctx, next); err != nil {
		return err
	}
	if _, err := r.e.ready.WaitReady(ctx, r.rt, []readiness.Target{{Name: next, Spec: s}}, r.req.Timeout); err != nil {
		return r.stopNext(ctx, next, err)
	}
	return nil
}

// stopNext stops the new container next after cause, and adds what stopping it failed with.
func (r *run) stopNext(ctx context.Context, next string, cause error) error {
	if serr := r.rt.StopWorkload(ctx, next, 0); serr != nil && !errors.Is(serr, ports.ErrNotFound) {
		return errors.Join(cause, serr)
	}
	return cause
}

// switchTraffic points the release proxy at workload c's new container, waits until it routes
// there, then until the old one drained. touched says traffic may have gone to the new one.
func (r *run) switchTraffic(ctx context.Context, c planning.Change, s *resource.WorkloadSpec) (touched bool, err error) {
	e, rt, req, svcs, proxy, next := r.e, r.rt, r.req, r.svcs, r.proxy(), c.RuntimeName
	_, drain := s.Strategy()
	progress.Report(ctx, c.Kind, c.Name, progress.PhaseSwitch, "switching traffic to %s", next)
	alias := planning.BackendAlias(c.Name, req.Revision)
	if err := e.proxies.Write(ctx, rt, req.Release, req.Plan, svcs, map[string]string{c.Name: alias}); err != nil {
		return false, r.stopNext(ctx, next, err)
	}
	if err := platform.EnvoyErr(ctx, rt, proxy, e.platform.Proxies.WaitReady(ctx, e.ProxyAdminDir(req.Release, proxy), releaseproxy.Want(svcs, c.Name, alias), platform.ProxyReadyTimeout)); err != nil {
		// The proxy may have routed to the new backend for a moment: count it as touched. The new
		// container stops first, so the proxy goes back to the old one, which still runs.
		err = r.stopNext(ctx, next, err)
		return true, errors.Join(err, e.proxies.Write(ctx, rt, req.Release, req.Plan, svcs, nil))
	}
	progress.Report(ctx, c.Kind, c.Name, progress.PhaseDrain, "waiting up to %s for connections to %s to finish", drain, c.Applied.RuntimeName)
	if _, err := e.platform.Proxies.WaitDrained(ctx, e.ProxyAdminDir(req.Release, proxy), releaseproxy.Clusters(svcs, c.Name), drain); err != nil {
		return true, fmt.Errorf("traffic already goes to %s, but whether connections to %s ended could not be checked, so %s keeps running: %w",
			next, c.Applied.RuntimeName, c.Applied.RuntimeName, err)
	}
	return true, nil
}

// RepairReplace repairs what an interrupted replace leaves behind, before the next plan is made:
// another container of a workload next to the one the state records. The one the proxy routes to
// is kept (the recorded one unless it had switched) and the other removed; a kept new one is
// returned with its own name and digest, so the plan sees what runs.
func (e *Env) RepairReplace(ctx context.Context, rt ports.Runtime, rel string, applied []release.AppliedResource) ([]release.AppliedResource, error) {
	objs, err := rt.ListManaged(ctx, rel)
	if err != nil {
		return nil, err
	}
	workloads, err := keepRouted(applied, objs, replacement{
		kind: resource.KindWorkload,
		mine: func(a release.AppliedResource, o ports.Object) bool {
			return o.Labels[ports.LabelKind] == string(resource.KindWorkload) && o.Labels[ports.LabelName] == a.Name
		},
		routed: func(a release.AppliedResource, o ports.Object) bool {
			return e.proxies.RoutedTo(ctx, rt, rel, a.Name, o.Name)
		},
		remove: func(name string) error { return ports.RemoveWorkload(ctx, rt, name) },
	})
	if err != nil {
		return nil, err
	}
	// An interrupted proxy replace leaves two proxies: the one the gateway routes to is kept.
	proxies, err := keepRouted(applied, objs, replacement{
		kind: planning.KindProxy,
		mine: func(_ release.AppliedResource, o ports.Object) bool {
			return o.Labels[ports.LabelKind] == planning.KindProxy
		},
		routed: func(_ release.AppliedResource, o ports.Object) bool { return e.proxies.GatewayRoutesTo(o) },
		remove: func(name string) error { return e.proxies.RemoveContainer(ctx, rt, rel, name) },
	})
	if err != nil {
		return nil, err
	}
	return append(workloads, proxies...), nil
}

// replacement says how RepairReplace settles the containers of one kind: which are an applied
// resource's, which one traffic goes to, and how one is removed.
type replacement struct {
	kind   resource.Kind
	mine   func(a release.AppliedResource, o ports.Object) bool
	routed func(a release.AppliedResource, o ports.Object) bool
	remove func(name string) error
}

// keepRouted settles, for each applied resource of r.kind, the containers an interrupted replace
// left: while the recorded one is what traffic goes to, the others go; once traffic went to
// another, the recorded one goes and that one is recorded. It returns the resources to record anew.
func keepRouted(applied []release.AppliedResource, objs []ports.Object, r replacement) ([]release.AppliedResource, error) {
	var repaired []release.AppliedResource
	for _, a := range applied {
		if a.Kind != r.kind {
			continue
		}
		recorded, others := classify(a, objs, r)
		settled, err := settle(a, recorded, others, r)
		if err != nil {
			return nil, err
		}
		repaired = append(repaired, settled...)
	}
	return repaired, nil
}

// classify tells whether the container recorded for a exists among objs, and lists a's others.
func classify(a release.AppliedResource, objs []ports.Object, r replacement) (recorded bool, others []ports.Object) {
	for _, o := range objs {
		switch {
		case o.Kind != ports.ObjectWorkload || !r.mine(a, o):
		case o.Name == a.RuntimeName:
			recorded = true
		default:
			others = append(others, o)
		}
	}
	return recorded, others
}

// settle removes each other container of a that traffic does not go to while a recorded one does;
// one traffic goes to (or any, with none recorded) is recorded instead, and the recorded one goes.
func settle(a release.AppliedResource, recorded bool, others []ports.Object, r replacement) ([]release.AppliedResource, error) {
	var repaired []release.AppliedResource
	for _, o := range others {
		if recorded && !r.routed(a, o) {
			if err := r.remove(o.Name); err != nil { // the old one still serves
				return nil, err
			}
			continue
		}
		if recorded {
			if err := r.remove(a.RuntimeName); err != nil { // traffic had switched
				return nil, err
			}
		}
		a.RuntimeName, a.Digest, recorded = o.Name, o.Labels[ports.LabelDigest], true
		repaired = append(repaired, a)
	}
	return repaired, nil
}
