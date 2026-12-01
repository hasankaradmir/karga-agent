package releases

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/hasankaradmir/karga-agent/internal/application/deploying"
	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// ResumeOperation is the type of the operation that finishes one karga-agent left running when it stopped.
const ResumeOperation = deploying.ResumeOperation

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
func (rc *Recovery) Resume(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	type held struct {
		name   string
		unlock func()
	}
	var pending []held
	if stored, err := rc.journal.Store.ListReleases(ctx); err != nil {
		rc.journal.Log.Error("resume: list releases", "error", err)
	} else {
		rc.closeOrphans(ctx, stored)
		for _, current := range stored {
			if _, err := rc.journal.Store.RunningOperation(ctx, current.Name); err != nil {
				continue // nothing to resume (or it cannot be read: the command that meets it says so)
			}
			unlock, err := rc.journal.Locks.Lock(ctx, current.Name)
			if err != nil {
				rc.journal.Log.Error("resume interrupted operation", "release", current.Name, "error", err)
				continue
			}
			pending = append(pending, held{current.Name, unlock})
		}
	}
	go func() {
		defer close(done)
		for _, h := range pending {
			rc.resumeHeld(ctx, h.name)
			h.unlock()
		}
	}()
	return done
}

// closeOrphans ends the operations left running on releases that are gone: an uninstall stopped
// after it removed its release had done its work; anything else is aborted. Without it, a new
// install of the name would take the release for interrupted.
func (rc *Recovery) closeOrphans(ctx context.Context, stored []release.Release) {
	operations, err := rc.journal.Store.RunningOperations(ctx)
	if err != nil {
		rc.journal.Log.Error("resume: list operations", "error", err)
		return
	}
	for _, operation := range operations {
		if slices.ContainsFunc(stored, func(r release.Release) bool { return r.Name == operation.Release }) {
			continue
		}
		var end error
		if operation.Type == release.OpUninstall {
			end = operation.Succeed() // it removed its release: its work is done
		} else {
			end = operation.Abort("interrupted: karga-agent stopped, and the release is gone")
		}
		if err := errors.Join(end, rc.journal.Store.FinishOperation(ctx, operation)); err != nil {
			rc.journal.Log.Error("resume: close the operation of a release that is gone", "release", operation.Release, "error", err)
		}
	}
}

