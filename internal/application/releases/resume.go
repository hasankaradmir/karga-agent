package releases

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// ResumeOperation is the type of the operation that finishes one karga-agent left running when it stopped.
const ResumeOperation = release.OpResume

// resumeRetry is the first pause before an operation is resumed again when the runtime is
// unavailable; it doubles up to resumeRetryMax.
var resumeRetry = 5 * time.Second

const resumeRetryMax = 5 * time.Minute

// Resume finishes the operations a stopped karga-agent left running. Install, upgrade and rollback
// deploy their revision again: the executor skips what is already done. Uninstall runs again. Each
// resumes with the options its request gave (--delete-volumes, --keep-history, --strategy,
// --timeout), recorded with the operation. Other operations are aborted; an interrupted volume
// backup starts what it stopped again (volumes.Service.ResumeBackup), the reconciler what a repair left.
//
// It takes the lock of every release it resumes before it returns, then resumes them one by one in
// the background: a command on one of them waits for its resume; commands on the others run at once.
// A resume the runtime is unavailable for (karga-agent started before Docker) is tried again, with
// growing pauses, until ctx ends. The channel is closed when every resume has ended.
func (s *Recovery) Resume(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	type held struct {
		name   string
		unlock func()
	}
	var pending []held
	if rels, err := s.journal.Store.ListReleases(ctx); err != nil {
		s.journal.Log.Error("resume: list releases", "error", err)
	} else {
		s.closeOrphans(ctx, rels)
		for _, rel := range rels {
			if _, err := s.journal.Store.RunningOperation(ctx, rel.Name); err != nil {
				continue // nothing to resume (or it cannot be read: the command that meets it says so)
			}
			unlock, err := s.journal.Locks.Lock(ctx, rel.Name)
			if err != nil {
				s.journal.Log.Error("resume interrupted operation", "release", rel.Name, "error", err)
				continue
			}
			pending = append(pending, held{rel.Name, unlock})
		}
	}
	go func() {
		defer close(done)
		for _, h := range pending {
			s.resumeHeld(ctx, h.name)
			h.unlock()
		}
	}()
	return done
}

// closeOrphans ends the operations left running on releases that are gone: an uninstall stopped
// after it removed its release had done its work; anything else is aborted. Without it, a new
// install of the name would take the release for interrupted.
func (s *Recovery) closeOrphans(ctx context.Context, rels []release.Release) {
	ops, err := s.journal.Store.RunningOperations(ctx)
	if err != nil {
		s.journal.Log.Error("resume: list operations", "error", err)
		return
	}
	for _, op := range ops {
		if slices.ContainsFunc(rels, func(r release.Release) bool { return r.Name == op.Release }) {
			continue
		}
		var end error
		if op.Type == release.OpUninstall {
			end = op.Succeed() // it removed its release: its work is done
		} else {
			end = op.Abort("interrupted: karga-agent stopped, and the release is gone")
		}
		if err := errors.Join(end, s.journal.Store.FinishOperation(ctx, op)); err != nil {
			s.journal.Log.Error("resume: close the operation of a release that is gone", "release", op.Release, "error", err)
		}
	}
}

