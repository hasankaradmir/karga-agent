package releases

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/hasankaradmir/karga-sdk/packages"
	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/application/deployment"
	"github.com/hasankaradmir/karga-agent/internal/application/journal"
	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// deployer applies a desired revision: it plans, records the revision and runs the plan as one
// operation, and settles the outcome.
type deployer struct {
	journal   *journal.Journal
	planner   *planner
	revisions *revisions
	secrets   *secretFiles
	repairs   *release.RepairHistory
	runtime   ports.Runtime
	env       *deployment.Env
	// notify is told the name of a release an install, upgrade or rollback changed.
	notify func(name string)
}

// deployInput is a desired revision, from install, upgrade or rollback.
type deployInput struct {
	CommonOptions
	Name          string
	Type          string // install, upgrade, rollback
	Description   string
	Package       packages.Metadata
	PackageDigest string
	Overrides     map[string]any
	Values        map[string]any
	Resources     []resource.Resource
	Revision      int
	// Strategy overrides the workloads' updateStrategy ("" = use the spec).
	Strategy resource.Strategy
	// SecretPaths are writeOnly values: stored as <redacted>, never in plain text.
	SecretPaths [][]string
	// Existing is the current release row, nil for a new release.
	Existing *release.Release
	// Notes is the rendered NOTES.txt (writeOnly values redacted).
	Notes string
	// Progress, if set, receives what the deployment is doing as it happens.
	Progress func(deployment.Event)
	// warn receives problems that do not stop the deployment (they become the result's warnings).
	warn func(string)
	// resumed deploys a revision that is already recorded, for an operation a stopped karga-agent left.
	resumed bool
	// unchanged is an upgrade with the package and values of the deployed revision: with nothing to
	// change on the runtime either, it is no new revision (NoOp).
	unchanged bool
}

// deploy plans the desired revision against the applied state and executes it.
func (dp *deployer) deploy(ctx context.Context, input deployInput) (*Result, error) {
	applied, err := dp.journal.Store.ListResources(ctx, input.Name)
	if err != nil {
		return nil, err
	}
	runtime := dp.runtime
	plan, anonymous, err := dp.planner.planLive(ctx, runtime, input.Name, input.Resources, applied, input.Strategy)
	if err != nil {
		return nil, err
	}
	result := &Result{Release: input.Name, Revision: input.Revision, Plan: plan.Summaries(), DryRun: input.DryRun, Notes: input.Notes,
		Warnings: resource.Warnings(input.Resources)}
	if input.Existing != nil {
		result.From = input.Existing.CurrentRevision
	}
	if input.unchanged && !input.Force && !plan.HasChanges() {
		// A revision would only move the release away from the one its workloads were created from.
		current := input.Existing.CurrentRevision
		result.Revision, result.NoOp, result.Status = current, true, string(input.Existing.Status)
		return result, nil
	}
	if input.DryRun {
		result.Warnings = append(result.Warnings, anonymousWarnings(anonymous)...)
		if gone := plan.DeletedVolumes(); len(gone) > 0 && !input.DeleteVolumes {
			result.Warnings = append(result.Warnings, fmt.Sprintf("this %s deletes volume %s and its data; it needs --delete-volumes", input.Type, strings.Join(gone, ", ")))
		}
		return result, nil
	}
	if gone := plan.DeletedVolumes(); len(gone) > 0 && !input.DeleteVolumes {
		return nil, fmt.Errorf("this %s deletes volume %s and its data (retention: delete); nothing was changed. Rerun with --delete-volumes to go ahead",
			input.Type, strings.Join(gone, ", "))
	}

	operationType := input.Type
	if input.resumed {
		operationType = ResumeOperation
	}
	operation, err := dp.journal.Begin(ctx, input.Name, operationType, input.Revision, input.Force,
		release.Options{DeleteVolumes: input.DeleteVolumes, Strategy: input.Strategy, Timeout: input.Timeout, HistoryMax: input.HistoryMax})
	if err != nil {
		return nil, err
	}
	if plan, err = dp.planner.replan(ctx, runtime, input, applied, plan); err == nil {
		result.Plan = plan.Summaries()
		input.warn = func(w string) { result.Warnings = append(result.Warnings, w) }
		err = dp.run(ctx, runtime, &operation, input, plan)
	}
	dp.journal.Finish(ctx, operation, err)
	if err != nil {
		return result, dp.failed(ctx, input, result, err)
	}
	result.Status = string(release.StatusDeployed)
	dp.repairs.Reset(input.Name)
	if dp.notify != nil {
		dp.notify(input.Name)
	}
	// Appended: the warnings of the run (the gateway's) are kept.
	if anonymous, err := anonymousVolumes(ctx, runtime, input.Name); err == nil {
		result.Warnings = append(result.Warnings, anonymousWarnings(anonymous)...)
	}
	if pruneErr := dp.revisions.prune(context.WithoutCancel(ctx), input.Name, historyMax(input.HistoryMax)); pruneErr != nil {
		dp.journal.Log.Warn("prune history", "release", input.Name, "error", pruneErr)
	}
	return result, nil
}

