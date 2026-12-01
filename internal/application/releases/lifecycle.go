package releases

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/hasankaradmir/karga-sdk/packages"

	"github.com/hasankaradmir/karga-agent/internal/application/deployment"
	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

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

// render loads and renders a package for revision of release name: the archive a client sent, or
// else the package at path.
func (s *planner) render(ctx context.Context, name, path string, archive []byte, opts packages.Options) (deployInput, error) {
	revision, err := s.nextRevision(ctx, name)
	if err != nil {
		return deployInput{}, err
	}
	var p *packages.Package
	if archive != nil {
		p, err = packages.LoadArchive(bytes.NewReader(archive))
	} else {
		p, err = packages.Load(path)
	}
	if err != nil {
		return deployInput{}, invalid{err}
	}
	opts.ReleaseName, opts.Revision = name, revision
	opts.Host = packages.Host{ReleaseSubnets: s.env.ReleaseSubnets()}
	m, err := packages.Render(p, opts)
	if err != nil {
		return deployInput{}, invalid{err}
	}
	return deployInput{Name: name, Package: p.Metadata, PackageDigest: p.Digest, Overrides: m.Overrides,
		Values: m.Values, Resources: m.Resources(), Revision: revision, SecretPaths: m.SecretPaths, Notes: m.Notes}, nil
}

// valuesOptions are the render options for the values a client sent.
func valuesOptions(v Values) packages.Options {
	return packages.Options{Values: packages.ValueSources{Data: v.Files, Sets: v.Sets}, Strict: v.Strict}
}