// resumeHeld resumes release name, whose lock the caller holds, once the runtime answers: a resume
// started without it would fail and leave the release failed instead of resumed.
func (s *Recovery) resumeHeld(ctx context.Context, name string) {
	for pause := resumeRetry; ; pause = min(2*pause, resumeRetryMax) {
		_, err := s.runtime.Info(ctx)
		if !errors.Is(err, ports.ErrUnavailable) {
			// A resume that started finishes even when the server stops: ctx only ends the waiting.
			if err := s.resumeRelease(context.WithoutCancel(ctx), name); err != nil {
				s.journal.Log.Error("resume interrupted operation", "release", name, "error", err)
			}
			return
		}
		s.journal.Log.Warn("resume interrupted operation: the runtime is unavailable; trying again", "release", name, "in", pause, "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
	}
}

// resumeRelease resumes the operation left running on release name, if any. The caller holds the
// release's lock, so no operation of this process runs on it: the operation is an earlier process's.
func (s *Recovery) resumeRelease(ctx context.Context, name string) error {
	rel, err := s.journal.Store.GetRelease(ctx, name)
	if err != nil {
		return err
	}
	op, err := s.journal.Store.RunningOperation(ctx, name)
	if errors.Is(err, ports.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.resume(ctx, rel, op)
}

func (s *Recovery) resume(ctx context.Context, rel release.Release, op release.Operation) error {
	s.journal.Log.Warn("resuming interrupted operation", "release", rel.Name, "operation", op.ID, "type", op.Type, "revision", op.Revision)
	// Deploys and uninstalls abort the interrupted operation when they begin (Force): if they cannot
	// begin (no container runtime yet), it stays running and the next start tries again.
	switch op.Type {
	case release.OpInstall, release.OpUpgrade, release.OpRollback, ResumeOperation:
		return s.redeploy(ctx, rel, op)
	case release.OpUninstall:
		_, err := s.lifecycle.uninstallRelease(ctx, UninstallRequest{Name: rel.Name, Force: true,
			KeepHistory: op.Options.KeepHistory, DeleteVolumes: op.Options.DeleteVolumes})
		return err
	case release.OpVolumeRestore:
		return s.volumes.ResumeRestore(ctx, rel, op)
	case release.OpVolumeBackup:
		return s.volumes.ResumeBackup(ctx, rel, op)
	}
	if err := op.Abort("interrupted: karga-agent stopped"); err != nil {
		return err
	}
	return s.journal.Store.FinishOperation(ctx, op)
}

// redeploy deploys the revision op was deploying. Without it (stopped before it was recorded) nothing
// had changed: the release keeps the status it had, recorded with the revision it did not reach.
func (s *Recovery) redeploy(ctx context.Context, rel release.Release, op release.Operation) error {
	rev, err := s.journal.Store.GetRevision(ctx, rel.Name, op.Revision)
	if errors.Is(err, ports.ErrNotFound) {
		if err := errors.Join(op.Abort("interrupted before it changed anything"), s.journal.Store.FinishOperation(ctx, op)); err != nil {
			return err
		}
		if rel.CurrentRevision == 0 {
			s.revisions.discard(ctx, rel.Name)
			return nil
		}
		if !rel.Status.InProgress() {
			return nil // a failed release stays failed: the reconciler leaves it to the user
		}
		rel.RunsCurrent()
		rel.UpdatedAt = s.journal.Now()
		return s.journal.Store.SaveRelease(ctx, rel)
	}
	if err != nil {
		return err
	}
	rs, err := planning.DecodeManifest(rev.Manifest)
	if err == nil {
		err = s.secrets.RestoreSecrets(rel.Name, rev.Number, rs)
	}
	if err != nil {
		// Cannot deploy it again: the release is left failed, for the next upgrade or rollback.
		rel.Broke()
		rel.UpdatedAt = s.journal.Now()
		return errors.Join(err, op.Abort("interrupted; cannot resume: "+err.Error()), s.journal.Store.FinishOperation(ctx, op), s.journal.Store.UpdateRevisionStatus(ctx, rel.Name, rev.Number, release.RevisionFailed, "Interrupted: "+err.Error()),
			s.journal.Store.SaveRelease(ctx, rel))
	}
	if rel.CurrentRevision > 0 && rel.Status.InProgress() {
		// Deployed again as from the status the release had before: a resumed upgrade that fails
		// without changing anything leaves its current revision serving, not the release failed.
		revs, err := s.journal.Store.ListRevisions(ctx, rel.Name)
		if err != nil {
			return err
		}
		rel.Status = release.StatusBefore(rel, revs, rev.Number)
	}
	p := pkgOf(rev)
	_, err = s.deployer.deploy(ctx, deployInput{
		// The request's own choices: a volume it was not allowed to delete is not deleted now either.
		CommonOptions: CommonOptions{DeleteVolumes: op.Options.DeleteVolumes, Timeout: op.Options.Timeout, Force: true,
			HistoryMax: op.Options.HistoryMax},
		Strategy: op.Options.Strategy,
		Name:     rel.Name, Type: op.Type, Description: rev.Description, resumed: true,
		Package: p, PackageDigest: rev.PackageDigest, Overrides: rev.Values, Values: rev.ValuesAll,
		Resources: rs, Revision: rev.Number, Existing: &rel, Notes: rev.Notes,
	})
	if err != nil {
		return fmt.Errorf("revision %d: %w", rev.Number, err)
	}
	return nil
}
