// Package repairs brings releases back to their current revision without a new one (ADR-0012):
// what is missing in the runtime is created again, a stopped or unhealthy container restarted, the
// gateway synced; each repair backs off on its own and is given up on after repeated failures. The
// reconciler decides when; karga reconcile and pause/resume ask for it.
package repairs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/application/deploying"
	"github.com/hasankaradmir/karga-agent/internal/application/deployment"
	"github.com/hasankaradmir/karga-agent/internal/application/gateway"
	"github.com/hasankaradmir/karga-agent/internal/application/journal"
	"github.com/hasankaradmir/karga-agent/internal/domain/health"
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

// DefaultTimeout bounds how long a repair waits for what it recreated: the loop repairs one release
// at a time, so one that does not come up must not hold up the others for long; it is tried again
// later, with growing pauses.
const DefaultTimeout = time.Minute

// DefaultPullTimeout bounds each image pull of a repair, for the same reason (SA-11): a registry
// that hangs would hold the loop for as long as the runtime's own limit (30 minutes).
const DefaultPullTimeout = 5 * time.Minute

// NextRepair is when a failed repair of release name may be tried again (zero if none waits): a
// loop that reacts to events only must come back then, as no event may follow.
func (rp *Repairs) NextRepair(name string) time.Time { return rp.repairs.Next(name, rp.journal.Now()) }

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
	// limit bounds do (the repair timeout when zero): a hung step must not hold up the loop.
	limit time.Duration
}

// startRepair, restartRepair and syncGateway are repairs of one step.
func (rp *Repairs) startRepair(container string) func(context.Context) error {
	return func(ctx context.Context) error { return rp.runtime.StartWorkload(ctx, container) }
}

func (rp *Repairs) restartRepair(container string) func(context.Context) error {
	return func(ctx context.Context) error {
		if err := rp.runtime.StopWorkload(ctx, container, 0); err != nil {
			return err
		}
		return rp.runtime.StartWorkload(ctx, container)
	}
}

func (rp *Repairs) syncGateway(ctx context.Context) error {
	_, err := rp.gateway.Sync(ctx)
	return err
}

