// Package restores writes a backup into a release's volume, keeps the files it replaced as a
// restore point (undo-restore puts them back), and finishes a restore karga-agent stopped during.
// It shares the release service's journal, so a restore holds its release like any other operation.
package restores

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/application/deployment"
	"github.com/hasankaradmir/karga-agent/internal/application/journal"
	"github.com/hasankaradmir/karga-agent/internal/application/materials"
	"github.com/hasankaradmir/karga-agent/internal/application/mounting"
	"github.com/hasankaradmir/karga-agent/internal/application/progress"
	"github.com/hasankaradmir/karga-agent/internal/domain/mounts"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// Secrets writes the Secret files of a revision back from the state, for a volume recreated to
// restore into (the release service does it).
type Secrets interface {
	RestoreSecrets(rel string, revision int, rs []resource.Resource) error
}

// Deps are what the restore service is made of.
type Deps struct {
	Journal *journal.Journal
	Runtime ports.Runtime
	Env     *deployment.Env
	// Materials writes a revision's Config and Secret files again for a volume recreated.
	Materials *materials.Materializer
	Volumes   *mounting.Volumes
	Files     ports.VolumeFiles
	Secrets   Secrets
}

// Service writes backups into volumes.
type Service struct {
	journal   *journal.Journal
	runtime   ports.Runtime
	env       *deployment.Env
	materials *materials.Materializer
	volumes   *mounting.Volumes
	files     ports.VolumeFiles
	secrets   Secrets
	// FreeSpace is how many bytes can still be written where restore points are kept (the files';
	// tests replace it).
	FreeSpace func() (uint64, error)
}

// New returns the restore service of d.
func New(d Deps) *Service {
	return &Service{journal: d.Journal, runtime: d.Runtime, env: d.Env, materials: d.Materials, volumes: d.Volumes, files: d.Files, secrets: d.Secrets,
		FreeSpace: d.Files.FreeSpace}
}

// Request writes a backup into a volume. Force restores a backup of another volume. Merge writes it
// over the volume's files; NoRestorePoint keeps none.
type Request struct {
	Release, Volume string
	Force, Merge    bool
	NoRestorePoint  bool
	// Name names the backup in messages (its file name).
	Name string
}

// restoreInput is one restore: of an uploaded backup, of a restore point (undo), or of either again
// after an interruption.
type restoreInput struct {
	Release, Volume, Name string
	// From is the backup file under KARGA_HOME: removed when the restore ends, unless Undo.
	From                         string
	Force, Merge, NoRestorePoint bool
	Undo                         bool
	// pointTaken: an interrupted restore had kept the restore point already; it is not taken again
	// from a volume that may be half written.
	pointTaken bool
}

// Restore replaces req.Volume's files with the backup read from r (Merge writes it over them). The
// workloads mounting it, and those that depend on them, are stopped meanwhile and start again, in
// order and ready, before it returns. The volume's files are kept as its restore point first
// (UndoRestore puts them back) unless NoRestorePoint. The backup stays under KARGA_HOME until the
// restore ends: an interrupted one is finished when karga-agent starts again.
func (s *Service) Restore(ctx context.Context, req Request, r io.Reader, emit progress.Emit) (*mounting.Result, error) {
	from, err := s.Keep(r)
	if err != nil {
		return nil, err
	}
	unlock, err := s.journal.Locks.Lock(ctx, req.Release)
	if err != nil {
		_ = s.files.Remove(from)
		return nil, err
	}
	defer unlock()
	return s.restore(ctx, restoreInput{Release: req.Release, Volume: req.Volume, Name: cmp.Or(req.Name, "the backup"), From: from,
		Force: req.Force, Merge: req.Merge, NoRestorePoint: req.NoRestorePoint}, emit, false)
}

// UndoRestore puts back the files req.Volume had before its last restore, the way a restore does.
// It keeps no restore point of its own, and the restore point stays.
func (s *Service) UndoRestore(ctx context.Context, release, volume string, emit progress.Emit) (*mounting.Result, error) {
	unlock, err := s.journal.Locks.Lock(ctx, release)
	if err != nil {
		return nil, err
	}
	defer unlock()
	from := s.files.RestorePoint(release, volume)
	if !s.files.Exists(from) {
		return nil, fmt.Errorf("volume %s of %s has no restore point (a restore keeps one): %w", volume, release, ports.ErrNotFound)
	}
	res, err := s.restore(ctx, restoreInput{Release: release, Volume: volume, Name: "its restore point", From: from, Force: true,
		NoRestorePoint: true, Undo: true}, emit, false)
	if res != nil {
		res.RestorePoint = from
	}
	return res, err
}

// Keep keeps an uploaded backup (ports.VolumeFiles), so a restore can be finished from it.
func (s *Service) Keep(r io.Reader) (string, error) { return s.files.Keep(r) }

