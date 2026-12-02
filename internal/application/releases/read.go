package releases

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/application/journal"
	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// List returns every release.
func (rd *Reads) List(ctx context.Context) ([]release.Release, error) {
	return rd.journal.Store.ListReleases(ctx)
}

// History returns a release's revisions, oldest first.
func (rd *Reads) History(ctx context.Context, name string) ([]release.Revision, error) {
	if _, err := rd.journal.Store.GetRelease(ctx, name); err != nil {
		return nil, err
	}
	history, err := rd.journal.Store.ListRevisions(ctx, name)
	if err != nil {
		return nil, err
	}
	// Only the newest deployed revision is what runs (a failed one after it changed nothing that
	// stayed); earlier deployed ones are shown as superseded. The state keeps them deployed:
	// rollback looks for them.
	newest := true
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Status == release.RevisionDeployed {
			if !newest {
				history[i].Status = release.RevisionSuperseded
			}
			newest = false
		}
	}
	return history, nil
}

// Values returns the user overrides of a revision (0 = current), or with all the merged values.
func (rd *Reads) Values(ctx context.Context, name string, revision int, all bool) (map[string]any, error) {
	rev, err := rd.revisions.RevisionOrCurrent(ctx, name, revision)
	if err != nil {
		return nil, err
	}
	if all {
		return rev.ValuesAll, nil
	}
	return rev.Values, nil
}

// Manifest returns a revision's resources with secret values shown as <redacted>.
// Notes returns the rendered NOTES.txt of a revision (0: the current one), "" if the package has none.
func (rd *Reads) Notes(ctx context.Context, name string, revision int) (string, error) {
	rev, err := rd.revisions.RevisionOrCurrent(ctx, name, revision)
	if err != nil {
		return "", err
	}
	return rev.Notes, nil
}

func (rd *Reads) Manifest(ctx context.Context, name string, revision int) ([]resource.Resource, error) {
	rev, err := rd.revisions.RevisionOrCurrent(ctx, name, revision)
	if err != nil {
		return nil, err
	}
	resources, err := planning.DecodeManifest(rev.Manifest)
	if err != nil {
		return nil, err
	}
	for i, r := range resources {
		if sec, ok := r.Spec.(*resource.SecretSpec); ok {
			masked := &resource.SecretSpec{Values: map[string]string{}}
			for k := range sec.Values {
				masked.Values[k] = "<redacted>"
			}
			resources[i].Spec = masked
		}
	}
	return resources, nil
}

// Status reports the release and the live state of each of its resources.
func (rd *Reads) Status(ctx context.Context, name string) (*StatusReport, error) {
	current, err := rd.journal.Store.GetRelease(ctx, name)
	if err != nil {
		return nil, err
	}
	report := &StatusReport{Release: current, Resources: []ResourceStatus{}}
	if report.Interrupted, err = rd.interrupted(ctx, name); err != nil {
		return nil, err
	}
	report.Reconcile = &ReconcileStatus{GaveUp: rd.repairs.GaveUp(name, rd.journal.Now())}
	rd.lastReconcile(ctx, name, current.CreatedAt, report.Reconcile)
	applied, err := rd.journal.Store.ListResources(ctx, name)
	if err != nil {
		return nil, err
	}
	objects, err := rd.runtime.ListManaged(ctx, name)
	if err != nil {
		return nil, err
	}
	present := map[string]bool{}
	for _, o := range objects {
		present[o.Kind+"/"+o.Name] = true
	}
	tracked := map[string]bool{}
	for _, a := range applied {
		status, err := rd.resourceStatus(ctx, name, a, present, tracked)
		if err != nil {
			return nil, err
		}
		report.Resources = append(report.Resources, status)
	}
	report.Orphans = orphans(objects, tracked)
	return report, nil
}

