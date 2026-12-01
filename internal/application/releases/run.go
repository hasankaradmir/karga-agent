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
func (s *deployer) deploy(ctx context.Context, in deployInput) (*Result, error) {
	applied, err := s.journal.Store.ListResources(ctx, in.Name)
	if err != nil {
		return nil, err
	}
	rt := s.runtime
	plan, anon, err := s.planner.planLive(ctx, rt, in.Name, in.Resources, applied, in.Strategy)
	if err != nil {
		return nil, err
	}
	res := &Result{Release: in.Name, Revision: in.Revision, Plan: plan.Summaries(), DryRun: in.DryRun, Notes: in.Notes,
		Warnings: resource.Warnings(in.Resources)}
	if in.Existing != nil {
		res.From = in.Existing.CurrentRevision
	}
	if in.unchanged && !in.Force && !plan.HasChanges() {
		// A revision would only move the release away from the one its workloads were created from.
		cur := in.Existing.CurrentRevision
		res.Revision, res.NoOp, res.Status = cur, true, string(in.Existing.Status)
		return res, nil
	}
	if in.DryRun {
		res.Warnings = append(res.Warnings, anonymousWarnings(anon)...)
		if gone := plan.DeletedVolumes(); len(gone) > 0 && !in.DeleteVolumes {
			res.Warnings = append(res.Warnings, fmt.Sprintf("this %s deletes volume %s and its data; it needs --delete-volumes", in.Type, strings.Join(gone, ", ")))
		}
		return res, nil
	}
	if gone := plan.DeletedVolumes(); len(gone) > 0 && !in.DeleteVolumes {
		return nil, fmt.Errorf("this %s deletes volume %s and its data (retention: delete); nothing was changed. Rerun with --delete-volumes to go ahead",
			in.Type, strings.Join(gone, ", "))
	}

	opType := in.Type
	if in.resumed {
		opType = ResumeOperation
	}
	op, err := s.journal.Begin(ctx, in.Name, opType, in.Revision, in.Force,
		release.Options{DeleteVolumes: in.DeleteVolumes, Strategy: in.Strategy, Timeout: in.Timeout, HistoryMax: in.HistoryMax})
	if err != nil {
		return nil, err
	}
	if plan, err = s.planner.replan(ctx, rt, in, applied, plan); err == nil {
		res.Plan = plan.Summaries()
		in.warn = func(w string) { res.Warnings = append(res.Warnings, w) }
		err = s.run(ctx, rt, &op, in, plan)
	}
	s.journal.Finish(ctx, op, err)
	if err != nil {
		return res, s.failed(ctx, in, res, err)
	}
	res.Status = string(release.StatusDeployed)
	s.repairs.Reset(in.Name)
	if s.notify != nil {
		s.notify(in.Name)
	}
	// Appended: the warnings of the run (the gateway's) are kept.
	if anon, err := anonymousVolumes(ctx, rt, in.Name); err == nil {
		res.Warnings = append(res.Warnings, anonymousWarnings(anon)...)
	}
	if perr := s.revisions.prune(context.WithoutCancel(ctx), in.Name, historyMax(in.HistoryMax)); perr != nil {
		s.journal.Log.Warn("prune history", "release", in.Name, "error", perr)
	}
	return res, nil
}

