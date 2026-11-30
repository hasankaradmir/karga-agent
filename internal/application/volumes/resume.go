package volumes

import (
	"context"
	"errors"
	"slices"

	"github.com/hasankaradmir/karga-server/internal/domain/mounts"
	"github.com/hasankaradmir/karga-server/internal/domain/release"
	"github.com/hasankaradmir/karga-server/internal/ports"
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
				Merge: o.Merge, NoRestorePoint: o.NoRestorePoint, Undo: o.Undo, pointTaken: taken}, emitter(nil), true)
			return err
		}
	}
	rel.Paused, rel.UpdatedAt = true, s.Now()
	if err := op.Abort("interrupted, and its backup is gone: the release is paused. " +
		"Restore the volume again (or 'karga volume undo-restore'), then 'karga resume'"); err != nil {
		return err
	}
	return errors.Join(s.Store.FinishOperation(ctx, op), s.Store.SaveRelease(ctx, rel))
}

// ResumeBackup starts again, in dependsOn order, the workloads an interrupted volume backup had
// stopped (SA-19): the reconciler would start them out of order, and not at all on a paused or
// failed release. The copy is not made again; the operation is aborted. A backup recorded without
// its volume (an older karga-server's) leaves them to the reconciler, as before.
func (s *Service) ResumeBackup(ctx context.Context, rel release.Release, op release.Operation) error {
	if err := op.Abort("interrupted: karga-server stopped"); err != nil {
		return err
	}
	if v := op.Options.BackupVolume; v != "" {
		vs := s
		ms, err := vs.mounters(ctx, rel.Name, v, "copied")
		var sc mounts.Scope
		if err == nil {
			sc, err = vs.scopeOf(ctx, rel.Name, ms, true)
		}
		var stopped []string
		if err == nil {
			stopped, err = notRunning(ctx, s.rt, sc)
		}
		if errors.Is(err, ports.ErrUnavailable) {
			return err // stays running: the next try starts them
		}
		if err == nil {
			err = vs.start(ctx, s.rt, sc, stopped, emitter(nil))
		}
		if err != nil {
			op.Error += "; starting the workloads it stopped: " + err.Error()
		} else if len(stopped) > 0 {
			op.Error += "; the workloads it stopped run again"
		}
	}
	return s.Store.FinishOperation(ctx, op)
}
