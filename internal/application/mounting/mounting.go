// Package mounting is what volume backups and restores share: the workloads mounting a volume,
// what an operation on it stops and starts again, and what it reports.
package mounting

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/application/deployment"
	"github.com/hasankaradmir/karga-agent/internal/application/progress"
	"github.com/hasankaradmir/karga-agent/internal/domain/mounts"
	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// ErrNotReady: the backup or restore did its work, but workloads it started again did not get ready.
var ErrNotReady = errors.New("not ready")

// Result is what a volume backup or restore did.
type Result struct {
	// Stopped are the workloads stopped meanwhile, in the order they started again.
	Stopped []string
	// Downtime is from the first stop until the last of them was ready.
	Downtime time.Duration
	// RestorePoint is where a restore kept the volume's previous files.
	RestorePoint string
}

// Volumes finds and stops and starts the workloads mounting a release's volumes.
type Volumes struct {
	store   ports.StateStore
	runtime ports.Runtime
	env     *deployment.Env
}

// New returns the volumes of the releases in store, run on runtime; env waits for what starts again.
func New(store ports.StateStore, runtime ports.Runtime, env *deployment.Env) *Volumes {
	return &Volumes{store: store, runtime: runtime, env: env}
}

// Mounters lists the workloads of a release that mount volume, to be copied or restored (verb).
func (v *Volumes) Mounters(ctx context.Context, rel, volume, verb string) ([]mounts.Mounter, error) {
	applied, err := v.store.ListResources(ctx, rel)
	if err != nil {
		return nil, err
	}
	out, known, err := mounts.Mounters(volume, applied)
	switch {
	case err != nil:
		return nil, err
	case !known:
		return nil, fmt.Errorf("release %s has no volume %q: %w", rel, volume, ports.ErrNotFound)
	case len(out) == 0:
		return nil, fmt.Errorf("no workload of release %s mounts volume %q, so it cannot be %s", rel, volume, verb)
	}
	return out, nil
}

// Scope is what a volume operation on ms stops and starts again (mounts.ScopeOf), from the
// current revision's manifest and what is applied.
func (v *Volumes) Scope(ctx context.Context, rel string, ms []mounts.Mounter, writers bool) (mounts.Scope, error) {
	r, err := v.store.GetRelease(ctx, rel)
	if err != nil {
		return mounts.Scope{}, err
	}
	rev, err := v.store.GetRevision(ctx, rel, r.CurrentRevision)
	if err != nil {
		return mounts.Scope{}, err
	}
	rs, err := planning.DecodeManifest(rev.Manifest)
	if err != nil {
		return mounts.Scope{}, err
	}
	applied, err := v.store.ListResources(ctx, rel)
	if err != nil {
		return mounts.Scope{}, err
	}
	return mounts.ScopeOf(rs, applied, ms, writers)
}

// Stop stops the running workloads of sc, dependents first, and returns those it stopped in start
// order.
func (v *Volumes) Stop(ctx context.Context, sc mounts.Scope, emit progress.Emit) ([]string, error) {
	var stopped []string
	for _, n := range slices.Backward(sc.Order) {
		st, err := v.runtime.GetWorkload(ctx, sc.Container[n])
		if errors.Is(err, ports.ErrNotFound) {
			continue
		}
		if err != nil {
			return stopped, err
		}
		if st.State != ports.StateRunning {
			continue
		}
		emit.Send(resource.KindWorkload, n, progress.PhaseStop, "stopping "+sc.Container[n])
		if err := v.runtime.StopWorkload(ctx, sc.Container[n], 0); err != nil {
			return stopped, err
		}
		stopped = slices.Insert(stopped, 0, n)
	}
	return stopped, nil
}

// NotRunning returns the workloads of sc whose containers exist but do not run, in start order.
func (v *Volumes) NotRunning(ctx context.Context, sc mounts.Scope) ([]string, error) {
	var out []string
	for _, n := range sc.Order {
		st, err := v.runtime.GetWorkload(ctx, sc.Container[n])
		if errors.Is(err, ports.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if st.State != ports.StateRunning {
			out = append(out, n)
		}
	}
	return out, nil
}

// Start starts the workloads stopped, in order, each once it is ready: those after it may need it.
// One that does not get ready fails it with ErrNotReady; the others are started all the same.
func (v *Volumes) Start(ctx context.Context, sc mounts.Scope, stopped []string, emit progress.Emit) error {
	var errs []error
	for _, n := range stopped {
		emit.Send(resource.KindWorkload, n, progress.PhaseStart, "starting "+sc.Container[n])
		err := v.runtime.StartWorkload(context.WithoutCancel(ctx), sc.Container[n])
		if err == nil {
			// The wait reports what it waits for, as a deployment's does.
			err = v.env.WaitReady(progress.With(ctx, emit), v.runtime, map[string]*resource.WorkloadSpec{sc.Container[n]: sc.Spec[n]}, 0)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("workload %s did not get ready: %w: %w", n, ErrNotReady, err))
			continue
		}
		emit.Send(resource.KindWorkload, n, progress.PhaseDone, "start") // the CLI prints "start done"
	}
	return errors.Join(errs...)
}
