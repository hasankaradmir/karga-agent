package deployment

import (
	"context"
	"errors"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/application/edge"
	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// Delete removes every managed object of release: workloads first, then networks. Volumes are kept
// unless deleteVolumes is set or the volume's retention is delete. Materialized files under home are removed.
func (e *Env) Delete(ctx context.Context, rt ports.Runtime, release string, deleteVolumes bool) error {
	objs, err := rt.ListManaged(ctx, release)
	if err != nil {
		return err
	}
	var errs []error
	for _, o := range byKind(objs) {
		errs = append(errs, deleteObject(ctx, rt, o, deleteVolumes))
	}
	if err := errors.Join(errs...); err != nil || e.files.Releases == nil {
		return err // containers that are left keep the files they mount: a new uninstall finishes
	}
	return errors.Join(e.files.Releases.RemoveRelease(release), e.files.Releases.RemoveProxyDir(release),
		edge.Release(ctx, e.files.Gateway, release))
}

// byKind orders objs as a release is taken down: workloads, then networks, then volumes; others
// are left out.
func byKind(objs []ports.Object) []ports.Object {
	var out []ports.Object
	for _, kind := range []string{ports.ObjectWorkload, ports.ObjectNetwork, ports.ObjectVolume} {
		for _, o := range objs {
			if o.Kind == kind {
				out = append(out, o)
			}
		}
	}
	return out
}

// deleteObject removes runtime object o of a release: a workload stopped, then deleted; a volume
// only when the uninstall deletes it.
func deleteObject(ctx context.Context, rt ports.Runtime, o ports.Object, deleteVolumes bool) error {
	switch o.Kind {
	case ports.ObjectWorkload:
		var stopErr error
		if err := rt.StopWorkload(ctx, o.Name, 0); err != nil && !errors.Is(err, ports.ErrNotFound) {
			stopErr = err
		}
		return errors.Join(stopErr, ports.DeleteWorkload(ctx, rt, o.Name))
	case ports.ObjectNetwork:
		return rt.DeleteNetwork(ctx, o.Name)
	case ports.ObjectVolume:
		if deletesVolume(o, deleteVolumes) {
			return rt.DeleteVolume(ctx, o.Name)
		}
	}
	return nil
}

// SyncGateway takes the routes of releases that are gone out of the gateway.
func (e *Env) SyncGateway(ctx context.Context, rt ports.Runtime) error {
	if e.files.Gateway == nil || !e.platform.Supported() {
		return nil
	}
	_, err := e.gateway(rt).Sync(ctx)
	return err
}

// deletesVolume reports whether an uninstall removes volume o.
func deletesVolume(o ports.Object, deleteVolumes bool) bool {
	return deleteVolumes || o.Labels[ports.LabelRetention] == "delete"
}

// DeletePlan is what Delete would do to the runtime objects of release.
func (e *Env) DeletePlan(ctx context.Context, rt ports.Runtime, release string, deleteVolumes bool) ([]planning.Summary, error) {
	objs, err := rt.ListManaged(ctx, release)
	if err != nil {
		return nil, err
	}
	plan := []planning.Summary{}
	kinds := map[string]resource.Kind{ports.ObjectWorkload: resource.KindWorkload, ports.ObjectNetwork: resource.KindNetwork, ports.ObjectVolume: resource.KindVolume}
	for _, o := range byKind(objs) {
		c := planning.Summary{Kind: kinds[o.Kind], Name: o.Name, Action: planning.ActionDelete}
		if o.Kind == ports.ObjectVolume {
			if deletesVolume(o, deleteVolumes) {
				c.Notice = "its data is deleted"
			} else {
				c.Action, c.Notice = planning.ActionUnchanged, "kept with its data (--delete-volumes deletes it)"
			}
		}
		plan = append(plan, c)
	}
	return plan, nil
}