// resumeHeld resumes release name, whose lock the caller holds, once the runtime answers: a resume
// started without it would fail and leave the release failed instead of resumed.
func (rc *Recovery) resumeHeld(ctx context.Context, name string) {
	for pause := resumeRetry; ; pause = min(2*pause, resumeRetryMax) {
		_, err := rc.runtime.Info(ctx)
		if !errors.Is(err, ports.ErrUnavailable) {
			// A resume that started finishes even when the server stops: ctx only ends the waiting.
			if err := rc.resumeRelease(context.WithoutCancel(ctx), name); err != nil {
				rc.journal.Log.Error("resume interrupted operation", "release", name, "error", err)
			}
			return
		}
		rc.journal.Log.Warn("resume interrupted operation: the runtime is unavailable; trying again", "release", name, "in", pause, "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
	}
}

// resumeRelease resumes the operation left running on release name, if any. The caller holds the
// release's lock, so no operation of this process runs on it: the operation is an earlier process's.
func (rc *Recovery) resumeRelease(ctx context.Context, name string) error {
	current, err := rc.journal.Store.GetRelease(ctx, name)
	if err != nil {
		return err
	}
	operation, err := rc.journal.Store.RunningOperation(ctx, name)
	if errors.Is(err, ports.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return rc.resume(ctx, current, operation)
}

func (rc *Recovery) resume(ctx context.Context, current release.Release, operation release.Operation) error {
	rc.journal.Log.Warn("resuming interrupted operation", "release", current.Name, "operation", operation.ID, "type", operation.Type, "revision", operation.Revision)
	// Deploys and uninstalls abort the interrupted operation when they begin (Force): if they cannot
	// begin (no container runtime yet), it stays running and the next start tries again.
	switch operation.Type {
	case release.OpInstall, release.OpUpgrade, release.OpRollback, ResumeOperation:
		return rc.redeploy(ctx, current, operation)
	case release.OpUninstall:
		_, err := rc.deployer.UninstallRelease(ctx, UninstallRequest{Name: current.Name, Force: true,
			KeepHistory: operation.Options.KeepHistory, DeleteVolumes: operation.Options.DeleteVolumes})
		return err
	case release.OpVolumeRestore:
		return rc.volumes.ResumeRestore(ctx, current, operation)
	case release.OpVolumeBackup:
		return rc.volumes.ResumeBackup(ctx, current, operation)
	}
	if err := operation.Abort("interrupted: karga-agent stopped"); err != nil {
		return err
	}
	return rc.journal.Store.FinishOperation(ctx, operation)
}

// redeploy deploys the revision operation was deploying. Without it (stopped before it was recorded) nothing
// had changed: the release keeps the status it had, recorded with the revision it did not reach.
func (rc *Recovery) redeploy(ctx context.Context, current release.Release, operation release.Operation) error {
	rev, err := rc.journal.Store.GetRevision(ctx, current.Name, operation.Revision)
	if errors.Is(err, ports.ErrNotFound) {
		if err := errors.Join(operation.Abort("interrupted before it changed anything"), rc.journal.Store.FinishOperation(ctx, operation)); err != nil {
			return err
		}
		if current.CurrentRevision == 0 {
			rc.revisions.Discard(ctx, current.Name)
			return nil
		}
		if !current.Status.InProgress() {
			return nil // a failed release stays failed: the reconciler leaves it to the user
		}
		current.RunsCurrent()
		current.UpdatedAt = rc.journal.Now()
		return rc.journal.Store.SaveRelease(ctx, current)
	}
	if err != nil {
		return err
	}
	resources, err := planning.DecodeManifest(rev.Manifest)
	if err == nil {
		err = rc.secrets.RestoreSecrets(current.Name, rev.Number, resources)
	}
	if err != nil {
		// Cannot deploy it again: the release is left failed, for the next upgrade or rollback.
		current.Broke()
		current.UpdatedAt = rc.journal.Now()
		return errors.Join(err, operation.Abort("interrupted; cannot resume: "+err.Error()), rc.journal.Store.FinishOperation(ctx, operation), rc.journal.Store.UpdateRevisionStatus(ctx, current.Name, rev.Number, release.RevisionFailed, "Interrupted: "+err.Error()),
			rc.journal.Store.SaveRelease(ctx, current))
	}
	if current.CurrentRevision > 0 && current.Status.InProgress() {
		// Deployed again as from the status the release had before: a resumed upgrade that fails
		// without changing anything leaves its current revision serving, not the release failed.
		history, err := rc.journal.Store.ListRevisions(ctx, current.Name)
		if err != nil {
			return err
		}
		current.Status = release.StatusBefore(current, history, rev.Number)
	}
	p := deploying.PackageOf(rev)
	_, err = rc.deployer.Deploy(ctx, deploying.Input{
		// The request's own choices: a volume it was not allowed to delete is not deleted now either.
		CommonOptions: CommonOptions{DeleteVolumes: operation.Options.DeleteVolumes, Timeout: operation.Options.Timeout, Force: true,
			HistoryMax: operation.Options.HistoryMax},
		Strategy: operation.Options.Strategy,
		Name:     current.Name, Type: operation.Type, Description: rev.Description, Resumed: true,
		Package: p, PackageDigest: rev.PackageDigest, Overrides: rev.Values, Values: rev.ValuesAll,
		Resources: resources, Revision: rev.Number, Existing: &current, Notes: rev.Notes,
	})
	if err != nil {
		return fmt.Errorf("revision %d: %w", rev.Number, err)
	}
	return nil
}
