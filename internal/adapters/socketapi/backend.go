package socketapi

import (
	"context"
	"io"
	"time"

	"github.com/hasankaradmir/karga-sdk/api"
	apiserver "github.com/hasankaradmir/karga-sdk/api/server"
	"github.com/hasankaradmir/karga-sdk/packages"
	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/application/backups"
	"github.com/hasankaradmir/karga-agent/internal/application/gateway"
	"github.com/hasankaradmir/karga-agent/internal/application/gatewaysettings"
	"github.com/hasankaradmir/karga-agent/internal/application/journal"
	"github.com/hasankaradmir/karga-agent/internal/application/mounting"
	"github.com/hasankaradmir/karga-agent/internal/application/progress"
	"github.com/hasankaradmir/karga-agent/internal/application/releases"
	"github.com/hasankaradmir/karga-agent/internal/application/repairs"
	"github.com/hasankaradmir/karga-agent/internal/application/restores"
	gatewaydomain "github.com/hasankaradmir/karga-agent/internal/domain/gateway"
	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// Backend serves the API (karga-sdk/api) with the release service: it maps the wire's requests to
// the service's and the service's answers to the wire's views. Nothing else knows the API.
type Backend struct {
	lifecycle  *releases.Lifecycle
	repairs    *repairs.Repairs
	reads      *releases.Reads
	containers *releases.Containers
	backups    *backups.Service
	restores   *restores.Service
	gateway    *gatewaysettings.Service
	streams    context.Context
	watch      func(ctx context.Context, name string, limit int, send func(release.Operation) error) error
}

// NewBackend serves svc. Log streams and exec sessions end when streams does (the server stops):
// they would hold its shutdown, which waits for running operations, for nothing.
func NewBackend(svc *releases.Service, streams context.Context) Backend {
	return Backend{lifecycle: svc.Lifecycle, repairs: svc.Repairs, reads: svc.Reads, containers: svc.Containers, backups: svc.Backups, restores: svc.Restores, gateway: svc.Gateway, streams: streams, watch: svc.Watch}
}

// stream is ctx, also canceled when the server stops.
func (b Backend) stream(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	if b.streams == nil {
		return ctx, cancel
	}
	stop := context.AfterFunc(b.streams, cancel)
	return ctx, func() { stop(); cancel() }
}

var _ api.Backend = Backend{}

// wait lets the service stop waiting for a busy release when the client goes away: the API runs
// mutations on a context that is not canceled then, and gives the client's with ClientContext.
func wait(ctx context.Context) context.Context {
	return journal.WithWait(ctx, apiserver.ClientContext(ctx))
}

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

// Install implements api.Backend.
func (b Backend) Install(ctx context.Context, req api.InstallRequest, progress func(api.Event)) (*api.Result, error) {
	res, err := b.lifecycle.Install(wait(ctx), releases.InstallRequest{CommonOptions: common(req.CommonOptions), Name: req.Name, Archive: req.Archive,
		Values: values(req.Values)}, events(progress))
	return wireResult(res), err
}

// Upgrade implements api.Backend.
func (b Backend) Upgrade(ctx context.Context, req api.UpgradeRequest, progress func(api.Event)) (*api.Result, error) {
	res, err := b.lifecycle.Upgrade(wait(ctx), releases.UpgradeRequest{CommonOptions: common(req.CommonOptions), Name: req.Name, Archive: req.Archive,
		Values: values(req.Values), ReuseValues: req.ReuseValues, Install: req.Install, Strategy: req.Strategy}, events(progress))
	return wireResult(res), err
}

// Rollback implements api.Backend.
func (b Backend) Rollback(ctx context.Context, req api.RollbackRequest, progress func(api.Event)) (*api.Result, error) {
	res, err := b.lifecycle.Rollback(wait(ctx), releases.RollbackRequest{CommonOptions: common(req.CommonOptions), Name: req.Name,
		Revision: req.Revision, Strategy: req.Strategy}, events(progress))
	return wireResult(res), err
}

// Uninstall implements api.Backend.
func (b Backend) Uninstall(ctx context.Context, req api.UninstallRequest) (*api.Result, error) {
	res, err := b.lifecycle.Uninstall(wait(ctx), releases.UninstallRequest{Name: req.Name, Force: req.Force, DeleteVolumes: req.DeleteVolumes,
		KeepHistory: req.KeepHistory, DryRun: req.DryRun})
	return wireResult(res), err
}

// List implements api.Backend.
func (b Backend) List(ctx context.Context) ([]api.Release, error) {
	rels, err := b.reads.List(ctx)
	return wireAll(rels, wireRelease), err
}

// History implements api.Backend.
func (b Backend) History(ctx context.Context, req api.ReleaseRequest) ([]api.Revision, error) {
	revs, err := b.reads.History(ctx, req.Name)
	return wireAll(revs, wireRevision), err
}

// Values implements api.Backend.
func (b Backend) Values(ctx context.Context, req api.ValuesRequest) (map[string]any, error) {
	return b.reads.Values(ctx, req.Name, req.Revision, req.All)
}

// Notes implements api.Backend.
func (b Backend) Notes(ctx context.Context, req api.RevisionRequest) (string, error) {
	return b.reads.Notes(ctx, req.Name, req.Revision)
}

// Manifest implements api.Backend.
func (b Backend) Manifest(ctx context.Context, req api.RevisionRequest) ([]resource.Resource, error) {
	return b.reads.Manifest(ctx, req.Name, req.Revision)
}

// Status implements api.Backend.
func (b Backend) Status(ctx context.Context, req api.ReleaseRequest) (*api.StatusReport, error) {
	rep, err := b.reads.Status(ctx, req.Name)
	if rep == nil {
		return nil, err
	}
	out := &api.StatusReport{Release: wireRelease(rep.Release), Orphans: rep.Orphans, Interrupted: rep.Interrupted,
		Resources: wireAllEmpty(rep.Resources, func(r releases.ResourceStatus) api.ResourceStatus {
			return api.ResourceStatus{Kind: r.Kind, Name: r.Name, RuntimeName: r.RuntimeName, Revision: r.Revision,
				Desired: api.DesiredState(r.Desired), Actual: api.ActualState(r.Actual), Health: api.Health(r.Health), Backend: r.Backend, Restarts: r.Restarts, OOMKilled: r.OOMKilled}
		})}
	if rc := rep.Reconcile; rc != nil {
		out.Reconcile = &api.ReconcileStatus{Last: rc.Last, Status: api.OperationStatus(rc.Status), Error: rc.Error, GaveUp: rc.GaveUp}
	}
	return out, err
}

// Diff implements api.Backend.
func (b Backend) Diff(ctx context.Context, req api.DiffRequest) (*api.RevisionDiff, error) {
	d, err := b.reads.Diff(ctx, req.Name, req.From, req.To)
	if d == nil {
		return nil, err
	}
	return &api.RevisionDiff{Release: d.Release, From: d.From, To: d.To, Package: wireFields(d.Package), Values: wireFields(d.Values),
		Resources: wireAllEmpty(d.Resources, func(r planning.ResourceDiff) api.ResourceDiff {
			return api.ResourceDiff{Kind: r.Kind, Name: r.Name, Action: api.Action(r.Action), Fields: wireFields(r.Fields)}
		})}, err
}

// Resources implements api.Backend.
func (b Backend) Resources(ctx context.Context, req api.ReleaseRequest) ([]api.AppliedResource, error) {
	rs, err := b.reads.Resources(ctx, req.Name)
	return wireAll(rs, func(a release.AppliedResource) api.AppliedResource {
		return api.AppliedResource{Kind: a.Kind, Name: a.Name, Revision: a.Revision, RuntimeName: a.RuntimeName}
	}), err
}

// Logs implements api.Backend.
func (b Backend) Logs(ctx context.Context, req api.LogsRequest, w io.Writer) error {
	ctx, stop := b.stream(ctx)
	defer stop()
	return b.containers.Logs(ctx, releases.LogsRequest{Release: req.Release, Workloads: req.Workloads, Proxy: req.Proxy, Gateway: req.Gateway,
		Tail: req.Tail, Follow: req.Follow}, w)
}

// Exec implements api.Backend.
func (b Backend) Exec(ctx context.Context, req api.ExecRequest) (int, error) {
	ctx, stop := b.stream(ctx)
	defer stop()
	o := req.ExecOptions
	return b.containers.Exec(ctx, req.Release, req.Workload, ports.ExecOptions{Cmd: o.Cmd, TTY: o.TTY, Stdin: o.Stdin, Stdout: o.Stdout, Stderr: o.Stderr,
		Width: o.Width, Height: o.Height, Resize: o.Resize})
}

// BackupVolume implements api.Backend.
func (b Backend) BackupVolume(ctx context.Context, req api.VolumeBackupRequest, w io.Writer) (*api.VolumeResult, error) {
	res, err := b.backups.Backup(wait(ctx), backups.Request{Release: req.Release, Volume: req.Volume, Live: req.Live}, w, nil)
	return wireVolume(req.Release, req.Volume, res), err
}

// RestoreVolume implements api.Backend.
func (b Backend) RestoreVolume(ctx context.Context, req api.VolumeRestoreRequest, r io.Reader, progress func(api.Event)) (*api.VolumeResult, error) {
	res, err := b.restores.Restore(wait(ctx), restores.Request{Release: req.Release, Volume: req.Volume, Force: req.Force,
		Merge: req.Merge, NoRestorePoint: req.NoRestorePoint, Name: req.Name}, r, events(progress))
	return wireVolume(req.Release, req.Volume, res), err
}

// UndoRestoreVolume implements api.Backend.
func (b Backend) UndoRestoreVolume(ctx context.Context, req api.VolumeUndoRestoreRequest, progress func(api.Event)) (*api.VolumeResult, error) {
	res, err := b.restores.UndoRestore(wait(ctx), req.Release, req.Volume, events(progress))
	return wireVolume(req.Release, req.Volume, res), err
}

func wireVolume(rel, vol string, res *mounting.Result) *api.VolumeResult {
	if res == nil {
		return nil
	}
	return &api.VolumeResult{Release: rel, Volume: vol, Stopped: res.Stopped, Downtime: api.Duration(res.Downtime), RestorePoint: res.RestorePoint}
}

// Reconcile implements api.Backend.
func (b Backend) Reconcile(ctx context.Context, req api.ReconcileRequest) (*api.ReconcileResult, error) {
	var res *releases.ReconcileResult
	var err error
	if req.EmptyVolumes {
		res, err = b.repairs.RepairEmptyVolumes(wait(ctx), req.Name)
	} else {
		res, err = b.repairs.Repair(wait(ctx), req.Name, req.Force)
	}
	if res == nil {
		return nil, err
	}
	return &api.ReconcileResult{Release: res.Release, Skipped: res.Skipped, Actions: wireAll(res.Actions, wireStep), GaveUp: res.GaveUp}, err
}

// Pause implements api.Backend.
func (b Backend) Pause(ctx context.Context, req api.ReleaseRequest) error {
	return b.repairs.Pause(wait(ctx), req.Name, true)
}

// Resume implements api.Backend.
func (b Backend) Resume(ctx context.Context, req api.ReleaseRequest) error {
	return b.repairs.Pause(wait(ctx), req.Name, false)
}

// WatchEvents implements api.Backend: the operations as karga-agent records them. It ends when the
// server stops too.
func (b Backend) WatchEvents(ctx context.Context, req api.EventsRequest, send func(api.Operation) error) error {
	if err := req.Validate(); err != nil {
		return err
	}
	ctx, stop := b.stream(ctx)
	defer stop()
	return b.watch(ctx, req.Name, req.Limit, func(o release.Operation) error { return send(wireOperation(o)) })
}

// Events implements api.Backend.
func (b Backend) Events(ctx context.Context, req api.EventsRequest) ([]api.Operation, error) {
	ops, err := b.reads.Operations(ctx, req.Name, req.AfterID, req.Limit)
	return wireAll(ops, wireOperation), err
}

func wireOperation(o release.Operation) api.Operation {
	return api.Operation{ID: o.ID, Release: o.Release, Type: api.OperationType(o.Type), Revision: o.Revision, Status: api.OperationStatus(o.Status),
		Actor: o.Actor, Steps: wireAll(o.Steps, wireStep), Error: o.Error, Downtime: api.Duration(o.Downtime), StartedAt: o.StartedAt, FinishedAt: o.FinishedAt}
}

// ListGatewayRoutes implements api.Backend.
func (b Backend) ListGatewayRoutes(ctx context.Context) ([]api.Exposed, error) {
	routes, err := b.gateway.Routes(ctx)
	return wireAll(routes, func(e gateway.Exposed) api.Exposed {
		return api.Exposed{Listener: e.Listener, Route: e.Route, Release: e.Release, Service: e.Service, Upstream: e.Upstream}
	}), err
}

// GetGatewayHealth implements api.Backend.
func (b Backend) GetGatewayHealth(ctx context.Context) (api.GatewayState, error) {
	st, err := b.gateway.Health(ctx)
	return api.GatewayState{Container: st.Container, Ready: st.Ready, Version: st.Version, Image: st.Image, Listen: st.Listen,
		AccessLog: st.AccessLog, Revision: st.Revision, Error: st.Error}, err
}

// DiffGateway implements api.Backend.
func (b Backend) DiffGateway(ctx context.Context, doc api.GatewayDocument) (api.GatewayPlan, error) {
	p, err := b.gateway.Diff(ctx, doc.Content)
	return api.GatewayPlan{Problems: p.Problems, Risk: p.Risk, Revision: p.Revision,
		Changes: wireAllEmpty(p.Changes, func(c gatewaydomain.SettingsChange) api.GatewayChange {
			return api.GatewayChange{Kind: c.Kind, Name: c.Name, Action: c.Action, Fields: c.Fields}
		})}, err
}

// ApplyGateway implements api.Backend.
func (b Backend) ApplyGateway(ctx context.Context, req api.GatewayApplyRequest) (api.GatewayRevision, error) {
	rev, err := b.gateway.Apply(ctx, req.Content, req.Source, req.Confirmed, req.ExpectRevision)
	if err != nil {
		return api.GatewayRevision{}, err
	}
	return gatewayRevision(rev), nil
}

// GetGateway implements api.Backend.
func (b Backend) GetGateway(_ context.Context, req api.GatewayGetRequest) (api.GatewayDocument, error) {
	data, err := b.gateway.Export(req.Revision)
	return api.GatewayDocument{Content: data}, err
}

// ListGatewayHistory implements api.Backend.
func (b Backend) ListGatewayHistory(context.Context) ([]api.GatewayRevision, error) {
	revs, err := b.gateway.History()
	return wireAllEmpty(revs, gatewayRevision), err
}

func gatewayRevision(r gatewaydomain.SettingsRevision) api.GatewayRevision {
	return api.GatewayRevision{Revision: r.Revision, Time: r.Time, Actor: r.Actor, Source: r.Source}
}

// GetGatewaySettings implements api.Backend.
func (b Backend) GetGatewaySettings(ctx context.Context) (api.GatewaySettings, error) {
	g, users, err := b.gateway.Settings(ctx)
	return api.GatewaySettings{Config: api.GatewayConfig{Listen: g.Listen, AccessLog: g.AccessLog,
		Listeners: wireAllEmpty(g.Listeners, func(l gatewaydomain.Listener) api.Listener {
			return api.Listener{Name: l.Name, Port: l.Port, Protocol: api.Protocol(l.Protocol), ListenerOptions: api.ListenerOptions(l.ListenerOptions)}
		})}, Users: users}, err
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
