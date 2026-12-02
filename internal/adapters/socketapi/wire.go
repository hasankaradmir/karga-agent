// Mapping between the API's wire types and the release service's.

package socketapi

import (
	"time"

	gatewaydomain "github.com/hasankaradmir/karga-agent/internal/domain/gateway"

	"github.com/hasankaradmir/karga-sdk/api"
	"github.com/hasankaradmir/karga-sdk/packages"

	"github.com/hasankaradmir/karga-agent/internal/application/mounting"
	"github.com/hasankaradmir/karga-agent/internal/application/progress"
	"github.com/hasankaradmir/karga-agent/internal/application/releases"
	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
)

func common(o api.CommonOptions) releases.CommonOptions {
	return releases.CommonOptions{DryRun: o.DryRun, Timeout: time.Duration(o.Timeout), HistoryMax: o.HistoryMax, Force: o.Force, DeleteVolumes: o.DeleteVolumes}
}

func values(v api.ValuesInput) releases.Values {
	out := releases.Values{Files: v.Files, Strict: v.Strict}
	for _, s := range v.Sets {
		out.Sets = append(out.Sets, packages.Set{Expr: s.Expr, String: s.String})
	}
	return out
}

func events(send func(api.Event)) progress.Emit {
	if send == nil {
		return nil
	}
	return func(e progress.Event) {
		send(api.Event{Kind: e.Kind, Name: e.Name, Phase: api.Phase(e.Phase), Detail: e.Detail})
	}
}

func wireVolume(rel, vol string, res *mounting.Result) *api.VolumeResult {
	if res == nil {
		return nil
	}
	return &api.VolumeResult{Release: rel, Volume: vol, Stopped: res.Stopped, Downtime: api.Duration(res.Downtime), RestorePoint: res.RestorePoint}
}

func wireOperation(o release.Operation) api.Operation {
	return api.Operation{ID: o.ID, Release: o.Release, Type: api.OperationType(o.Type), Revision: o.Revision, Status: api.OperationStatus(o.Status),
		Actor: o.Actor, Steps: wireAll(o.Steps, wireStep), Error: o.Error, Downtime: api.Duration(o.Downtime), StartedAt: o.StartedAt, FinishedAt: o.FinishedAt}
}

func gatewayRevision(r gatewaydomain.SettingsRevision) api.GatewayRevision {
	return api.GatewayRevision{Revision: r.Revision, Time: r.Time, Actor: r.Actor, Source: r.Source}
}

func wireResult(r *releases.Result) *api.Result {
	if r == nil {
		return nil
	}
	return &api.Result{Release: r.Release, Revision: r.Revision, From: r.From, Status: api.ReleaseStatus(r.Status), DryRun: r.DryRun, NoOp: r.NoOp,
		Warnings: r.Warnings, Notes: r.Notes, Plan: api.Plan{Changes: wireAllEmpty(r.Plan, func(c planning.Summary) api.Change {
			return api.Change{Kind: c.Kind, Name: c.Name, Action: api.Action(c.Action), Fields: wireFields(c.Fields),
				Strategy: c.Strategy, StrategyReason: c.StrategyReason, Notice: c.Notice}
		})}}
}

func wireFields(fs []planning.FieldChange) []api.FieldChange {
	return wireAll(fs, func(f planning.FieldChange) api.FieldChange {
		return api.FieldChange{Path: f.Path, Old: f.Old, New: f.New}
	})
}

func wireRelease(r release.Release) api.Release {
	return api.Release{Name: r.Name, PackageName: r.PackageName, PackageVersion: r.PackageVersion,
		CurrentRevision: r.CurrentRevision, Status: api.ReleaseStatus(r.Status), CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt, Paused: r.Paused}
}

func wireRevision(r release.Revision) api.Revision {
	return api.Revision{Release: r.Release, Number: r.Number, PackageName: r.PackageName, PackageVersion: r.PackageVersion,
		PackageDigest: r.PackageDigest, ValuesDigest: r.ValuesDigest, ManifestDigest: r.ManifestDigest,
		Status: api.RevisionStatus(r.Status), Description: r.Description, CreatedAt: r.CreatedAt}
}

func wireStep(s release.Step) api.Step {
	return api.Step{Kind: s.Kind, Name: s.Name, Action: s.Action, Status: api.StepStatus(s.Status), Error: s.Error}
}

// wireAllEmpty maps a list that JSON shows as [] when it is empty, never null.
func wireAllEmpty[T, W any](in []T, f func(T) W) []W {
	out := make([]W, 0, len(in))
	for _, v := range in {
		out = append(out, f(v))
	}
	return out
}

// wireAll maps a list; nil stays nil so empty JSON lists keep their meaning.
func wireAll[T, W any](in []T, f func(T) W) []W {
	if in == nil {
		return nil
	}
	out := make([]W, len(in))
	for i, v := range in {
		out[i] = f(v)
	}
	return out
}