// interrupted describes the operation running on release name, if any: one this server runs now is
// in progress, another's was interrupted.
func (rd *Reads) interrupted(ctx context.Context, name string) (string, error) {
	operation, err := rd.journal.Store.RunningOperation(ctx, name)
	if errors.Is(err, ports.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if operation.Hostname == rd.journal.Hostname && operation.PID == rd.journal.PID { // this server runs it now
		return "in progress: " + journal.Describe(operation), nil
	}
	return journal.Describe(operation), nil
}

// lastReconcile fills rs with the last finished reconcile of release name since it was created;
// the operations stay after an uninstall, so earlier ones are another release of the name.
func (rd *Reads) lastReconcile(ctx context.Context, name string, since time.Time, rs *ReconcileStatus) {
	operations, err := rd.journal.Store.ListOperations(ctx, name, 0, 50)
	if err != nil {
		return
	}
	for _, operation := range operations {
		if operation.StartedAt.Before(since) {
			return
		}
		if operation.Type == ReconcileOperation && operation.Status != release.OperationRunning {
			rs.Last, rs.Status, rs.Error = operation.FinishedAt, string(operation.Status), operation.Error
			return
		}
	}
}

// orphans are the release's workloads and networks no applied resource accounts for; volumes
// outlive uninstalls on purpose.
func orphans(objects []ports.Object, tracked map[string]bool) []string {
	var out []string
	for _, object := range objects {
		if !tracked[object.Kind+"/"+object.Name] && object.Kind != ports.ObjectVolume {
			out = append(out, object.Kind+"/"+object.Name)
		}
	}
	return out
}

// resourceStatus compares applied, a resource of release name, with the runtime. present holds the
// release's runtime objects ("kind/name"); the ones it accounts for are added to tracked.
func (rd *Reads) resourceStatus(ctx context.Context, name string, applied release.AppliedResource, present, tracked map[string]bool) (ResourceStatus, error) {
	status := ResourceStatus{Kind: applied.Kind, Name: applied.Name, RuntimeName: applied.RuntimeName, Revision: applied.Revision, Desired: "applied"}
	if applied.Digest == "" {
		status.Desired = "failed"
	}
	switch applied.Kind {
	case resource.KindWorkload, planning.KindProxy:
		tracked[ports.ObjectWorkload+"/"+applied.RuntimeName] = true
		if err := rd.containerStatus(ctx, name, applied, &status); err != nil {
			return status, err
		}
	case resource.KindService:
		// A Service has no container: it is routed when the release proxy sends its ports somewhere.
		status.Actual = "not routed"
		if b := rd.backends(rd.releaseFiles.ProxyDir(name), applied.Name+"-p"); b != "" {
			status.Actual, status.Backend = "routed", b
		}
	case resource.KindNetwork, resource.KindVolume:
		status.Actual = objectState(applied, present, tracked)
	default:
		status.Actual = "file" // Config and Secret live under the revision directory
	}
	return status, nil
}

// containerStatus fills status from the container of applied workload or proxy of release name:
// its state, health (karga's own check for tcp and http), restarts, and a proxy's backends.
func (rd *Reads) containerStatus(ctx context.Context, name string, applied release.AppliedResource, status *ResourceStatus) error {
	container, err := rd.runtime.GetWorkload(ctx, applied.RuntimeName)
	switch {
	case errors.Is(err, ports.ErrNotFound):
		status.Actual = "missing"
	case err != nil:
		return err
	default:
		status.Actual, status.Health, status.Restarts, status.OOMKilled = container.State, container.Health, container.RestartCount, container.OOMKilled
		if r, derr := resource.DecodeStored(applied.Spec); applied.Kind == resource.KindWorkload && derr == nil {
			if w, ok := r.Spec.(*resource.WorkloadSpec); ok {
				status.Health = rd.readiness.Probe(ctx, container, w) // tcp/http checks are karga's
			}
		}
	}
	if applied.Kind == planning.KindProxy {
		status.Backend = rd.backends(rd.releaseFiles.ProxyDir(name), "")
	}
	return nil
}

// objectState is "present" or "missing" for applied network or volume, which it adds to tracked.
func objectState(applied release.AppliedResource, present, tracked map[string]bool) string {
	kind := ports.ObjectNetwork
	if applied.Kind == resource.KindVolume {
		kind = ports.ObjectVolume
	}
	tracked[kind+"/"+applied.RuntimeName] = true
	if present[kind+"/"+applied.RuntimeName] {
		return "present"
	}
	return "missing"
}

// backends lists the aliases a release proxy routes to, e.g. "karga-api-r2, karga-web-r3", for the
// clusters whose name starts with prefix.
func (rd *Reads) backends(dir, prefix string) string {
	eps, _ := rd.env.Platform().Proxies.Endpoints(dir)
	var out []string
	for cluster, ep := range eps {
		if !strings.HasPrefix(cluster, prefix) {
			continue
		}
		host, _, _ := net.SplitHostPort(ep)
		out = append(out, host)
	}
	slices.Sort(out)
	return strings.Join(slices.Compact(out), ", ")
}

// Diff compares revision from with revision to of a release (to 0: the current one).
func (rd *Reads) Diff(ctx context.Context, name string, from, to int) (*RevisionDiff, error) {
	a, err := rd.journal.Store.GetRevision(ctx, name, from)
	if err != nil {
		return nil, err
	}
	b, err := rd.revisions.RevisionOrCurrent(ctx, name, to)
	if err != nil {
		return nil, err
	}
	result, err := planning.CompareManifests(a.Manifest, b.Manifest)
	if err != nil {
		return nil, err
	}
	d := &RevisionDiff{Release: name, From: a.Number, To: b.Number, Resources: result,
		Values: planning.CompareValues(a.ValuesAll, b.ValuesAll)}
	if d.Resources == nil {
		d.Resources = []planning.ResourceDiff{}
	}
	if a.PackageName != b.PackageName || a.PackageVersion != b.PackageVersion {
		d.Package = []planning.FieldChange{{Path: "package", Old: a.PackageName + " " + a.PackageVersion, New: b.PackageName + " " + b.PackageVersion}}
	}
	return d, nil
}

// Resources lists what is applied for a release (for completion and tools; no runtime is read).
func (rd *Reads) Resources(ctx context.Context, name string) ([]release.AppliedResource, error) {
	return rd.journal.Store.ListResources(ctx, name)
}

// Operations lists the operations of a release (all for ""), newest first.
func (rd *Reads) Operations(ctx context.Context, name string, afterID int64, limit int) ([]release.Operation, error) {
	return rd.journal.Store.ListOperations(ctx, name, afterID, limit)
}

// Watch sends the newest limit operations of release name (every release for ""), oldest first,
// then each one as it is recorded: when it begins and when it ends. It ends when ctx does (nil), or
// send fails.
func (svc *Service) Watch(ctx context.Context, name string, limit int, send func(release.Operation) error) error {
	return svc.events.Watch(ctx, name, limit, svc.journal.Store.ListOperations, send)
}
