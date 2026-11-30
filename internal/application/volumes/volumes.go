// Package volumes copies a release's volume data in and out: backups, restores, their restore
// points, and the recovery of either when karga-server stopped during one. It shares the release
// service's journal, so an operation on a volume holds its release like any other.
package volumes

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-server/internal/application/deployment"
	"github.com/hasankaradmir/karga-server/internal/application/journal"
	"github.com/hasankaradmir/karga-server/internal/domain/planning"
	"github.com/hasankaradmir/karga-server/internal/domain/release"
	homedir "github.com/hasankaradmir/karga-server/internal/home"
	"github.com/hasankaradmir/karga-server/internal/ports"
)

// ErrNotReady: the backup or restore did its work, but workloads it started again did not get ready.
var ErrNotReady = errors.New("not ready")

// Secrets writes the Secret files of a revision back from the state, for a volume recreated to
// restore into (the release service does it).
type Secrets interface {
	RestoreSecrets(rel string, revision int, rs []resource.Resource) error
}

// Deps are what the volume service is made of.
type Deps struct {
	Journal *journal.Journal
	Runtime ports.Runtime
	Env     *deployment.Env
	Home    string
	Redact  func(string)
	Secrets Secrets
}

// Service copies volume data in and out.
type Service struct {
	*journal.Journal
	rt      ports.Runtime
	env     *deployment.Env
	home    string
	redact  func(string)
	secrets Secrets
	// FreeSpace is how many bytes can still be written below a directory (statfs; tests replace it).
	FreeSpace func(dir string) (uint64, error)
}

// New returns the volume service of d.
func New(d Deps) *Service {
	return &Service{Journal: d.Journal, rt: d.Runtime, env: d.Env, home: d.Home, redact: d.Redact, secrets: d.Secrets,
		FreeSpace: freeSpace}
}

// VolumeBackupRequest copies a volume's files out, as a gzip-compressed tar. The workloads writing
// to it, and those that depend on them, are stopped for a consistent copy unless Live.
type VolumeBackupRequest struct {
	Release, Volume string
	Live            bool
}

// VolumeRestoreRequest writes a backup into a volume. Force restores a backup of another volume.
// Merge writes it over the volume's files; NoRestorePoint keeps none.
type VolumeRestoreRequest struct {
	Release, Volume string
	Force, Merge    bool
	NoRestorePoint  bool
	// Name names the backup in messages (its file name).
	Name string
}

// VolumeResult is what a volume backup or restore did.
type VolumeResult struct {
	// Stopped are the workloads stopped meanwhile, in the order they started again.
	Stopped []string
	// Downtime is from the first stop until the last of them was ready.
	Downtime time.Duration
	// RestorePoint is where a restore kept the volume's previous files.
	RestorePoint string
}

type mounter struct {
	name, runtime, path string
	readOnly            bool
}

// mounters lists the workloads of a release that mount volume.
func (s *Service) mounters(ctx context.Context, rel, volume string) ([]mounter, error) {
	applied, err := s.Store.ListResources(ctx, rel)
	if err != nil {
		return nil, err
	}
	var out []mounter
	known := false
	for _, a := range applied {
		known = known || (a.Kind == resource.KindVolume && a.Name == volume)
		if a.Kind != resource.KindWorkload {
			continue
		}
		r, err := resource.DecodeStored(a.Spec)
		if err != nil {
			return nil, err
		}
		for _, m := range r.Spec.(*resource.WorkloadSpec).Mounts {
			if m.Volume == volume {
				out = append(out, mounter{a.Name, a.RuntimeName, m.MountPath, m.ReadOnly})
			}
		}
	}
	switch {
	case !known:
		return nil, fmt.Errorf("release %s has no volume %q: %w", rel, volume, ports.ErrNotFound)
	case len(out) == 0:
		return nil, fmt.Errorf("no workload of release %s mounts volume %q, so it cannot be copied", rel, volume)
	}
	return out, nil
}

// scope is what a volume operation stops and starts again: workloads in start order (those they
// depend on first), with their containers and specs.
type scope struct {
	order     []string
	container map[string]string
	spec      map[string]*resource.WorkloadSpec
}