// Install installs a package. Installing again with the same package and values is a no-op.
func (s *Lifecycle) Install(ctx context.Context, req InstallRequest, progress func(deployment.Event)) (*Result, error) {
	unlock, err := s.journal.Locks.Lock(ctx, req.Name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return s.install(ctx, req, progress)
}

func (s *Lifecycle) install(ctx context.Context, req InstallRequest, progress func(deployment.Event)) (*Result, error) {
	existing, err := s.revisions.getRelease(ctx, req.Name)
	if err != nil {
		return nil, err
	}
	in, err := s.planner.render(ctx, req.Name, req.Package, req.Archive, valuesOptions(req.Values))
	if err != nil {
		return nil, err
	}
	same, err := s.revisions.sameAsCurrent(ctx, existing, in)
	if err != nil {
		return nil, err
	}
	switch action, err := release.Install(existing, same); {
	case err != nil:
		return nil, err
	case action == release.InstallNoOp:
		cur := existing.CurrentRevision
		return &Result{Release: req.Name, Revision: cur, From: cur, Status: string(existing.Status), NoOp: true}, nil
	}
	in.CommonOptions, in.Type, in.Description, in.Existing, in.Progress = req.CommonOptions, release.OpInstall, "Install complete", existing, progress
	return s.deployer.deploy(ctx, in)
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

// Upgrade renders the package with new values and applies the difference.
func (s *Lifecycle) Upgrade(ctx context.Context, req UpgradeRequest, progress func(deployment.Event)) (*Result, error) {
	unlock, err := s.journal.Locks.Lock(ctx, req.Name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	existing, err := s.revisions.getRelease(ctx, req.Name)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		if req.Install {
			return s.install(ctx, InstallRequest{CommonOptions: req.CommonOptions, Name: req.Name, Package: req.Package, Values: req.Values}, progress)
		}
		return nil, fmt.Errorf("release %s: %w (use --install to create it)", req.Name, ports.ErrNotFound)
	}
	if err := existing.CanUpgrade(); err != nil {
		return nil, err
	}
	opts := valuesOptions(req.Values)
	if req.ReuseValues && existing.CurrentRevision > 0 {
		cur, err := s.journal.Store.GetRevision(ctx, req.Name, existing.CurrentRevision)
		if err != nil {
			return nil, err
		}
		// writeOnly values were never stored: they must be given again.
		hidden := redactedPaths(cur.Values)
		if len(hidden) > 0 {
			given, err := packages.Overrides(opts.Values, nil)
			if err != nil {
				return nil, err
			}
			var missing []string
			for _, p := range hidden {
				if !hasValue(given, p) {
					missing = append(missing, strings.Join(p, "."))
				}
			}
			if err := missingWriteOnly(missing); err != nil {
				return nil, err
			}
		}
		opts.Values.Base = dropValues(cur.Values, hidden)
	}
	in, err := s.planner.render(ctx, req.Name, req.Package, req.Archive, opts)
	if err != nil {
		return nil, err
	}
	in.CommonOptions, in.Type, in.Description, in.Existing = req.CommonOptions, release.OpUpgrade, "Upgrade complete", existing
	in.Strategy, in.Progress = req.Strategy, progress
	if in.unchanged, err = s.revisions.sameAsCurrent(ctx, existing, in); err != nil {
		return nil, err
	}
	return s.deployer.deploy(ctx, in)
}

// Rollback re-applies the desired state of an earlier revision as a new revision.
func (s *Lifecycle) Rollback(ctx context.Context, req RollbackRequest, progress func(deployment.Event)) (*Result, error) {
	unlock, err := s.journal.Locks.Lock(ctx, req.Name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	existing, err := s.revisions.getRelease(ctx, req.Name)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, fmt.Errorf("release %s: %w", req.Name, ports.ErrNotFound)
	}
	if err := existing.CanRollback(); err != nil {
		return nil, invalid{err}
	}
	target := req.Revision
	if target == 0 {
		revs, err := s.journal.Store.ListRevisions(ctx, req.Name)
		if err != nil {
			return nil, err
		}
		if target, err = release.RollbackTarget(*existing, revs); err != nil {
			return nil, err
		}
	}
	rev, err := s.journal.Store.GetRevision(ctx, req.Name, target)
	if err != nil {
		return nil, err
	}
	if rev.Status != release.RevisionDeployed {
		return nil, fmt.Errorf("revision %d of %s is %s; only deployed revisions can be rolled back to", target, req.Name, rev.Status)
	}
	rs, err := planning.DecodeManifest(rev.Manifest)
	if err != nil {
		return nil, err
	}
	if err := s.secrets.RestoreSecrets(req.Name, target, rs); err != nil {
		return nil, err
	}
	number, err := s.planner.nextRevision(ctx, req.Name)
	if err != nil {
		return nil, err
	}
	p := pkgOf(rev)
	return s.deployer.deploy(ctx, deployInput{
		CommonOptions: req.CommonOptions, Progress: progress, Name: req.Name, Type: release.OpRollback, Description: fmt.Sprintf("Rollback to %d", target),
		Package: p, PackageDigest: rev.PackageDigest, Overrides: rev.Values, Values: rev.ValuesAll,
		Resources: rs, Revision: number, Existing: existing, Strategy: req.Strategy, Notes: rev.Notes,
	})
}

// Uninstall removes the release's workloads and networks; volumes are kept unless DeleteVolumes or
// retention: delete. With KeepHistory the revisions stay and the release is marked uninstalled.
func (s *Lifecycle) Uninstall(ctx context.Context, req UninstallRequest) (*Result, error) {
	unlock, err := s.journal.Locks.Lock(ctx, req.Name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return s.uninstallRelease(ctx, req)
}

func (s *Lifecycle) uninstallRelease(ctx context.Context, req UninstallRequest) (*Result, error) {
	existing, err := s.revisions.getRelease(ctx, req.Name)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, fmt.Errorf("release %s: %w", req.Name, ports.ErrNotFound)
	}
	if existing.Status == release.StatusUninstalled {
		return nil, fmt.Errorf("%w: release %s is already uninstalled", ports.ErrConflict, req.Name)
	}
	rt := s.runtime
	res := &Result{Release: req.Name, Revision: existing.CurrentRevision, From: existing.CurrentRevision, DryRun: req.DryRun}
	if req.DryRun {
		res.Status = string(existing.Status)
		res.Plan, err = s.env.DeletePlan(ctx, rt, req.Name, req.DeleteVolumes)
		return res, err
	}
	op, err := s.journal.Begin(ctx, req.Name, release.OpUninstall, existing.CurrentRevision, req.Force,
		release.Options{DeleteVolumes: req.DeleteVolumes, KeepHistory: req.KeepHistory})
	if err != nil {
		return nil, err
	}
	err = s.uninstall(ctx, rt, *existing, req)
	s.journal.Finish(ctx, op, err)
	if err != nil {
		return nil, err
	}
	res.Status = string(release.StatusUninstalled)
	return res, nil
}

func (s *Lifecycle) uninstall(ctx context.Context, rt ports.Runtime, rel release.Release, req UninstallRequest) error {
	rel.ClearInterrupted()
	if err := rel.StartUninstall(); err != nil {
		return err
	}
	rel.UpdatedAt = s.journal.Now()
	if err := s.journal.Store.SaveRelease(ctx, rel); err != nil {
		return err
	}
	bg := context.WithoutCancel(ctx)
	if err := s.env.Delete(ctx, rt, req.Name, req.DeleteVolumes); err != nil {
		rel.Broke()
		return errors.Join(err, s.journal.Store.SaveRelease(bg, rel))
	}
	// The release is gone: a gateway that cannot drop its routes now does at its next sync.
	if err := s.env.SyncGateway(ctx, rt); err != nil {
		s.journal.Log.Warn("uninstall: sync the gateway", "release", req.Name, "error", err)
	}
	s.repairs.Reset(req.Name) // what was repaired, or given up on, is no more
	if req.DeleteVolumes {
		// The volumes' restore points go with them.
		if err := s.volumeFiles.RemoveRestorePoints(req.Name); err != nil {
			return err
		}
	}
	if !req.KeepHistory {
		return s.journal.Store.DeleteRelease(bg, req.Name)
	}
	rel.Uninstalled()
	rel.UpdatedAt = s.journal.Now()
	return s.journal.Store.InTx(bg, func(st ports.StateStore) error {
		applied, err := st.ListResources(bg, req.Name)
		if err != nil {
			return err
		}
		for _, a := range applied {
			if err := st.DeleteResource(bg, req.Name, a.Kind, a.Name); err != nil {
				return err
			}
		}
		return st.SaveRelease(bg, rel)
	})
}

// missingWriteOnly says which writeOnly values --reuse-values could not bring back, all at once.
func missingWriteOnly(paths []string) error {
	switch len(paths) {
	case 0:
		return nil
	case 1:
		return fmt.Errorf("%w: %s is writeOnly and was not stored; pass it again (--set %s=<value>, or -f with a values file kept out of git)",
			ports.ErrInvalid, paths[0], paths[0])
	}
	list := strings.Join(paths[:len(paths)-1], ", ") + " and " + paths[len(paths)-1]
	return fmt.Errorf("%w: %s are writeOnly and were not stored; pass them again (--set, or -f with a values file kept out of git)",
		ports.ErrInvalid, list)
}