// restore runs one restore of a release the caller holds; resumed finishes one an earlier process
// left running.
func (s *Service) restore(ctx context.Context, in restoreInput, emit progress.Emit, resumed bool) (res *mounting.Result, err error) {
	res = &mounting.Result{}
	begun := false
	if !in.Undo {
		defer func() {
			// A crash leaves it for the resume, and so does a resume that fails before it begins:
			// the interrupted operation is still running, and the next start resumes it from here.
			if !resumed || begun {
				_ = s.files.Remove(in.From)
			}
		}()
	}
	point := !in.NoRestorePoint && !in.pointTaken
	p, err := s.planRestore(ctx, in, point)
	if err != nil {
		return nil, err
	}
	rel, sc := p.rel, p.sc
	op, err := s.journal.Begin(ctx, in.Release, release.OpVolumeRestore, rel.CurrentRevision, resumed, release.Options{Restore: &release.RestoreOptions{
		Volume: in.Volume, From: in.From, Name: in.Name, Merge: in.Merge, NoRestorePoint: in.NoRestorePoint, Undo: in.Undo}})
	if err != nil {
		return nil, err
	}
	begun = true
	defer func() { op.Downtime = res.Downtime; s.journal.Finish(ctx, op, err) }()
	began := s.journal.Now()
	defer func() { err = s.finishRestore(ctx, in, rel, sc, res, began, emit, err) }()
	if res.Stopped, err = s.volumes.Stop(ctx, sc, emit); err != nil {
		return res, err
	}
	if resumed {
		// The interrupted restore had stopped them already: they are all started again, in order.
		res.Stopped = sc.Order
	}
	if res.RestorePoint, err = s.restorePoint(ctx, in, &op, p.ms[0], point, emit); err != nil {
		return res, err
	}
	return res, s.writeRestore(ctx, in, p, emit)
}

// finishRestore ends a restore that stopped what it began at with err: a volume it failed writing
// keeps its workloads stopped (keepStopped); otherwise they start again, in order and ready, and
// one that does not get ready says the volume was restored anyway.
func (s *Service) finishRestore(ctx context.Context, in restoreInput, rel release.Release, sc mounts.Scope, res *mounting.Result,
	began time.Time, emit progress.Emit, err error) error {
	if errors.Is(err, errWrite) {
		return s.keepStopped(ctx, rel, in, res, err)
	}
	err = errors.Join(err, s.volumes.Start(ctx, sc, res.Stopped, emit))
	if len(res.Stopped) > 0 {
		res.Downtime = s.journal.Now().Sub(began)
	}
	if errors.Is(err, mounting.ErrNotReady) {
		err = fmt.Errorf("volume %s of %s restored, but %w", in.Volume, in.Release, err)
	}
	return err
}

// restorePoint keeps the volume's files as its restore point (point), recorded as a step of op
// so a resume does not take it again; it returns the point's path. A restore without one removes
// the older point: it would undo to the files of before an earlier restore.
func (s *Service) restorePoint(ctx context.Context, in restoreInput, op *release.Operation, m mounts.Mounter, point bool, emit progress.Emit) (string, error) {
	switch {
	case point:
		emit.Send(resource.KindVolume, in.Volume, progress.PhaseCreate, "keeping its files as a restore point")
		path, err := s.saveRestorePoint(ctx, in, m)
		if err != nil {
			return path, err
		}
		op.Steps = append(op.Steps, release.Step{Kind: resource.KindVolume, Name: in.Volume, Action: RestorePointStep, Status: release.StepDone})
		return path, s.journal.Store.SaveOperationSteps(ctx, op.Release, op.ID, op.Steps)
	case in.pointTaken:
		return s.files.RestorePoint(in.Release, in.Volume), nil
	case !in.Undo:
		if err := s.files.Remove(s.files.RestorePoint(in.Release, in.Volume)); err != nil {
			return "", err
		}
	}
	return "", nil
}

// writeRestore empties the volume (recreated, without Merge) and writes the backup into it. Its
// errors are errWrite: the volume may be half written.
func (s *Service) writeRestore(ctx context.Context, in restoreInput, p restorePlan, emit progress.Emit) error {
	if !in.Merge {
		if err := s.env.RecreateVolume(progress.With(ctx, emit), s.runtime, in.Release, p.vol, p.recreate); err != nil {
			return fmt.Errorf("recreate volume %s: %w: %w", in.Volume, errWrite, err)
		}
	}
	emit.Send(resource.KindVolume, in.Volume, progress.PhaseCreate, "writing "+in.Name)
	if err := s.importBackup(ctx, in, p.ms[p.dst]); err != nil {
		return fmt.Errorf("restore volume %s: %w: %w", in.Volume, errWrite, err)
	}
	return nil
}

// keepStopped handles a restore that failed writing the volume, err: the volume may be empty or half
// written, so its workloads stay stopped and the release is paused, which keeps the reconciler from
// starting them, as an interrupted restore that cannot be finished does (resumeRestore).
func (s *Service) keepStopped(ctx context.Context, rel release.Release, in restoreInput, res *mounting.Result, err error) error {
	rel.Paused, rel.UpdatedAt = true, s.journal.Now()
	again := "restore it again"
	if res.RestorePoint != "" || in.Undo {
		again += fmt.Sprintf(" (or 'karga volume undo-restore %s %s')", in.Release, in.Volume)
	}
	err = fmt.Errorf("%w; volume %s may be empty or half written, so %s stay stopped and %s is paused: %s, then 'karga resume %s'",
		err, in.Volume, strings.Join(res.Stopped, ", "), in.Release, again, in.Release)
	return errors.Join(err, s.journal.Store.SaveRelease(context.WithoutCancel(ctx), rel))
}
