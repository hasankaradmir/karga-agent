package releases

import (
	"context"
	"errors"
	"fmt"

	"github.com/hasankaradmir/karga-agent/internal/application/secrets"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/application/journal"
	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// revisions keeps a release's recorded state: the applied resources step by step, the outcome of
// a revision, and the history it prunes.
type revisions struct {
	journal      *journal.Journal
	secrets      *secrets.Keeper
	runtime      ports.Runtime
	releaseFiles ports.ReleaseFiles
	volumeFiles  ports.VolumeFiles
}

func (rv *revisions) getRelease(ctx context.Context, name string) (*release.Release, error) {
	current, err := rv.journal.Store.GetRelease(ctx, name)
	if errors.Is(err, ports.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &current, nil
}

// sameAsCurrent reports whether existing is deployed with in's package and values (release.Unchanged).
func (rv *revisions) sameAsCurrent(ctx context.Context, existing *release.Release, input deployInput) (bool, error) {
	if existing == nil || existing.Status != release.StatusDeployed {
		return false, nil
	}
	current, err := rv.journal.Store.GetRevision(ctx, existing.Name, existing.CurrentRevision)
	if err != nil {
		return false, err
	}
	valuesDigest, _, err := rv.secrets.DigestJSON(input.Values)
	if err != nil {
		return false, err
	}
	return release.Unchanged(existing, current, input.PackageDigest, valuesDigest), nil
}

// revisionOrCurrent resolves revision 0 to the current revision.
func (rv *revisions) revisionOrCurrent(ctx context.Context, name string, number int) (release.Revision, error) {
	if number == 0 {
		current, err := rv.journal.Store.GetRelease(ctx, name)
		if err != nil {
			return release.Revision{}, err
		}
		if number = current.CurrentRevision; number == 0 {
			return release.Revision{}, fmt.Errorf("release %s has no deployed revision", name)
		}
	}
	return rv.journal.Store.GetRevision(ctx, name, number)
}

// record persists one executor step: progress on the operation and the applied state of the resource.
// A failed workload is stored with an empty digest so the next plan recreates it; a kept-previous
// step (failed replace) leaves the applied state alone.
func (rv *revisions) record(ctx context.Context, operation *release.Operation, input deployInput, change planning.Change, step release.Step) error {
	ctx = context.WithoutCancel(ctx)
	operation.Steps = append(operation.Steps, step)
	rv.journal.Log.Debug("step", "operation_id", operation.ID, "release", input.Name, "resource", string(change.Kind)+"/"+change.Name, "action", step.Action, "status", step.Status)
	if err := rv.journal.Store.SaveOperationSteps(ctx, operation.Release, operation.ID, operation.Steps); err != nil {
		return err
	}
	runtimeName := change.RuntimeName
	if runtimeName == "" {
		runtimeName = release.RuntimeName(input.Name, change.Name)
	}
	applied := release.AppliedResource{Kind: change.Kind, Name: change.Name, Revision: input.Revision,
		RuntimeName: runtimeName, Spec: change.Spec, Digest: change.Digest}
	switch {
	case step.Status == release.StepKept:
		// The change failed before touching anything; the previous state is still what runs.
	case step.Status == release.StepDone && change.Action == planning.ActionDelete:
		if change.DeletesVolume() {
			// The volume's files are gone: a volume of that name added again is not undone to them.
			if err := rv.volumeFiles.Remove(rv.volumeFiles.RestorePoint(input.Name, change.Name)); err != nil {
				return err
			}
		}
		return rv.journal.Store.DeleteResource(ctx, input.Name, change.Kind, change.Name)
	case step.Status == release.StepDone:
		return rv.journal.Store.SaveResource(ctx, input.Name, applied)
	case (change.Kind == resource.KindWorkload || change.Kind == planning.KindProxy) && change.Spec != nil:
		applied.Digest = ""
		return rv.journal.Store.SaveResource(ctx, input.Name, applied)
	}
	return nil
}

// settle records the outcome of a revision and the release it leaves, together.
func (rv *revisions) settle(ctx context.Context, current release.Release, revision int, status release.RevisionStatus, description string) error {
	return rv.journal.Store.InTx(ctx, func(tx ports.StateStore) error {
		if err := tx.UpdateRevisionStatus(ctx, current.Name, revision, status, description); err != nil {
			return err
		}
		return tx.SaveRelease(ctx, current)
	})
}

// prune keeps the newest historyMax revisions. The current revision and any revision whose files are still
// mounted by an applied resource are never removed (D13).
func (rv *revisions) prune(ctx context.Context, name string, historyMax int) error {
	if historyMax <= 0 {
		return nil
	}
	current, err := rv.journal.Store.GetRelease(ctx, name)
	if err != nil {
		return err
	}
	history, err := rv.journal.Store.RevisionNumbers(ctx, name)
	if err != nil {
		return err
	}
	applied, err := rv.journal.Store.ListResources(ctx, name)
	if err != nil {
		return err
	}
	inUse := make([]int, len(applied))
	for i, a := range applied {
		inUse[i] = a.Revision
	}
	var errs []error
	var gone []release.Revision
	for _, number := range release.Prunable(history, current.CurrentRevision, inUse, historyMax) {
		// Read before it goes: its images may be unused now.
		if r, err := rv.journal.Store.GetRevision(ctx, name, number); err == nil {
			gone = append(gone, r)
		}
		errs = append(errs, rv.journal.Store.DeleteRevision(ctx, name, number), rv.releaseFiles.RemoveRevision(name, number))
	}
	rv.removeImages(ctx, gone)
	return errors.Join(errs...)
}

// removeImages removes the images of the revisions pruned that no revision kept uses, of any
// release (SA-18): a rollback still finds its image. An image with pullPolicy never (built on
// the host, karga cannot pull it again) stays, and so does one a container uses (Docker refuses).
// Nothing here fails the deployment.
func (rv *revisions) removeImages(ctx context.Context, gone []release.Revision) {
	candidates := map[string]bool{}
	for _, revision := range gone {
		imgs, _ := imagesOf(revision) // unreadable: nothing to remove
		for ref, policy := range imgs {
			candidates[ref] = candidates[ref] || policy == "never"
		}
	}
	if len(candidates) == 0 {
		return
	}
	stored, err := rv.journal.Store.ListReleases(ctx)
	if err != nil {
		rv.journal.Log.Warn("image cleanup", "error", err)
		return
	}
	for _, current := range stored {
		history, err := rv.journal.Store.ListRevisions(ctx, current.Name)
		if err != nil {
			rv.journal.Log.Warn("image cleanup", "release", current.Name, "error", err)
			return // what it keeps is unknown
		}
		for _, revision := range history {
			imgs, err := imagesOf(revision)
			if err != nil {
				rv.journal.Log.Warn("image cleanup", "release", current.Name, "revision", revision.Number, "error", err)
				return
			}
			for ref := range imgs {
				delete(candidates, ref)
			}
		}
	}
	for ref, never := range candidates {
		if never {
			continue
		}
		switch err := rv.runtime.RemoveImage(ctx, ref); {
		case errors.Is(err, ports.ErrConflict):
			rv.journal.Log.Debug("image cleanup: in use", "image", ref)
		case err != nil:
			rv.journal.Log.Warn("image cleanup", "image", ref, "error", err)
		default:
			rv.journal.Log.Info("removed an image no revision uses", "image", ref)
		}
	}
}

// imagesOf returns the workload images of revision r with their pull policies.
func imagesOf(revision release.Revision) (map[string]string, error) {
	resources, err := planning.DecodeManifest(revision.Manifest)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, result := range resources {
		if w, ok := result.Spec.(*resource.WorkloadSpec); ok {
			out[w.Image] = w.PullPolicy
		}
	}
	return out, nil
}

// discard removes a release that never had a deployed revision and owns nothing in the runtime (an
// install that failed before creating anything), with its files, so it does not linger as a failed
// release nor leave its secrets on disk.
func (rv *revisions) discard(ctx context.Context, name string) bool {
	applied, err := rv.journal.Store.ListResources(ctx, name)
	if err != nil || len(applied) > 0 {
		return false
	}
	if err := rv.journal.Store.DeleteRelease(ctx, name); err != nil {
		rv.journal.Log.Warn("remove failed release", "release", name, "error", err)
		return false
	}
	// The revision's Config and Secret files were written before it failed.
	if err := rv.releaseFiles.RemoveRelease(name); err != nil {
		rv.journal.Log.Warn("remove failed release's files", "release", name, "error", err)
	}
	return true
}
