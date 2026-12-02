package releases

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/hasankaradmir/karga-agent/internal/application/progress"
	"github.com/hasankaradmir/karga-agent/internal/domain/fault"

	"github.com/hasankaradmir/karga-agent/internal/application/deploying"
	"github.com/hasankaradmir/karga-agent/internal/application/secrets"

	"github.com/hasankaradmir/karga-sdk/packages"

	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// valuesOptions are the render options for the values a client sent.
func valuesOptions(v Values) packages.Options {
	return packages.Options{Values: packages.ValueSources{Data: v.Files, Sets: v.Sets}, Strict: v.Strict}
}

// Install installs a package. Installing again with the same package and values is a no-op.
func (lc *Lifecycle) Install(ctx context.Context, req InstallRequest, progress progress.Emit) (*Result, error) {
	unlock, err := lc.journal.Locks.Lock(ctx, req.Name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return lc.install(ctx, req, progress)
}

func (lc *Lifecycle) install(ctx context.Context, req InstallRequest, progress progress.Emit) (*Result, error) {
	existing, err := lc.revisions.GetRelease(ctx, req.Name)
	if err != nil {
		return nil, err
	}
	input, err := lc.planner.Render(ctx, req.Name, req.Package, req.Archive, valuesOptions(req.Values))
	if err != nil {
		return nil, err
	}
	same, err := lc.revisions.SameAsCurrent(ctx, existing, input)
	if err != nil {
		return nil, err
	}
	switch action, err := release.Install(existing, same); {
	case err != nil:
		return nil, err
	case action == release.InstallNoOp:
		current := existing.CurrentRevision
		return &Result{Release: req.Name, Revision: current, From: current, Status: string(existing.Status), NoOp: true}, nil
	}
	input.CommonOptions, input.Type, input.Description, input.Existing, input.Progress = req.CommonOptions, release.OpInstall, "Install complete", existing, progress
	return lc.deployer.Deploy(ctx, input)
}

// Upgrade renders the package with new values and applies the difference.
func (lc *Lifecycle) Upgrade(ctx context.Context, req UpgradeRequest, progress progress.Emit) (*Result, error) {
	unlock, err := lc.journal.Locks.Lock(ctx, req.Name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	existing, err := lc.revisions.GetRelease(ctx, req.Name)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		if req.Install {
			return lc.install(ctx, InstallRequest{CommonOptions: req.CommonOptions, Name: req.Name, Package: req.Package, Values: req.Values}, progress)
		}
		return nil, fmt.Errorf("release %s: %w (use --install to create it)", req.Name, ports.ErrNotFound)
	}
	if err := existing.CanUpgrade(); err != nil {
		return nil, err
	}
	options := valuesOptions(req.Values)
	if req.ReuseValues && existing.CurrentRevision > 0 {
		if err := lc.reuseValues(ctx, req.Name, existing.CurrentRevision, &options); err != nil {
			return nil, err
		}
	}
	input, err := lc.planner.Render(ctx, req.Name, req.Package, req.Archive, options)
	if err != nil {
		return nil, err
	}
	input.CommonOptions, input.Type, input.Description, input.Existing = req.CommonOptions, release.OpUpgrade, "Upgrade complete", existing
	input.Strategy, input.Progress = req.Strategy, progress
	if input.Unchanged, err = lc.revisions.SameAsCurrent(ctx, existing, input); err != nil {
		return nil, err
	}
	return lc.deployer.Deploy(ctx, input)
}

// reuseValues bases options on the values of revision of release name. writeOnly values were
// never stored: they must be given again.
func (lc *Lifecycle) reuseValues(ctx context.Context, name string, revision int, options *packages.Options) error {
	current, err := lc.journal.Store.GetRevision(ctx, name, revision)
	if err != nil {
		return err
	}
	hidden := secrets.MaskedPaths(current.Values)
	if len(hidden) > 0 {
		given, err := packages.Overrides(options.Values, nil)
		if err != nil {
			return err
		}
		if err := missingWriteOnly(missingWriteOnlyPaths(hidden, given)); err != nil {
			return err
		}
	}
	options.Values.Base = secrets.DropValues(current.Values, hidden)
	return nil
}

// missingWriteOnlyPaths are the writeOnly paths of hidden the given values leave out, dotted.
func missingWriteOnlyPaths(hidden [][]string, given map[string]any) []string {
	var missing []string
	for _, p := range hidden {
		if !secrets.HasValue(given, p) {
			missing = append(missing, strings.Join(p, "."))
		}
	}
	return missing
}

// Rollback re-applies the desired state of an earlier revision as a new revision.
func (lc *Lifecycle) Rollback(ctx context.Context, req RollbackRequest, progress progress.Emit) (*Result, error) {
	unlock, err := lc.journal.Locks.Lock(ctx, req.Name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	existing, err := lc.revisions.GetRelease(ctx, req.Name)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, fmt.Errorf("release %s: %w", req.Name, ports.ErrNotFound)
	}
	if err := existing.CanRollback(); err != nil {
		return nil, fault.Invalid(err)
	}
	target := req.Revision
	if target == 0 {
		history, err := lc.journal.Store.ListRevisions(ctx, req.Name)
		if err != nil {
			return nil, err
		}
		if target, err = release.RollbackTarget(*existing, history); err != nil {
			return nil, err
		}
	}
	rev, err := lc.journal.Store.GetRevision(ctx, req.Name, target)
	if err != nil {
		return nil, err
	}
	if rev.Status != release.RevisionDeployed {
		return nil, fmt.Errorf("revision %d of %s is %s; only deployed revisions can be rolled back to", target, req.Name, rev.Status)
	}
	resources, err := planning.DecodeManifest(rev.Manifest)
	if err != nil {
		return nil, err
	}
	if err := lc.secrets.RestoreSecrets(req.Name, target, resources); err != nil {
		return nil, err
	}
	number, err := lc.planner.NextRevision(ctx, req.Name)
	if err != nil {
		return nil, err
	}
	p := deploying.PackageOf(rev)
	return lc.deployer.Deploy(ctx, deploying.Input{
		CommonOptions: req.CommonOptions, Progress: progress, Name: req.Name, Type: release.OpRollback, Description: fmt.Sprintf("Rollback to %d", target),
		Package: p, PackageDigest: rev.PackageDigest, Overrides: rev.Values, Values: rev.ValuesAll,
		Resources: resources, Revision: number, Existing: existing, Strategy: req.Strategy, Notes: rev.Notes,
	})
}

// Uninstall removes the release's workloads and networks; volumes are kept unless DeleteVolumes or
// retention: delete. With KeepHistory the revisions stay and the release is marked uninstalled.
func (lc *Lifecycle) Uninstall(ctx context.Context, req UninstallRequest) (*Result, error) {
	unlock, err := lc.journal.Locks.Lock(ctx, req.Name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return lc.deployer.UninstallRelease(ctx, req)
}

// missingWriteOnly says which writeOnly values --reuse-values could not bring back, all at once.
func missingWriteOnly(paths []string) error {
	paths = slices.Sorted(slices.Values(paths)) // the values come from a map: name them in one order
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