// scopeOf is the mounters (only those writing to the volume, with writers) and every workload
// that depends on them through dependsOn. The dependencies come from the current revision's
// manifest (the applied specs leave dependsOn out); containers and specs from what is applied.
func (s *Service) scopeOf(ctx context.Context, rel string, ms []mounter, writers bool) (scope, error) {
	r, err := s.Store.GetRelease(ctx, rel)
	if err != nil {
		return scope{}, err
	}
	rev, err := s.Store.GetRevision(ctx, rel, r.CurrentRevision)
	if err != nil {
		return scope{}, err
	}
	rs, err := planning.DecodeManifest(rev.Manifest)
	if err != nil {
		return scope{}, err
	}
	applied, err := s.Store.ListResources(ctx, rel)
	if err != nil {
		return scope{}, err
	}
	sc := scope{container: map[string]string{}, spec: map[string]*resource.WorkloadSpec{}}
	for _, a := range applied {
		if a.Kind != resource.KindWorkload {
			continue
		}
		r, err := resource.DecodeStored(a.Spec)
		if err != nil {
			return scope{}, err
		}
		sc.container[a.Name], sc.spec[a.Name] = a.RuntimeName, r.Spec.(*resource.WorkloadSpec)
	}
	var names []string
	for _, m := range ms {
		if !writers || !m.readOnly {
			names = append(names, m.name)
		}
	}
	order, err := deployment.WithDependents(rs, names)
	for _, n := range order {
		if _, ok := sc.container[n]; ok { // applied: it has a container to stop
			sc.order = append(sc.order, n)
		}
	}
	return sc, err
}

// stop stops the running workloads of sc, dependents first, and returns those it stopped in start
// order.
func stop(ctx context.Context, rt ports.Runtime, sc scope, emit func(kind resource.Kind, name string, phase deployment.Phase, detail string)) ([]string, error) {
	var stopped []string
	for _, n := range slices.Backward(sc.order) {
		st, err := rt.GetWorkload(ctx, sc.container[n])
		if errors.Is(err, ports.ErrNotFound) {
			continue
		}
		if err != nil {
			return stopped, err
		}
		if st.State != ports.StateRunning {
			continue
		}
		emit(resource.KindWorkload, n, deployment.PhaseStop, "stopping "+sc.container[n])
		if err := rt.StopWorkload(ctx, sc.container[n], 0); err != nil {
			return stopped, err
		}
		stopped = slices.Insert(stopped, 0, n)
	}
	return stopped, nil
}