// failed is the error of a deployment that failed with err, with a hint of what is serving now
// and what to do; res gets the release's status. Failed revisions count against the history too,
// or retrying a broken upgrade would fill the disk.
func (s *deployer) failed(ctx context.Context, in deployInput, res *Result, err error) error {
	res.Status = string(release.StatusFailed)
	hint := fmt.Sprintf("revision %d failed", in.Revision)
	var execErr *deployment.ExecError
	switch {
	case errors.As(err, &execErr) && !execErr.Disrupted && res.From > 0:
		res.Status = string(in.Existing.Status)
		hint += fmt.Sprintf("; nothing that was running changed and revision %d is still serving", res.From)
	case execErr != nil && len(execErr.Down) > 0 && res.From > 0:
		hint += downHint(execErr.Down, in.Name, res.From)
	case res.From > 0:
		hint += fmt.Sprintf("; revision %d stays current. Inspect with 'karga status %s' (and 'docker logs'), then fix and upgrade or run 'karga rollback %s'", res.From, in.Name, in.Name)
	case s.revisions.discard(context.WithoutCancel(ctx), in.Name):
		hint += "; nothing was installed. Fix the problem and run 'karga install' again"
	default:
		hint += fmt.Sprintf("; fix the problem and run 'karga install' again, or remove the failed release with 'karga uninstall %s'", in.Name)
	}
	if perr := s.revisions.prune(context.WithoutCancel(ctx), in.Name, historyMax(in.HistoryMax)); perr != nil && !errors.Is(perr, ports.ErrNotFound) {
		s.journal.Log.Warn("prune history", "release", in.Name, "error", perr)
	}
	return fmt.Errorf("%w\n%s", err, hint)
}

// run records the release and its new revision, executes plan step by step (each step recorded as
// it ends) and settles the revision as deployed or failed.
func (s *deployer) run(ctx context.Context, rt ports.Runtime, op *release.Operation, in deployInput, plan planning.Plan) error {
	now := s.journal.Now()
	rel := release.Release{Name: in.Name, PackageName: in.Package.Name, PackageVersion: in.Package.Version,
		Status: release.StatusPending, CreatedAt: now, UpdatedAt: now}
	upgrade := false
	if in.Existing != nil {
		rel = *in.Existing
		rel.ClearInterrupted()
		upgrade = in.Type != release.OpInstall
	}
	previous, err := rel.StartDeploy(upgrade)
	if err != nil {
		return err
	}
	rel.UpdatedAt = now
	manifest, manifestDigest, err := s.secrets.encodeManifest(in.Resources)
	if err != nil {
		return err
	}
	valuesDigest, _, err := s.secrets.digestJSON(in.Values)
	if err != nil {
		return err
	}
	// The release's new status and its new revision are recorded together: a release is never left
	// deploying a revision that does not exist.
	err = s.journal.Store.InTx(ctx, func(st ports.StateStore) error {
		if err := st.SaveRelease(ctx, rel); err != nil {
			return err
		}
		if in.resumed { // a resumed operation's revision is already recorded
			return nil
		}
		return st.CreateRevision(ctx, release.Revision{
			Release: in.Name, Number: in.Revision, PackageName: in.Package.Name, PackageVersion: in.Package.Version,
			RuntimeSupported: in.Package.Runtime.Supported, PackageDigest: in.PackageDigest, ValuesDigest: valuesDigest, ManifestDigest: manifestDigest,
			Values: packages.MaskValues(in.Overrides, in.SecretPaths), ValuesAll: packages.MaskValues(in.Values, in.SecretPaths), Manifest: manifest,
			Status: release.RevisionPending, Description: in.Description, CreatedAt: now, Notes: in.Notes,
		})
	})
	if err != nil {
		return err
	}

	execErr := s.env.Execute(ctx, rt, deployment.ExecRequest{
		Release: in.Name, Revision: in.Revision, Supported: in.Package.Runtime.Supported,
		Resources: in.Resources, Plan: plan, Timeout: in.Timeout,
		OnStep:     func(c planning.Change, st release.Step) error { return s.revisions.record(ctx, op, in, c, st) },
		OnProgress: in.Progress,
		OnWarning:  in.warn,
	})

	bg := context.WithoutCancel(ctx)
	rel.UpdatedAt = s.journal.Now()
	if execErr != nil {
		var ee *deployment.ExecError
		rel.DeployFailed(previous, errors.As(execErr, &ee) && !ee.Disrupted && in.Existing != nil)
		desc := fmt.Sprintf("%s failed: %v", titled(in.Type), execErr)
		return errors.Join(execErr, s.revisions.settle(bg, rel, in.Revision, release.RevisionFailed, desc))
	}
	rel.Deployed(in.Revision, in.Package.Name, in.Package.Version)
	return s.revisions.settle(bg, rel, in.Revision, release.RevisionDeployed, in.Description)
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
