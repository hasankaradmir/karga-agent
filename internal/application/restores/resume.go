package restores

import (
	"context"
	"errors"
	"slices"

	"github.com/hasankaradmir/karga-agent/internal/domain/release"
)

// ResumeRestore finishes an interrupted volume restore from the backup it kept: stopped before it,
// the volume may be empty or half written. Without the backup the release is paused, so that the
// reconciler does not start its workloads on such a volume.
func (s *Service) ResumeRestore(ctx context.Context, rel release.Release, op release.Operation) error {
	o := op.Options.Restore
	if o != nil {
		if s.files.Exists(o.From) {
			taken := slices.ContainsFunc(op.Steps, func(st release.Step) bool { return st.Action == RestorePointStep })
			_, err := s.restore(ctx, restoreInput{Release: rel.Name, Volume: o.Volume, Name: o.Name, From: o.From, Force: true,
				Merge: o.Merge, NoRestorePoint: o.NoRestorePoint, Undo: o.Undo, pointTaken: taken}, nil, true)
			return err
		}
	}
	rel.Paused, rel.UpdatedAt = true, s.journal.Now()
	if err := op.Abort("interrupted, and its backup is gone: the release is paused. " +
		"Restore the volume again (or 'karga volume undo-restore'), then 'karga resume'"); err != nil {
		return err
	}
	return errors.Join(s.journal.Store.FinishOperation(ctx, op), s.journal.Store.SaveRelease(ctx, rel))
}