// failed is the error of a deployment that failed with err, with a hint of what is serving now
// and what to do; result gets the release's status. Failed revisions count against the history too,
// or retrying a broken upgrade would fill the disk.
func (dp *deployer) failed(ctx context.Context, input deployInput, result *Result, err error) error {
	result.Status = string(release.StatusFailed)
	hint := fmt.Sprintf("revision %d failed", input.Revision)
	var execErr *deployment.ExecError
	switch {
	case errors.As(err, &execErr) && !execErr.Disrupted && result.From > 0:
		result.Status = string(input.Existing.Status)
		hint += fmt.Sprintf("; nothing that was running changed and revision %d is still serving", result.From)
	case execErr != nil && len(execErr.Down) > 0 && result.From > 0:
		hint += downHint(execErr.Down, input.Name, result.From)
	case result.From > 0:
		hint += fmt.Sprintf("; revision %d stays current. Inspect with 'karga status %s' (and 'docker logs'), then fix and upgrade or run 'karga rollback %s'", result.From, input.Name, input.Name)
	case dp.revisions.discard(context.WithoutCancel(ctx), input.Name):
		hint += "; nothing was installed. Fix the problem and run 'karga install' again"
	default:
		hint += fmt.Sprintf("; fix the problem and run 'karga install' again, or remove the failed release with 'karga uninstall %s'", input.Name)
	}
	if pruneErr := dp.revisions.prune(context.WithoutCancel(ctx), input.Name, historyMax(input.HistoryMax)); pruneErr != nil && !errors.Is(pruneErr, ports.ErrNotFound) {
		dp.journal.Log.Warn("prune history", "release", input.Name, "error", pruneErr)
	}
	return fmt.Errorf("%w\n%s", err, hint)
}

// run records the release and its new revision, executes plan step by step (each step recorded as
// it ends) and settles the revision as deployed or failed.
func (dp *deployer) run(ctx context.Context, runtime ports.Runtime, operation *release.Operation, input deployInput, plan planning.Plan) error {
	now := dp.journal.Now()
	current := release.Release{Name: input.Name, PackageName: input.Package.Name, PackageVersion: input.Package.Version,
		Status: release.StatusPending, CreatedAt: now, UpdatedAt: now}
	upgrade := false
	if input.Existing != nil {
		current = *input.Existing
		current.ClearInterrupted()
		upgrade = input.Type != release.OpInstall
	}
	previous, err := current.StartDeploy(upgrade)
	if err != nil {
		return err
	}
	current.UpdatedAt = now
	manifest, manifestDigest, err := dp.secrets.encodeManifest(input.Resources)
	if err != nil {
		return err
	}
	valuesDigest, _, err := dp.secrets.digestJSON(input.Values)
	if err != nil {
		return err
	}
	// The release's new status and its new revision are recorded together: a release is never left
	// deploying a revision that does not exist.
	err = dp.journal.Store.InTx(ctx, func(tx ports.StateStore) error {
		if err := tx.SaveRelease(ctx, current); err != nil {
			return err
		}
		if input.resumed { // a resumed operation's revision is already recorded
			return nil
		}
		return tx.CreateRevision(ctx, release.Revision{
			Release: input.Name, Number: input.Revision, PackageName: input.Package.Name, PackageVersion: input.Package.Version,
			RuntimeSupported: input.Package.Runtime.Supported, PackageDigest: input.PackageDigest, ValuesDigest: valuesDigest, ManifestDigest: manifestDigest,
			Values: packages.MaskValues(input.Overrides, input.SecretPaths), ValuesAll: packages.MaskValues(input.Values, input.SecretPaths), Manifest: manifest,
			Status: release.RevisionPending, Description: input.Description, CreatedAt: now, Notes: input.Notes,
		})
	})
	if err != nil {
		return err
	}

	execErr := dp.env.Execute(ctx, runtime, deployment.ExecRequest{
		Release: input.Name, Revision: input.Revision, Supported: input.Package.Runtime.Supported,
		Resources: input.Resources, Plan: plan, Timeout: input.Timeout,
		OnStep: func(c planning.Change, st release.Step) error {
			return dp.revisions.record(ctx, operation, input, c, st)
		},
		OnProgress: input.Progress,
		OnWarning:  input.warn,
	})

	background := context.WithoutCancel(ctx)
	current.UpdatedAt = dp.journal.Now()
	if execErr != nil {
		var failure *deployment.ExecError
		current.DeployFailed(previous, errors.As(execErr, &failure) && !failure.Disrupted && input.Existing != nil)
		description := fmt.Sprintf("%s failed: %v", titled(input.Type), execErr)
		return errors.Join(execErr, dp.revisions.settle(background, current, input.Revision, release.RevisionFailed, description))
	}
	current.Deployed(input.Revision, input.Package.Name, input.Package.Version)
	return dp.revisions.settle(background, current, input.Revision, release.RevisionDeployed, input.Description)
}

func titled(t string) string { return strings.ToUpper(t[:1]) + t[1:] }

// downHint says which workloads a failed recreate left without a container, and how to bring
// revision from back. The rollback needs the number: without it, it goes to the revision before.
func downHint(down []string, name string, from int) string {
	what := fmt.Sprintf("workload %s is down: its revision %d container was", down[0], from)
	if len(down) > 1 {
		what = fmt.Sprintf("workloads %s are down: their revision %d containers were", strings.Join(down, ", "), from)
	}
	return fmt.Sprintf(" and %s replaced. Run 'karga rollback %s %d' to start revision %d again", what, name, from, from)
}
