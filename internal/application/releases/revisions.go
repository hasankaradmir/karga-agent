package releases

import (
	"context"
	"errors"
	"fmt"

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
	secrets      *secretFiles
	runtime      ports.Runtime
	releaseFiles ports.ReleaseFiles
	volumeFiles  ports.VolumeFiles
}

func (s *revisions) getRelease(ctx context.Context, name string) (*release.Release, error) {
	rel, err := s.journal.Store.GetRelease(ctx, name)
	if errors.Is(err, ports.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &rel, nil
}

// sameAsCurrent reports whether existing is deployed with in's package and values (release.Unchanged).
func (s *revisions) sameAsCurrent(ctx context.Context, existing *release.Release, in deployInput) (bool, error) {
	if existing == nil || existing.Status != release.StatusDeployed {
		return false, nil
	}
	cur, err := s.journal.Store.GetRevision(ctx, existing.Name, existing.CurrentRevision)
	if err != nil {
		return false, err
	}
	valuesDigest, _, err := s.secrets.digestJSON(in.Values)
	if err != nil {
		return false, err
	}
	return release.Unchanged(existing, cur, in.PackageDigest, valuesDigest), nil
}

// revisionOrCurrent resolves revision 0 to the current revision.
func (s *revisions) revisionOrCurrent(ctx context.Context, name string, number int) (release.Revision, error) {
	if number == 0 {
		rel, err := s.journal.Store.GetRelease(ctx, name)
		if err != nil {
			return release.Revision{}, err
		}
		if number = rel.CurrentRevision; number == 0 {
			return release.Revision{}, fmt.Errorf("release %s has no deployed revision", name)
		}
	}
	return s.journal.Store.GetRevision(ctx, name, number)
}

// record persists one executor step: progress on the operation and the applied state of the resource.
// A failed workload is stored with an empty digest so the next plan recreates it; a kept-previous
// step (failed replace) leaves the applied state alone.
func (s *revisions) record(ctx context.Context, op *release.Operation, in deployInput, c planning.Change, st release.Step) error {
	ctx = context.WithoutCancel(ctx)
	op.Steps = append(op.Steps, st)
	s.journal.Log.Debug("step", "operation_id", op.ID, "release", in.Name, "resource", string(c.Kind)+"/"+c.Name, "action", st.Action, "status", st.Status)
	if err := s.journal.Store.SaveOperationSteps(ctx, op.Release, op.ID, op.Steps); err != nil {
		return err
	}
	runtimeName := c.RuntimeName
	if runtimeName == "" {
		runtimeName = release.RuntimeName(in.Name, c.Name)
	}
	applied := release.AppliedResource{Kind: c.Kind, Name: c.Name, Revision: in.Revision,
		RuntimeName: runtimeName, Spec: c.Spec, Digest: c.Digest}
	switch {
	case st.Status == release.StepKept:
		// The change failed before touching anything; the previous state is still what runs.
	case st.Status == release.StepDone && c.Action == planning.ActionDelete:
		if c.DeletesVolume() {
			// The volume's files are gone: a volume of that name added again is not undone to them.
			if err := s.volumeFiles.Remove(s.volumeFiles.RestorePoint(in.Name, c.Name)); err != nil {
				return err
			}
		}
		return s.journal.Store.DeleteResource(ctx, in.Name, c.Kind, c.Name)
	case st.Status == release.StepDone:
		return s.journal.Store.SaveResource(ctx, in.Name, applied)
	case (c.Kind == resource.KindWorkload || c.Kind == planning.KindProxy) && c.Spec != nil:
		applied.Digest = ""
		return s.journal.Store.SaveResource(ctx, in.Name, applied)
	}
	return nil
}

// settle records the outcome of a revision and the release it leaves, together.
func (s *revisions) settle(ctx context.Context, rel release.Release, revision int, status release.RevisionStatus, desc string) error {
	return s.journal.Store.InTx(ctx, func(st ports.StateStore) error {
		if err := st.UpdateRevisionStatus(ctx, rel.Name, revision, status, desc); err != nil {
			return err
		}
		return st.SaveRelease(ctx, rel)
	})
}

// prune keeps the newest historyMax revisions. The current revision and any revision whose files are still
// mounted by an applied resource are never removed (D13).
func (s *revisions) prune(ctx context.Context, name string, historyMax int) error {
	if historyMax <= 0 {
		return nil
	}
	rel, err := s.journal.Store.GetRelease(ctx, name)
	if err != nil {
		return err
	}
	revs, err := s.journal.Store.RevisionNumbers(ctx, name)
	if err != nil {
		return err
	}
	applied, err := s.journal.Store.ListResources(ctx, name)
	if err != nil {
		return err
	}
	inUse := make([]int, len(applied))
	for i, a := range applied {
		inUse[i] = a.Revision
	}
	var errs []error
	var gone []release.Revision
	for _, n := range release.Prunable(revs, rel.CurrentRevision, inUse, historyMax) {
		// Read before it goes: its images may be unused now.
		if r, err := s.journal.Store.GetRevision(ctx, name, n); err == nil {
			gone = append(gone, r)
		}
		errs = append(errs, s.journal.Store.DeleteRevision(ctx, name, n), s.releaseFiles.RemoveRevision(name, n))
	}
	s.removeImages(ctx, gone)
	return errors.Join(errs...)
}

// removeImages removes the images of the revisions pruned that no revision kept uses, of any
// release (SA-18): a rollback still finds its image. An image with pullPolicy never (built on
// the host, karga cannot pull it again) stays, and so does one a container uses (Docker refuses).
// Nothing here fails the deployment.
func (s *revisions) removeImages(ctx context.Context, gone []release.Revision) {
	candidates := map[string]bool{}
	for _, r := range gone {
		imgs, _ := imagesOf(r) // unreadable: nothing to remove
		for ref, policy := range imgs {
			candidates[ref] = candidates[ref] || policy == "never"
		}
	}
	if len(candidates) == 0 {
		return
	}
	rels, err := s.journal.Store.ListReleases(ctx)
	if err != nil {
		s.journal.Log.Warn("image cleanup", "error", err)
		return
	}
	for _, rel := range rels {
		revs, err := s.journal.Store.ListRevisions(ctx, rel.Name)
		if err != nil {
			s.journal.Log.Warn("image cleanup", "release", rel.Name, "error", err)
			return // what it keeps is unknown
		}
		for _, r := range revs {
			imgs, err := imagesOf(r)
			if err != nil {
				s.journal.Log.Warn("image cleanup", "release", rel.Name, "revision", r.Number, "error", err)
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
		switch err := s.runtime.RemoveImage(ctx, ref); {
		case errors.Is(err, ports.ErrConflict):
			s.journal.Log.Debug("image cleanup: in use", "image", ref)
		case err != nil:
			s.journal.Log.Warn("image cleanup", "image", ref, "error", err)
		default:
			s.journal.Log.Info("removed an image no revision uses", "image", ref)
		}
	}
}

// imagesOf returns the workload images of revision r with their pull policies.
func imagesOf(r release.Revision) (map[string]string, error) {
	rs, err := planning.DecodeManifest(r.Manifest)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, res := range rs {
		if w, ok := res.Spec.(*resource.WorkloadSpec); ok {
			out[w.Image] = w.PullPolicy
		}
	}
	return out, nil
}

// discard removes a release that never had a deployed revision and owns nothing in the runtime (an
// install that failed before creating anything), with its files, so it does not linger as a failed
// release nor leave its secrets on disk.
func (s *revisions) discard(ctx context.Context, name string) bool {
	applied, err := s.journal.Store.ListResources(ctx, name)
	if err != nil || len(applied) > 0 {
		return false
	}
	if err := s.journal.Store.DeleteRelease(ctx, name); err != nil {
		s.journal.Log.Warn("remove failed release", "release", name, "error", err)
		return false
	}
	// The revision's Config and Secret files were written before it failed.
	if err := s.releaseFiles.RemoveRelease(name); err != nil {
		s.journal.Log.Warn("remove failed release's files", "release", name, "error", err)
	}
	return true
}
