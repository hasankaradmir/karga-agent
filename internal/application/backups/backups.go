// Package backups copies a release's volume out as a backup archive, and starts again what an
// interrupted backup had stopped. It shares the release service's journal, so a backup that stops
// workloads holds its release like any other operation.
package backups

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/application/journal"
	"github.com/hasankaradmir/karga-agent/internal/application/mounting"
	"github.com/hasankaradmir/karga-agent/internal/application/progress"
	"github.com/hasankaradmir/karga-agent/internal/domain/mounts"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// Deps are what the backup service is made of.
type Deps struct {
	Journal *journal.Journal
	Runtime ports.Runtime
	Volumes *mounting.Volumes
	Files   ports.VolumeFiles
}

// Service copies volumes out.
type Service struct {
	journal *journal.Journal
	runtime ports.Runtime
	volumes *mounting.Volumes
	files   ports.VolumeFiles
}

// New returns the backup service of d.
func New(d Deps) *Service {
	return &Service{journal: d.Journal, runtime: d.Runtime, volumes: d.Volumes, files: d.Files}
}

// Request copies a volume's files out, as a gzip-compressed tar. The workloads writing to it, and
// those that depend on them, are stopped for a consistent copy unless Live.
type Request struct {
	Release, Volume string
	Live            bool
}

// Backup writes req.Volume to w. A live copy only reads: it holds nothing, so a slow client never
// blocks the release. Otherwise the workloads writing to the volume, and those that depend on
// them, are stopped, and the release held as an operation, only while the copy is made: it goes
// to a temporary file under $KARGA_HOME/tmp, the workloads run again, ready, and the file is sent
// after. The file is sent when they do not get ready too (mounting.ErrNotReady): the copy is complete.
func (s *Service) Backup(ctx context.Context, req Request, w io.Writer, emit progress.Emit) (*mounting.Result, error) {
	res := &mounting.Result{}
	if req.Live {
		ms, err := s.volumes.Mounters(ctx, req.Release, req.Volume, "copied")
		if err != nil {
			return nil, err
		}
		s.journal.Log.Info("volume backup", "release", req.Release, "volume", req.Volume, "user", journal.ActorOf(ctx))
		return res, Write(ctx, s.runtime, s.journal.Now, req.Release, req.Volume, ms[0], w)
	}
	f, err := s.files.BackupCopy()
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close(); _ = s.files.Remove(f.Name()) }()
	err = s.stopped(ctx, req, f, res, emit)
	if err != nil && !errors.Is(err, mounting.ErrNotReady) {
		return nil, err
	}
	if _, serr := f.Seek(0, io.SeekStart); serr != nil {
		return nil, serr
	}
	if _, cerr := io.Copy(w, f); cerr != nil {
		return nil, cerr
	}
	if err != nil {
		return res, fmt.Errorf("volume %s of %s copied, but %w", req.Volume, req.Release, err)
	}
	return res, nil
}

// stopped copies req.Volume to w with the workloads writing to it, and those that depend on them,
// stopped, as an operation holding the release; they run again before it returns.
func (s *Service) stopped(ctx context.Context, req Request, w io.Writer, res *mounting.Result, emit progress.Emit) (err error) {
	unlock, err := s.journal.Locks.Lock(ctx, req.Release)
	if err != nil {
		return err
	}
	defer unlock()
	ms, err := s.volumes.Mounters(ctx, req.Release, req.Volume, "copied")
	if err != nil {
		return err
	}
	sc, err := s.volumes.Scope(ctx, req.Release, ms, true)
	if err != nil {
		return err
	}
	rel, err := s.journal.Store.GetRelease(ctx, req.Release)
	if err != nil {
		return err
	}
	op, err := s.journal.Begin(ctx, req.Release, release.OpVolumeBackup, rel.CurrentRevision, false, release.Options{BackupVolume: req.Volume})
	if err != nil {
		return err
	}
	defer func() { op.Downtime = res.Downtime; s.journal.Finish(ctx, op, err) }()
	began := s.journal.Now()
	res.Stopped, err = s.volumes.Stop(ctx, sc, emit)
	if err == nil {
		emit.Send(resource.KindVolume, req.Volume, progress.PhaseCreate, "copying")
		err = Write(ctx, s.runtime, s.journal.Now, req.Release, req.Volume, ms[0], w)
	}
	// The workloads run again also when the client went away mid-copy (Ctrl-C): that stops the copy only.
	err = errors.Join(err, s.volumes.Start(context.WithoutCancel(ctx), sc, res.Stopped, emit))
	if len(res.Stopped) > 0 {
		res.Downtime = s.journal.Now().Sub(began)
	}
	return err
}

// ResumeBackup starts again, in dependsOn order, the workloads an interrupted volume backup had
// stopped (SA-19): the reconciler would start them out of order, and not at all on a paused or
// failed release. The copy is not made again; the operation is aborted. A backup recorded without
// its volume (an older karga-agent's) leaves them to the reconciler, as before.
func (s *Service) ResumeBackup(ctx context.Context, rel release.Release, op release.Operation) error {
	if err := op.Abort("interrupted: karga-agent stopped"); err != nil {
		return err
	}
	if v := op.Options.BackupVolume; v != "" {
		stopped, err := s.stoppedBy(ctx, rel.Name, v)
		if errors.Is(err, ports.ErrUnavailable) {
			return err // stays running: the next try starts them
		}
		if err == nil {
			err = s.volumes.Start(ctx, stopped.scope, stopped.names, nil)
		}
		if err != nil {
			op.Error += "; starting the workloads it stopped: " + err.Error()
		} else if len(stopped.names) > 0 {
			op.Error += "; the workloads it stopped run again"
		}
	}
	return s.journal.Store.FinishOperation(ctx, op)
}

// stoppedWorkloads are the workloads of scope a backup of a volume left stopped, in start order.
type stoppedWorkloads struct {
	scope mounts.Scope
	names []string
}

// stoppedBy finds what a backup of volume of rel stops that does not run.
func (s *Service) stoppedBy(ctx context.Context, rel, volume string) (stoppedWorkloads, error) {
	ms, err := s.volumes.Mounters(ctx, rel, volume, "copied")
	if err != nil {
		return stoppedWorkloads{}, err
	}
	sc, err := s.volumes.Scope(ctx, rel, ms, true)
	if err != nil {
		return stoppedWorkloads{}, err
	}
	names, err := s.volumes.NotRunning(ctx, sc)
	return stoppedWorkloads{scope: sc, names: names}, err
}