// notRunning returns the workloads of sc whose containers exist but do not run, in start order.
func notRunning(ctx context.Context, rt ports.Runtime, sc scope) ([]string, error) {
	var out []string
	for _, n := range sc.order {
		st, err := rt.GetWorkload(ctx, sc.container[n])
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

// start starts the workloads stopped, in order, each once it is ready: those after it may need it.
// One that does not get ready fails it with ErrNotReady; the others are started all the same.
func (s *Service) start(ctx context.Context, rt ports.Runtime, sc scope, stopped []string, emit func(kind resource.Kind, name string, phase deployment.Phase, detail string)) error {
	var errs []error
	for _, n := range stopped {
		emit(resource.KindWorkload, n, deployment.PhaseStart, "starting "+sc.container[n])
		err := rt.StartWorkload(context.WithoutCancel(ctx), sc.container[n])
		if err == nil {
			// The wait reports what it waits for, as a deployment's does.
			err = s.env.WaitReady(deployment.WithProgress(ctx, toEvent(emit)), rt, map[string]*resource.WorkloadSpec{sc.container[n]: sc.spec[n]}, 0)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("workload %s did not get ready: %w: %w", n, ErrNotReady, err))
			continue
		}
		emit(resource.KindWorkload, n, deployment.PhaseDone, "start") // the CLI prints "start done"
	}
	return errors.Join(errs...)
}

// emitter sends progress events to fn (nil: none).
func emitter(fn func(deployment.Event)) func(kind resource.Kind, name string, phase deployment.Phase, detail string) {
	return func(kind resource.Kind, name string, phase deployment.Phase, detail string) {
		if fn != nil {
			fn(deployment.Event{Kind: kind, Name: name, Phase: phase, Detail: detail})
		}
	}
}

// Backup writes req.Volume to w. A live copy only reads: it holds nothing, so a slow client never
// blocks the release. Otherwise the workloads writing to the volume, and those that depend on
// them, are stopped, and the release held as an operation, only while the copy is made: it goes
// to a temporary file under $KARGA_HOME/tmp, the workloads run again, ready, and the file is sent
// after. The file is sent when they do not get ready too (ErrNotReady): the copy is complete.
func (s *Service) Backup(ctx context.Context, req VolumeBackupRequest, w io.Writer, progress func(deployment.Event)) (*VolumeResult, error) {
	res := &VolumeResult{}
	if req.Live {
		ms, err := s.mounters(ctx, req.Release, req.Volume)
		if err != nil {
			return nil, err
		}
		s.Log.Info("volume backup", "release", req.Release, "volume", req.Volume, "user", journal.ActorOf(ctx))
		return res, s.write(ctx, req, ms[0], w)
	}
	dir := homedir.Layout(s.home).Tmp()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, "karga-backup-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close(); _ = os.Remove(f.Name()) }()
	err = s.stopped(ctx, req, f, res, emitter(progress))
	if err != nil && !errors.Is(err, ErrNotReady) {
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
func (s *Service) stopped(ctx context.Context, req VolumeBackupRequest, w io.Writer, res *VolumeResult, emit func(kind resource.Kind, name string, phase deployment.Phase, detail string)) (err error) {
	unlock, err := s.Locks.Lock(ctx, req.Release)
	if err != nil {
		return err
	}
	defer unlock()
	ms, err := s.mounters(ctx, req.Release, req.Volume)
	if err != nil {
		return err
	}
	sc, err := s.scopeOf(ctx, req.Release, ms, true)
	if err != nil {
		return err
	}
	rel, err := s.Store.GetRelease(ctx, req.Release)
	if err != nil {
		return err
	}
	op, err := s.Begin(ctx, req.Release, release.OpVolumeBackup, rel.CurrentRevision, false, release.Options{BackupVolume: req.Volume})
	if err != nil {
		return err
	}
	defer func() { op.Downtime = res.Downtime; s.Finish(ctx, op, err) }()
	rt := s.rt
	began := s.Now()
	res.Stopped, err = stop(ctx, rt, sc, emit)
	if err == nil {
		emit(resource.KindVolume, req.Volume, deployment.PhaseCreate, "copying")
		err = s.write(ctx, req, ms[0], w)
	}
	// The workloads run again also when the client went away mid-copy (Ctrl-C): that stops the copy only.
	err = errors.Join(err, s.start(context.WithoutCancel(ctx), rt, sc, res.Stopped, emit))
	if len(res.Stopped) > 0 {
		res.Downtime = s.Now().Sub(began)
	}
	return err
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
// restore ends: an interrupted one is finished when karga-server starts again.
func (s *Service) Restore(ctx context.Context, req VolumeRestoreRequest, r io.Reader, progress func(deployment.Event)) (*VolumeResult, error) {
	from, err := s.Keep(r)
	if err != nil {
		return nil, err
	}
	unlock, err := s.Locks.Lock(ctx, req.Release)
	if err != nil {
		_ = os.Remove(from)
		return nil, err
	}
	defer unlock()
	return s.restore(ctx, restoreInput{Release: req.Release, Volume: req.Volume, Name: cmp.Or(req.Name, "the backup"), From: from,
		Force: req.Force, Merge: req.Merge, NoRestorePoint: req.NoRestorePoint}, emitter(progress), false)
}

// UndoRestore puts back the files req.Volume had before its last restore, the way a restore does.
// It keeps no restore point of its own, and the restore point stays.
func (s *Service) UndoRestore(ctx context.Context, release, volume string, progress func(deployment.Event)) (*VolumeResult, error) {
	unlock, err := s.Locks.Lock(ctx, release)
	if err != nil {
		return nil, err
	}
	defer unlock()
	from := RestorePointPath(s.home, release, volume)
	if _, err := os.Stat(from); errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("volume %s of %s has no restore point (a restore keeps one): %w", volume, release, ports.ErrNotFound)
	}
	res, err := s.restore(ctx, restoreInput{Release: release, Volume: volume, Name: "its restore point", From: from, Force: true,
		NoRestorePoint: true, Undo: true}, emitter(progress), false)
	if res != nil {
		res.RestorePoint = from
	}
	return res, err
}

// Keep copies an uploaded backup to KARGA_HOME/restores, so a restore can be finished from it.
func (s *Service) Keep(r io.Reader) (string, error) {
	dir := homedir.Layout(s.home).Restores()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, "restore-*.tar.gz")
	if err != nil {
		return "", err
	}
	_, err = io.Copy(f, r)
	err = errors.Join(err, f.Sync(), f.Close())
	if err != nil {
		_ = os.Remove(f.Name())
		return "", fmt.Errorf("keeping the backup: %w", err)
	}
	return f.Name(), nil
}

// restore runs one restore of a release the caller holds; resumed finishes one an earlier process
// left running.
func (s *Service) restore(ctx context.Context, in restoreInput, emit func(kind resource.Kind, name string, phase deployment.Phase, detail string), resumed bool) (res *VolumeResult, err error) {
	res = &VolumeResult{}
	begun := false
	if !in.Undo {
		defer func() {
			// A crash leaves it for the resume, and so does a resume that fails before it begins:
			// the interrupted operation is still running, and the next start resumes it from here.
			if !resumed || begun {
				_ = os.Remove(in.From)
			}
		}()
	}
	point := !in.NoRestorePoint && !in.pointTaken
	p, err := s.planRestore(ctx, in, point)
	if err != nil {
		return nil, err
	}
	rel, sc := p.rel, p.sc
	op, err := s.Begin(ctx, in.Release, release.OpVolumeRestore, rel.CurrentRevision, resumed, release.Options{Restore: &release.RestoreOptions{
		Volume: in.Volume, From: in.From, Name: in.Name, Merge: in.Merge, NoRestorePoint: in.NoRestorePoint, Undo: in.Undo}})
	if err != nil {
		return nil, err
	}
	begun = true
	defer func() { op.Downtime = res.Downtime; s.Finish(ctx, op, err) }()
	rt := s.rt
	began := s.Now()
	defer func() {
		if errors.Is(err, errWrite) {
			err = s.keepStopped(ctx, rel, in, res, err)
			return
		}
		err = errors.Join(err, s.start(ctx, rt, sc, res.Stopped, emit))
		if len(res.Stopped) > 0 {
			res.Downtime = s.Now().Sub(began)
		}
		if errors.Is(err, ErrNotReady) {
			err = fmt.Errorf("volume %s of %s restored, but %w", in.Volume, in.Release, err)
		}
	}()
	if res.Stopped, err = stop(ctx, rt, sc, emit); err != nil {
		return res, err
	}
	if resumed {
		// The interrupted restore had stopped them already: they are all started again, in order.
		res.Stopped = sc.order
	}
	if res.RestorePoint, err = s.restorePoint(ctx, in, &op, p.ms[0], point, emit); err != nil {
		return res, err
	}
	return res, s.writeRestore(ctx, in, p, emit)
}

// restorePlan is what a restore works with, read before anything changes.
type restorePlan struct {
	ms       []mounter
	sc       scope
	dst      int // the mounter that writes
	rel      release.Release
	vol      ports.VolumeRequest // recreated (not with Merge), and the workloads mounting it
	recreate []deployment.Mounter
}

// planRestore reads what restore in needs and refuses, before anything changes, what can be
// refused: a volume nothing can write to, a bad backup, no room for the restore point.
func (s *Service) planRestore(ctx context.Context, in restoreInput, point bool) (p restorePlan, err error) {
	if p.ms, err = s.mounters(ctx, in.Release, in.Volume); err != nil {
		return p, err
	}
	if p.sc, err = s.scopeOf(ctx, in.Release, p.ms, false); err != nil {
		return p, err
	}
	if p.dst = slices.IndexFunc(p.ms, func(m mounter) bool { return !m.readOnly }); p.dst < 0 {
		return p, fmt.Errorf("every workload mounts volume %q read-only; nothing can write to it", in.Volume)
	}
	if err := s.checkBackup(in); err != nil {
		return p, err
	}
	if p.rel, err = s.Store.GetRelease(ctx, in.Release); err != nil {
		return p, err
	}
	if !in.Merge {
		if p.vol, p.recreate, err = s.recreatePlan(ctx, in.Release, in.Volume); err != nil {
			return p, err
		}
	}
	if point {
		if err := s.roomForRestorePoint(in.From); err != nil {
			return p, err
		}
	}
	return p, nil
}

// restorePoint keeps the volume's files as its restore point (point), recorded as a step of op
// so a resume does not take it again; it returns the point's path. A restore without one removes
// the older point: it would undo to the files of before an earlier restore.
func (s *Service) restorePoint(ctx context.Context, in restoreInput, op *release.Operation, m mounter, point bool, emit func(kind resource.Kind, name string, phase deployment.Phase, detail string)) (string, error) {
	switch {
	case point:
		emit(resource.KindVolume, in.Volume, deployment.PhaseCreate, "keeping its files as a restore point")
		path, err := s.saveRestorePoint(ctx, in, m)
		if err != nil {
			return path, err
		}
		op.Steps = append(op.Steps, release.Step{Kind: resource.KindVolume, Name: in.Volume, Action: RestorePointStep, Status: release.StepDone})
		return path, s.Store.SaveOperationSteps(ctx, op.Release, op.ID, op.Steps)
	case in.pointTaken:
		return RestorePointPath(s.home, in.Release, in.Volume), nil
	case !in.Undo:
		if err := os.Remove(RestorePointPath(s.home, in.Release, in.Volume)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	return "", nil
}

// writeRestore empties the volume (recreated, without Merge) and writes the backup into it. Its
// errors are errWrite: the volume may be half written.
func (s *Service) writeRestore(ctx context.Context, in restoreInput, p restorePlan, emit func(kind resource.Kind, name string, phase deployment.Phase, detail string)) error {
	if !in.Merge {
		if err := s.env.RecreateVolume(deployment.WithProgress(ctx, toEvent(emit)), s.rt, in.Release, p.vol, p.recreate); err != nil {
			return fmt.Errorf("recreate volume %s: %w: %w", in.Volume, errWrite, err)
		}
	}
	emit(resource.KindVolume, in.Volume, deployment.PhaseCreate, "writing "+in.Name)
	if err := s.importBackup(ctx, in, p.ms[p.dst]); err != nil {
		return fmt.Errorf("restore volume %s: %w: %w", in.Volume, errWrite, err)
	}
	return nil
}

// toEvent turns an emitter back into an event callback, for code that reports through a context.
func toEvent(emit func(kind resource.Kind, name string, phase deployment.Phase, detail string)) func(deployment.Event) {
	return func(e deployment.Event) { emit(e.Kind, e.Name, e.Phase, e.Detail) }
}

// recreatePlan is what emptying the volume recreates: its Docker volume as applied, and the
// workloads mounting it as applied, with their revisions' files.
func (s *Service) recreatePlan(ctx context.Context, rel, volume string) (ports.VolumeRequest, []deployment.Mounter, error) {
	applied, err := s.Store.ListResources(ctx, rel)
	if err != nil {
		return ports.VolumeRequest{}, nil, err
	}
	var vol ports.VolumeRequest
	var out []deployment.Mounter
	paths := map[int]map[planning.Key]string{}
	for _, a := range applied {
		r, err := resource.DecodeStored(a.Spec)
		if err != nil && (a.Kind == resource.KindVolume || a.Kind == resource.KindWorkload) {
			return vol, nil, err
		}
		switch spec := r.Spec.(type) {
		case *resource.VolumeSpec:
			if a.Name == volume {
				vol = deployment.VolumeRequest(rel, a.Revision, a.Name, spec)
			}
		case *resource.WorkloadSpec:
			if !slices.ContainsFunc(spec.Mounts, func(m resource.Mount) bool { return m.Volume == volume }) {
				continue
			}
			if paths[a.Revision] == nil {
				if paths[a.Revision], err = s.revisionFiles(ctx, rel, a.Revision); err != nil {
					return vol, nil, err
				}
			}
			out = append(out, deployment.Mounter{Name: a.Name, Container: a.RuntimeName, Digest: a.Digest, Revision: a.Revision, Spec: spec, Paths: paths[a.Revision]})
		}
	}
	return vol, out, nil
}

// revisionFiles materializes a revision's Config and Secret files again (they are its own: the
// containers of that revision mount them) and returns where they are.
func (s *Service) revisionFiles(ctx context.Context, rel string, revision int) (map[planning.Key]string, error) {
	rev, err := s.Store.GetRevision(ctx, rel, revision)
	if err != nil {
		return nil, fmt.Errorf("revision %d: %w", revision, err)
	}
	rs, err := planning.DecodeManifest(rev.Manifest)
	if err != nil {
		return nil, err
	}
	if err := s.secrets.RestoreSecrets(rel, revision, rs); err != nil {
		return nil, err
	}
	return deployment.Materialize(s.home, rel, revision, rs, s.redact)
}

// keepStopped handles a restore that failed writing the volume, err: the volume may be empty or half
// written, so its workloads stay stopped and the release is paused, which keeps the reconciler from
// starting them, as an interrupted restore that cannot be finished does (resumeRestore).
func (s *Service) keepStopped(ctx context.Context, rel release.Release, in restoreInput, res *VolumeResult, err error) error {
	rel.Paused, rel.UpdatedAt = true, s.Now()
	again := "restore it again"
	if res.RestorePoint != "" || in.Undo {
		again += fmt.Sprintf(" (or 'karga volume undo-restore %s %s')", in.Release, in.Volume)
	}
	err = fmt.Errorf("%w; volume %s may be empty or half written, so %s stay stopped and %s is paused: %s, then 'karga resume %s'",
		err, in.Volume, strings.Join(res.Stopped, ", "), in.Release, again, in.Release)
	return errors.Join(err, s.Store.SaveRelease(context.WithoutCancel(ctx), rel))
}
