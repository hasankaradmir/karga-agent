// What a restore reads before it changes anything.

package restores

import (
	"context"
	"fmt"
	"slices"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/application/deployment"
	"github.com/hasankaradmir/karga-agent/internal/domain/mounts"
	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// restorePlan is what a restore works with, read before anything changes.
type restorePlan struct {
	ms       []mounts.Mounter
	sc       mounts.Scope
	dst      int // the mounter that writes
	rel      release.Release
	vol      ports.VolumeRequest // recreated (not with Merge), and the workloads mounting it
	recreate []deployment.Mounter
}

// planRestore reads what restore in needs and refuses, before anything changes, what can be
// refused: a volume nothing can write to, a bad backup, no room for the restore point.
func (s *Service) planRestore(ctx context.Context, in restoreInput, point bool) (p restorePlan, err error) {
	if p.ms, err = s.volumes.Mounters(ctx, in.Release, in.Volume, "restored"); err != nil {
		return p, err
	}
	if p.sc, err = s.volumes.Scope(ctx, in.Release, p.ms, false); err != nil {
		return p, err
	}
	if p.dst = slices.IndexFunc(p.ms, func(m mounts.Mounter) bool { return !m.ReadOnly }); p.dst < 0 {
		return p, fmt.Errorf("every workload mounts volume %q read-only; nothing can write to it", in.Volume)
	}
	if err := s.checkBackup(in); err != nil {
		return p, err
	}
	if p.rel, err = s.journal.Store.GetRelease(ctx, in.Release); err != nil {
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

// recreatePlan is what emptying the volume recreates: its Docker volume as applied, and the
// workloads mounting it as applied, with their revisions' files.
func (s *Service) recreatePlan(ctx context.Context, rel, volume string) (ports.VolumeRequest, []deployment.Mounter, error) {
	applied, err := s.journal.Store.ListResources(ctx, rel)
	if err != nil {
		return ports.VolumeRequest{}, nil, err
	}
	var set recreateSet
	paths := map[int]map[planning.Key]string{}
	for _, a := range applied {
		if err := s.addToRecreate(ctx, rel, volume, a, paths, &set); err != nil {
			return set.vol, nil, err
		}
	}
	return set.vol, set.mounters, nil
}

// recreateSet is what emptying a volume recreates: the volume, and the workloads mounting it.
type recreateSet struct {
	vol      ports.VolumeRequest
	mounters []deployment.Mounter
}

// addToRecreate adds applied resource a of release rel to set if it is volume or mounts it (with
// its revision's files, made once per revision in paths).
func (s *Service) addToRecreate(ctx context.Context, rel, volume string, a release.AppliedResource, paths map[int]map[planning.Key]string, set *recreateSet) error {
	r, err := resource.DecodeStored(a.Spec)
	if err != nil && (a.Kind == resource.KindVolume || a.Kind == resource.KindWorkload) {
		return err
	}
	switch spec := r.Spec.(type) {
	case *resource.VolumeSpec:
		if a.Name == volume {
			set.vol = deployment.VolumeRequest(rel, a.Revision, a.Name, spec)
		}
	case *resource.WorkloadSpec:
		if !mountsVolume(spec, volume) {
			return nil
		}
		files, err := s.cachedFiles(ctx, rel, a.Revision, paths)
		if err != nil {
			return err
		}
		set.mounters = append(set.mounters, deployment.Mounter{Name: a.Name, Container: a.RuntimeName, Digest: a.Digest, Revision: a.Revision, Spec: spec, Paths: files})
	}
	return nil
}

// mountsVolume reports whether workload spec mounts volume.
func mountsVolume(spec *resource.WorkloadSpec, volume string) bool {
	return slices.ContainsFunc(spec.Mounts, func(m resource.Mount) bool { return m.Volume == volume })
}

// cachedFiles is revisionFiles of revision, made once per revision in cache.
func (s *Service) cachedFiles(ctx context.Context, rel string, revision int, cache map[int]map[planning.Key]string) (map[planning.Key]string, error) {
	if files := cache[revision]; files != nil {
		return files, nil
	}
	files, err := s.revisionFiles(ctx, rel, revision)
	if err != nil {
		return nil, err
	}
	cache[revision] = files
	return files, nil
}

// revisionFiles materializes a revision's Config and Secret files again (they are its own: the
// containers of that revision mount them) and returns where they are.
func (s *Service) revisionFiles(ctx context.Context, rel string, revision int) (map[planning.Key]string, error) {
	rev, err := s.journal.Store.GetRevision(ctx, rel, revision)
	if err != nil {
		return nil, fmt.Errorf("revision %d: %w", revision, err)
	}
	rs, err := planning.DecodeManifest(rev.Manifest)
	if err != nil {
		return nil, err
	}
	return s.materials.Restore(rel, revision, rs, s.secrets.RestoreSecrets)
}
