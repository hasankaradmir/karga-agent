package releases

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/hasankaradmir/karga-sdk/packages"
	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/application/deployment"
	"github.com/hasankaradmir/karga-agent/internal/application/gateway"
	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// Reconciliation brings the runtime back to a release's current revision without changing the
// revision (ADR-0012): it never upgrades, rolls back or edits values; that is the user's.
//
//   - a workload, proxy, network or volume missing in the runtime, or a container created from another
//     spec (changed outside karga), is created again from the current revision;
//   - a stopped workload or proxy is started; one Docker reports unhealthy, or whose tcp/http check
//     failed `retries` times in a row, is restarted;
//   - the gateway is started again if something of the release is exposed.
//
// Releases that are paused, failed (the user decides how to go on) or busy with an operation are
// left alone. Each repair backs off (10s doubling to 5m); after 5 failures in 10 minutes karga gives
// up on it until the user acts on the release or runs karga reconcile.

// ReconcileOperation is the operation type of reconciliation.
const ReconcileOperation = release.OpReconcile

// repairTimeout bounds how long a repair waits for what it recreated: the loop repairs one release
// at a time, so one that does not come up must not hold up the others for long; it is tried again
// later, with growing pauses.
var repairTimeout = time.Minute

// repairPullTimeout bounds each image pull of a repair, for the same reason (SA-11): a registry
// that hangs would hold the loop for as long as the runtime's own limit (30 minutes).
var repairPullTimeout = 5 * time.Minute

// NextRepair is when a failed repair of release name may be tried again (zero if none waits): a
// loop that reacts to events only must come back then, as no event may follow.
func (s *Repairs) NextRepair(name string) time.Time { return s.repairs.Next(name, s.journal.Now()) }

// planned is one repair the observation found: do makes it, as one step named action. A recreate
// goes through the plan instead (recreate), which records its own steps.
type planned struct {
	key          release.RepairKey
	kind         resource.Kind
	name, action string
	do           func(ctx context.Context) error
	recreate     bool
	// failed is the applied state of a workload whose last apply failed (its digest is empty).
	failed *release.AppliedResource
	// limit bounds do (repairTimeout when zero): a hung step must not hold up the loop.
	limit time.Duration
}

// startRepair, restartRepair and syncGateway are repairs of one step.
func (s *Repairs) startRepair(container string) func(context.Context) error {
	return func(ctx context.Context) error { return s.runtime.StartWorkload(ctx, container) }
}

func (s *Repairs) restartRepair(container string) func(context.Context) error {
	return func(ctx context.Context) error {
		if err := s.runtime.StopWorkload(ctx, container, 0); err != nil {
			return err
		}
		return s.runtime.StartWorkload(ctx, container)
	}
}

func (s *Repairs) syncGateway(ctx context.Context) error {
	_, err := s.gateway.Sync(ctx)
	return err
}