// run does the repair within its limit, or within fallback when it has none.
func (repair planned) run(ctx context.Context, fallback time.Duration) error {
	limit := repair.limit
	if limit == 0 {
		limit = fallback
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	return repair.do(ctx)
}

// lostVolume is the repair of a Volume gone from Docker: it fails, saying what the user can do.
func lostVolume(releaseName, volume string) func(context.Context) error {
	return func(context.Context) error {
		return fmt.Errorf("volume %s is missing in Docker, so its files are gone; karga does not create it empty on its own. "+
			"'karga reconcile %s --empty-volumes' creates it, then 'karga volume restore %s %s <backup>' puts a backup back", volume, releaseName, releaseName, volume)
	}
}

// Repair brings release name's runtime back to its current revision. force forgets earlier
// failures first (karga reconcile). A Volume missing in the runtime is not created: its files are
// gone, and its workloads would start empty (RepairEmptyVolumes does).
func (rp *Repairs) Repair(ctx context.Context, name string, force bool) (*ReconcileResult, error) {
	return rp.repair(ctx, name, force, false)
}

// RepairEmptyVolumes is a forced Repair that also creates the missing Volumes, empty (karga
// reconcile --empty-volumes).
func (rp *Repairs) RepairEmptyVolumes(ctx context.Context, name string) (*ReconcileResult, error) {
	return rp.repair(ctx, name, true, true)
}

func (rp *Repairs) repair(ctx context.Context, name string, force, emptyVolumes bool) (*ReconcileResult, error) {
	// What is observed below is acted on: nothing else may change the release meanwhile. A busy
	// release is skipped; the command working on it leaves it as it should be.
	unlock, err := rp.journal.Locks.TryLock(name)
	if errors.Is(err, journal.ErrLocked) {
		return &ReconcileResult{Release: name, Skipped: SkippedBusy}, nil
	}
	if err != nil {
		return nil, err
	}
	defer unlock()
	current, err := rp.journal.Store.GetRelease(ctx, name)
	if err != nil {
		return nil, err
	}
	result := &ReconcileResult{Release: name}
	if force {
		rp.repairs.Reset(name)
	}
	if result.Skipped, err = rp.skipReason(ctx, current); err != nil || result.Skipped != "" {
		if err != nil {
			return nil, err
		}
		return result, nil
	}
	applied, err := rp.journal.Store.ListResources(ctx, name)
	if err != nil {
		return nil, err
	}
	present, err := deploying.Existing(ctx, rp.runtime, name, applied)
	if err != nil {
		return nil, err
	}
	todo := rp.diagnose(ctx, name, applied, present, emptyVolumes)
	result.GaveUp = rp.repairs.GaveUp(name, rp.journal.Now())
	if len(todo) == 0 {
		return result, nil
	}
	operation, err := rp.journal.Begin(ctx, name, ReconcileOperation, current.CurrentRevision, false, release.Options{})
	if err != nil {
		if errors.Is(err, journal.ErrInterrupted) { // the lock is held (tryLock above): begin cannot be locked out
			result.Skipped = "an interrupted operation waits to be resumed"
			return result, nil
		}
		return nil, err
	}
	err = rp.act(ctx, &operation, current, present, todo, result)
	rp.journal.Finish(ctx, operation, err)
	result.GaveUp = rp.repairs.GaveUp(name, rp.journal.Now())
	return result, nil
}

// skipReason says why current is not repaired now ("" if it is): paused, not deployed, or an
// operation running on it.
func (rp *Repairs) skipReason(ctx context.Context, current release.Release) (string, error) {
	rp.journal.RecordUnfinished(ctx, current.Name)
	why := current.Unreconcilable()
	if _, err := rp.journal.Store.RunningOperation(ctx, current.Name); err == nil {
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
func (rp *Repairs) diagnose(ctx context.Context, name string, applied, present []release.AppliedResource, emptyVolumes bool) []planned {
	now := rp.journal.Now()
	var todo []planned
	add := func(repair planned) {
		rp.repairs.Relapsed(repair.key, now)
		ok, gaveUp, _ := rp.repairs.Allowed(repair.key, now)
		if ok && !gaveUp {
			todo = append(todo, repair)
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
		if p, ok := rp.workloadRepair(ctx, name, a); ok {
			add(p)
		}
	}
	if exposed {
		if p, ok := rp.gatewayRepair(ctx, name); ok {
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
func (rp *Repairs) workloadRepair(ctx context.Context, name string, applied release.AppliedResource) (planned, bool) {
	if applied.Kind != resource.KindWorkload && applied.Kind != planning.KindProxy {
		return planned{}, false
	}
	key := release.RepairKey{Release: name, What: string(applied.Kind) + "/" + applied.Name}
	status, err := rp.runtime.GetWorkload(ctx, applied.RuntimeName)
	if err != nil {
		if !errors.Is(err, ports.ErrNotFound) { // a missing one is recreated by the plan
			rp.journal.Log.Warn("reconcile: read workload", "release", name, "workload", applied.RuntimeName, "error", err)
		}
		return planned{}, false
	}
	var failed *release.AppliedResource
	if applied.Kind == resource.KindWorkload && applied.Digest == "" {
		failed = &applied
	}
	switch {
	case status.State != ports.StateRunning:
		return planned{key: key, kind: applied.Kind, name: applied.Name, action: "start", do: rp.startRepair(applied.RuntimeName), failed: failed}, true
	case status.Health == ports.HealthUnhealthy:
		return planned{key: key, kind: applied.Kind, name: applied.Name, action: "restart", do: rp.restartRepair(applied.RuntimeName), failed: failed}, true
	case applied.Kind == resource.KindWorkload:
		r, err := resource.DecodeStored(applied.Spec)
		workload, ok := r.Spec.(*resource.WorkloadSpec)
		if err != nil || !ok || workload.HealthCheck == nil || workload.HealthCheck.Type == resource.HealthExec {
			return planned{}, false
		}
		if rp.readiness.Probe(ctx, status, workload) != ports.HealthUnhealthy {
			rp.repairs.ProbeOK(key)
		} else if rp.repairs.ProbeFailed(key, health.Retries(workload.HealthCheck)) {
			return planned{key: key, kind: applied.Kind, name: applied.Name, action: "restart", do: rp.restartRepair(applied.RuntimeName), failed: failed}, true
		}
	}
	return planned{}, false
}

// gatewayRepair is the gateway's sync when a release exposes something and the gateway is
// missing or not running.
func (rp *Repairs) gatewayRepair(ctx context.Context, name string) (planned, bool) {
	gatewayName, err := rp.gateway.Current(ctx)
	if err == nil {
		var status ports.WorkloadStatus
		if status, err = rp.runtime.GetWorkload(ctx, gatewayName); err == nil && status.State != ports.StateRunning {
			err = errors.New("not running")
		}
	}
	if err != nil {
		// A sync may pull the gateway's image.
		return planned{key: release.RepairKey{Release: name, What: "gateway"}, kind: "Gateway", name: gateway.ContainerName, action: "sync", do: rp.syncGateway, limit: rp.pullTimeout}, true
	}
	return planned{}, false
}

// act makes the repairs of todo as steps of operation and returns their errors.
func (rp *Repairs) act(ctx context.Context, operation *release.Operation, current release.Release, present []release.AppliedResource, todo []planned, result *ReconcileResult) error {
	runtime := rp.runtime
	var errs []error
	step := func(repair planned, err error) {
		step := release.Step{Kind: repair.kind, Name: repair.name, Action: repair.action, Status: release.StepDone}
		if err != nil {
			step.Status, step.Error = release.StepFailed, err.Error()
			errs = append(errs, fmt.Errorf("%s %s: %s: %w", repair.kind, repair.name, repair.action, err))
		}
		result.Actions = append(result.Actions, step)
		operation.Steps = append(operation.Steps, step)
		rp.repairs.Done(repair.key, rp.journal.Now(), err)
		if err == nil && repair.failed != nil {
			rp.healed(ctx, runtime, current.Name, *repair.failed)
		}
	}
	recreated, rerr := false, error(nil)
	for _, repair := range todo {
		if !repair.recreate {
			step(repair, repair.run(ctx, rp.timeout))
			continue
		}
		if !recreated { // one plan recreates everything missing; each resource records the result
			recreated = true
			var steps []release.Step
			steps, rerr = rp.recreate(ctx, runtime, operation, current, present)
			result.Actions = append(result.Actions, steps...)
			if rerr != nil {
				errs = append(errs, rerr)
			}
		}
		rp.repairs.Done(repair.key, rp.journal.Now(), rerr)
	}
	return errors.Join(errs...)
}

// recreate creates what is missing from the current revision, through the same plan and executor as
// an upgrade, without a new revision. Only creates are applied: anything else that differs (a newer
// karga's defaults, for example) waits for the user's next upgrade.
func (rp *Repairs) recreate(ctx context.Context, runtime ports.Runtime, operation *release.Operation, current release.Release, present []release.AppliedResource) ([]release.Step, error) {
	rev, err := rp.journal.Store.GetRevision(ctx, current.Name, current.CurrentRevision)
	if err != nil {
		return nil, err
	}
	resources, err := planning.DecodeManifest(rev.Manifest)
	if err != nil {
		return nil, err
	}
	if err := rp.secrets.RestoreSecrets(current.Name, rev.Number, resources); err != nil {
		return nil, err
	}
	plan, _, err := rp.planner.DiffLive(ctx, runtime, current.Name, resources, present, "")
	if err != nil {
		return nil, err
	}
	for i := range plan.Changes {
		if c := &plan.Changes[i]; c.Action != planning.ActionCreate {
			c.Action = planning.ActionUnchanged
		}
	}
	input := deploying.Input{Name: current.Name, Type: ReconcileOperation, Revision: current.CurrentRevision, Resources: resources,
		Package: deploying.PackageOf(rev), Existing: &current}
	input.Timeout = rp.timeout
	start := len(operation.Steps)
	err = rp.env.Execute(ctx, runtime, deployment.ExecRequest{
		Release: current.Name, Revision: current.CurrentRevision, Supported: rev.RuntimeSupported,
		Resources: resources, Plan: plan, Timeout: input.Timeout, PullTimeout: rp.pullTimeout,
		OnStep: func(c planning.Change, st release.Step) error {
			return rp.revisions.Record(ctx, operation, input, c, st)
		},
	})
	return slices.Clone(operation.Steps[start:]), err
}

// healed marks a workload applied again once its container, created from the current revision by
// an earlier (interrupted) repair, runs: its digest label says which spec it runs.
func (rp *Repairs) healed(ctx context.Context, runtime ports.Runtime, releaseName string, applied release.AppliedResource) {
	status, err := runtime.GetWorkload(ctx, applied.RuntimeName)
	if err != nil || status.State != ports.StateRunning || status.Labels[ports.LabelDigest] == "" {
		return
	}
	if rev, err := strconv.Atoi(status.Labels[ports.LabelRevision]); err != nil || rev != applied.Revision {
		return // a container of another revision (a failed upgrade's) stays failed
	}
	applied.Digest = status.Labels[ports.LabelDigest]
	if err := rp.journal.Store.SaveResource(context.WithoutCancel(ctx), releaseName, applied); err != nil {
		rp.journal.Log.Warn("reconcile: record repaired workload", "release", releaseName, "workload", applied.Name, "error", err)
	}
}

// Pause stops (or with paused false, resumes) reconciliation of a release.
func (rp *Repairs) Pause(ctx context.Context, name string, paused bool) error {
	unlock, err := rp.journal.Locks.Lock(ctx, name)
	if err != nil {
		return err
	}
	defer unlock()
	current, err := rp.journal.Store.GetRelease(ctx, name)
	if err != nil {
		return err
	}
	current.Paused = paused
	if !paused {
		rp.repairs.Reset(name)
	}
	return rp.journal.Store.SaveRelease(ctx, current)
}