// run does p within its limit.
func (p planned) run(ctx context.Context) error {
	limit := p.limit
	if limit == 0 {
		limit = repairTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	return p.do(ctx)
}

// lostVolume is the repair of a Volume gone from Docker: it fails, saying what the user can do.
func lostVolume(rel, vol string) func(context.Context) error {
	return func(context.Context) error {
		return fmt.Errorf("volume %s is missing in Docker, so its files are gone; karga does not create it empty on its own. "+
			"'karga reconcile %s --empty-volumes' creates it, then 'karga volume restore %s %s <backup>' puts a backup back", vol, rel, rel, vol)
	}
}

// Repair brings release name's runtime back to its current revision. force forgets earlier
// failures first (karga reconcile). A Volume missing in the runtime is not created: its files are
// gone, and its workloads would start empty (RepairEmptyVolumes does).
func (s *Repairs) Repair(ctx context.Context, name string, force bool) (*ReconcileResult, error) {
	return s.repair(ctx, name, force, false)
}

// RepairEmptyVolumes is a forced Repair that also creates the missing Volumes, empty (karga
// reconcile --empty-volumes).
func (s *Repairs) RepairEmptyVolumes(ctx context.Context, name string) (*ReconcileResult, error) {
	return s.repair(ctx, name, true, true)
}

func (s *Repairs) repair(ctx context.Context, name string, force, emptyVolumes bool) (*ReconcileResult, error) {
	// What is observed below is acted on: nothing else may change the release meanwhile. A busy
	// release is skipped; the command working on it leaves it as it should be.
	unlock, err := s.journal.Locks.TryLock(name)
	if errors.Is(err, ErrLocked) {
		return &ReconcileResult{Release: name, Skipped: SkippedBusy}, nil
	}
	if err != nil {
		return nil, err
	}
	defer unlock()
	rel, err := s.journal.Store.GetRelease(ctx, name)
	if err != nil {
		return nil, err
	}
	res := &ReconcileResult{Release: name}
	if force {
		s.repairs.Reset(name)
	}
	if res.Skipped, err = s.skipReason(ctx, rel); err != nil || res.Skipped != "" {
		if err != nil {
			return nil, err
		}
		return res, nil
	}
	applied, err := s.journal.Store.ListResources(ctx, name)
	if err != nil {
		return nil, err
	}
	present, err := existing(ctx, s.runtime, name, applied)
	if err != nil {
		return nil, err
	}
	todo := s.diagnose(ctx, name, applied, present, emptyVolumes)
	res.GaveUp = s.repairs.GaveUp(name, s.journal.Now())
	if len(todo) == 0 {
		return res, nil
	}
	op, err := s.journal.Begin(ctx, name, ReconcileOperation, rel.CurrentRevision, false, release.Options{})
	if err != nil {
		if errors.Is(err, ErrInterrupted) { // the lock is held (tryLock above): begin cannot be locked out
			res.Skipped = "an interrupted operation waits to be resumed"
			return res, nil
		}
		return nil, err
	}
	err = s.act(ctx, &op, rel, present, todo, res)
	s.journal.Finish(ctx, op, err)
	res.GaveUp = s.repairs.GaveUp(name, s.journal.Now())
	return res, nil
}

// skipReason says why rel is not repaired now ("" if it is): paused, not deployed, or an
// operation running on it.
func (s *Repairs) skipReason(ctx context.Context, rel release.Release) (string, error) {
	s.journal.RecordUnfinished(ctx, rel.Name)
	why := rel.Unreconcilable()
	if _, err := s.journal.Store.RunningOperation(ctx, rel.Name); err == nil {
		why = "an operation is running"
	} else if !errors.Is(err, ports.ErrNotFound) {
		return "", err
	}
	return why, nil
}

// diagnose compares what release name should run with what the runtime has and returns the repairs
// to make now: what is missing is recreated, a stopped or unhealthy container restarted, the
// gateway synced if an exposure has none. A missing Volume is not, unless emptyVolumes: its repair
// fails, and what is missing waits. Repairs waiting out their backoff, or given up on, are left out.
func (s *Repairs) diagnose(ctx context.Context, name string, applied, present []release.AppliedResource, emptyVolumes bool) []planned {
	now := s.journal.Now()
	var todo []planned
	add := func(p planned) {
		s.repairs.Relapsed(p.key, now)
		ok, gaveUp, _ := s.repairs.Allowed(p.key, now)
		if ok && !gaveUp {
			todo = append(todo, p)
		}
	}
	for _, p := range missing(name, applied, present, emptyVolumes) {
		add(p)
	}
	exposed := false
	for _, a := range present {
		if a.Kind == resource.KindService {
			if r, err := resource.DecodeStored(a.Spec); err == nil && len(r.Spec.(*resource.ServiceSpec).Expose) > 0 {
				exposed = true
			}
		}
		if p, ok := s.workloadRepair(ctx, name, a); ok {
			add(p)
		}
	}
	if exposed {
		if p, ok := s.gatewayRepair(ctx, name); ok {
			add(p)
		}
	}
	return todo
}

// missing is the repair of what is applied but gone from the runtime: the plan recreates it,
// except a lost volume, whose workloads (gone with it: Docker keeps a volume in use) wait for the
// user unless emptyVolumes.
func missing(name string, applied, present []release.AppliedResource, emptyVolumes bool) []planned {
	var create, lost []planned
	for _, a := range applied {
		if !slices.ContainsFunc(present, func(p release.AppliedResource) bool { return p.Kind == a.Kind && p.Name == a.Name }) {
			if a.Kind == resource.KindVolume && !emptyVolumes {
				lost = append(lost, planned{key: release.RepairKey{Release: name, What: string(a.Kind) + "/" + a.Name}, kind: a.Kind, name: a.Name, action: "create", do: lostVolume(name, a.Name)})
			}
			// Each missing resource backs off on its own; one plan recreates them all (act).
			create = append(create, planned{key: release.RepairKey{Release: name, What: string(a.Kind) + "/" + a.Name},
				kind: a.Kind, name: a.Name, action: "create", recreate: true})
		}
	}
	if len(lost) > 0 {
		return lost
	}
	return create
}

// workloadRepair is the repair of applied workload or proxy a, if it needs one: started when it
// does not run, restarted when unhealthy (Docker's healthcheck, or karga's probe failing again).
func (s *Repairs) workloadRepair(ctx context.Context, name string, a release.AppliedResource) (planned, bool) {
	if a.Kind != resource.KindWorkload && a.Kind != planning.KindProxy {
		return planned{}, false
	}
	key := release.RepairKey{Release: name, What: string(a.Kind) + "/" + a.Name}
	st, err := s.runtime.GetWorkload(ctx, a.RuntimeName)
	if err != nil {
		if !errors.Is(err, ports.ErrNotFound) { // a missing one is recreated by the plan
			s.journal.Log.Warn("reconcile: read workload", "release", name, "workload", a.RuntimeName, "error", err)
		}
		return planned{}, false
	}
	var failed *release.AppliedResource
	if a.Kind == resource.KindWorkload && a.Digest == "" {
		failed = &a
	}
	switch {
	case st.State != ports.StateRunning:
		return planned{key: key, kind: a.Kind, name: a.Name, action: "start", do: s.startRepair(a.RuntimeName), failed: failed}, true
	case st.Health == ports.HealthUnhealthy:
		return planned{key: key, kind: a.Kind, name: a.Name, action: "restart", do: s.restartRepair(a.RuntimeName), failed: failed}, true
	case a.Kind == resource.KindWorkload:
		r, err := resource.DecodeStored(a.Spec)
		w, ok := r.Spec.(*resource.WorkloadSpec)
		if err != nil || !ok || w.HealthCheck == nil || w.HealthCheck.Type == resource.HealthExec {
			return planned{}, false
		}
		if s.env.ProbeHealth(ctx, st, w) != ports.HealthUnhealthy {
			s.repairs.ProbeOK(key)
		} else if s.repairs.ProbeFailed(key, deployment.ProbeRetries(w.HealthCheck)) {
			return planned{key: key, kind: a.Kind, name: a.Name, action: "restart", do: s.restartRepair(a.RuntimeName), failed: failed}, true
		}
	}
	return planned{}, false
}

// gatewayRepair is the gateway's sync when a release exposes something and the gateway is
// missing or not running.
func (s *Repairs) gatewayRepair(ctx context.Context, name string) (planned, bool) {
	gw, err := s.gateway.Current(ctx)
	if err == nil {
		var st ports.WorkloadStatus
		if st, err = s.runtime.GetWorkload(ctx, gw); err == nil && st.State != ports.StateRunning {
			err = errors.New("not running")
		}
	}
	if err != nil {
		// A sync may pull the gateway's image.
		return planned{key: release.RepairKey{Release: name, What: "gateway"}, kind: "Gateway", name: gateway.ContainerName, action: "sync", do: s.syncGateway, limit: repairPullTimeout}, true
	}
	return planned{}, false
}

// act makes the repairs of todo as steps of op and returns their errors.
func (s *Repairs) act(ctx context.Context, op *release.Operation, rel release.Release, present []release.AppliedResource, todo []planned, res *ReconcileResult) error {
	rt := s.runtime
	var errs []error
	step := func(p planned, err error) {
		st := release.Step{Kind: p.kind, Name: p.name, Action: p.action, Status: release.StepDone}
		if err != nil {
			st.Status, st.Error = release.StepFailed, err.Error()
			errs = append(errs, fmt.Errorf("%s %s: %s: %w", p.kind, p.name, p.action, err))
		}
		res.Actions = append(res.Actions, st)
		op.Steps = append(op.Steps, st)
		s.repairs.Done(p.key, s.journal.Now(), err)
		if err == nil && p.failed != nil {
			s.healed(ctx, rt, rel.Name, *p.failed)
		}
	}
	recreated, rerr := false, error(nil)
	for _, p := range todo {
		if !p.recreate {
			step(p, p.run(ctx))
			continue
		}
		if !recreated { // one plan recreates everything missing; each resource records the result
			recreated = true
			var steps []release.Step
			steps, rerr = s.recreate(ctx, rt, op, rel, present)
			res.Actions = append(res.Actions, steps...)
			if rerr != nil {
				errs = append(errs, rerr)
			}
		}
		s.repairs.Done(p.key, s.journal.Now(), rerr)
	}
	return errors.Join(errs...)
}

// recreate creates what is missing from the current revision, through the same plan and executor as
// an upgrade, without a new revision. Only creates are applied: anything else that differs (a newer
// karga's defaults, for example) waits for the user's next upgrade.
func (s *Repairs) recreate(ctx context.Context, rt ports.Runtime, op *release.Operation, rel release.Release, present []release.AppliedResource) ([]release.Step, error) {
	rev, err := s.journal.Store.GetRevision(ctx, rel.Name, rel.CurrentRevision)
	if err != nil {
		return nil, err
	}
	rs, err := planning.DecodeManifest(rev.Manifest)
	if err != nil {
		return nil, err
	}
	if err := s.secrets.RestoreSecrets(rel.Name, rev.Number, rs); err != nil {
		return nil, err
	}
	plan, _, err := s.planner.diffLive(ctx, rt, rel.Name, rs, present, "")
	if err != nil {
		return nil, err
	}
	for i := range plan.Changes {
		if c := &plan.Changes[i]; c.Action != planning.ActionCreate {
			c.Action = planning.ActionUnchanged
		}
	}
	in := deployInput{Name: rel.Name, Type: ReconcileOperation, Revision: rel.CurrentRevision, Resources: rs,
		Package: pkgOf(rev), Existing: &rel}
	in.Timeout = repairTimeout
	start := len(op.Steps)
	err = s.env.Execute(ctx, rt, deployment.ExecRequest{
		Release: rel.Name, Revision: rel.CurrentRevision, Supported: rev.RuntimeSupported,
		Resources: rs, Plan: plan, Timeout: in.Timeout, PullTimeout: repairPullTimeout,
		OnStep: func(c planning.Change, st release.Step) error { return s.revisions.record(ctx, op, in, c, st) },
	})
	return slices.Clone(op.Steps[start:]), err
}

// healed marks a workload applied again once its container, created from the current revision by
// an earlier (interrupted) repair, runs: its digest label says which spec it runs.
func (s *Repairs) healed(ctx context.Context, rt ports.Runtime, rel string, a release.AppliedResource) {
	st, err := rt.GetWorkload(ctx, a.RuntimeName)
	if err != nil || st.State != ports.StateRunning || st.Labels[ports.LabelDigest] == "" {
		return
	}
	if rev, err := strconv.Atoi(st.Labels[ports.LabelRevision]); err != nil || rev != a.Revision {
		return // a container of another revision (a failed upgrade's) stays failed
	}
	a.Digest = st.Labels[ports.LabelDigest]
	if err := s.journal.Store.SaveResource(context.WithoutCancel(ctx), rel, a); err != nil {
		s.journal.Log.Warn("reconcile: record repaired workload", "release", rel, "workload", a.Name, "error", err)
	}
}

// pkgOf is the package metadata a revision records.
func pkgOf(rev release.Revision) packages.Metadata {
	return packages.Metadata{Name: rev.PackageName, Version: rev.PackageVersion, Runtime: packages.Runtime{Supported: rev.RuntimeSupported}}
}

// Pause stops (or with paused false, resumes) reconciliation of a release.
func (s *Repairs) Pause(ctx context.Context, name string, paused bool) error {
	unlock, err := s.journal.Locks.Lock(ctx, name)
	if err != nil {
		return err
	}
	defer unlock()
	rel, err := s.journal.Store.GetRelease(ctx, name)
	if err != nil {
		return err
	}
	rel.Paused = paused
	if !paused {
		s.repairs.Reset(name)
	}
	return s.journal.Store.SaveRelease(ctx, rel)
}
