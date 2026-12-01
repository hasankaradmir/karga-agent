package releases

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/hasankaradmir/karga-sdk/packages"
	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/application/deployment"
	"github.com/hasankaradmir/karga-agent/internal/application/journal"
	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// planner turns a release's desired revision into a plan against what the runtime has.
type planner struct {
	journal *journal.Journal
	env     *deployment.Env
}

// render loads and renders a package for revision of release name: the archive a client sent, or
// else the package at path.
func (pl *planner) render(ctx context.Context, name, path string, archive []byte, options packages.Options) (deployInput, error) {
	revision, err := pl.nextRevision(ctx, name)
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
	options.ReleaseName, options.Revision = name, revision
	options.Host = packages.Host{ReleaseSubnets: pl.env.ReleaseSubnets()}
	rendered, err := packages.Render(p, options)
	if err != nil {
		return deployInput{}, invalid{err}
	}
	return deployInput{Name: name, Package: p.Metadata, PackageDigest: p.Digest, Overrides: rendered.Overrides,
		Values: rendered.Values, Resources: rendered.Resources(), Revision: revision, SecretPaths: rendered.SecretPaths, Notes: rendered.Notes}, nil
}

func (pl *planner) nextRevision(ctx context.Context, name string) (int, error) {
	history, err := pl.journal.Store.RevisionNumbers(ctx, name)
	if err != nil {
		return 0, err
	}
	if len(history) == 0 {
		return 1, nil
	}
	return history[len(history)-1] + 1, nil
}

// planLive plans resources of release name against those of applied the runtime still has. It
// returns the anonymous volumes found too.
func (pl *planner) planLive(ctx context.Context, runtime ports.Runtime, name string, resources []resource.Resource, applied []release.AppliedResource, strategy resource.Strategy) (planning.Plan, planning.Anonymous, error) {
	live, err := existing(ctx, runtime, name, applied)
	if err != nil {
		return planning.Plan{}, nil, err
	}
	return pl.diffLive(ctx, runtime, name, resources, live, strategy)
}

// diffLive plans resources of release name against live, the applied resources the runtime has.
func (pl *planner) diffLive(ctx context.Context, runtime ports.Runtime, name string, resources []resource.Resource, live []release.AppliedResource, strategy resource.Strategy) (planning.Plan, planning.Anonymous, error) {
	anonymous, err := anonymousVolumes(ctx, runtime, name)
	if err != nil {
		return planning.Plan{}, nil, err
	}
	plan, err := pl.env.Diff(name, resources, live, strategy, anonymous)
	return plan, anonymous, err
}

// replan repairs leftovers of an interrupted replace and, if anything changed, plans again.
func (pl *planner) replan(ctx context.Context, runtime ports.Runtime, input deployInput, applied []release.AppliedResource, plan planning.Plan) (planning.Plan, error) {
	repaired, err := pl.env.RepairReplace(ctx, runtime, input.Name, applied)
	if err != nil || len(repaired) == 0 {
		return plan, err
	}
	for _, a := range repaired {
		pl.journal.Log.Warn("repaired interrupted replace", "release", input.Name, "resource", string(a.Kind)+"/"+a.Name)
		if err := pl.journal.Store.SaveResource(ctx, input.Name, a); err != nil {
			return plan, err
		}
	}
	if applied, err = pl.journal.Store.ListResources(ctx, input.Name); err != nil {
		return plan, err
	}
	plan, _, err = pl.planLive(ctx, runtime, input.Name, input.Resources, applied, input.Strategy)
	return plan, err
}

// existing drops the recorded workloads, proxies, networks and volumes that no longer exist in the
// runtime (removed outside karga, or a state restored on another host), and the workloads whose
// container was created from another spec (changed outside karga), so the plan creates them again.
func existing(ctx context.Context, runtime ports.Runtime, name string, applied []release.AppliedResource) ([]release.AppliedResource, error) {
	objects, err := runtime.ListManaged(ctx, name)
	if err != nil {
		return nil, err
	}
	have := map[string]map[string]string{}
	for _, o := range objects {
		have[o.Kind+"/"+o.Name] = o.Labels
	}
	kinds := map[resource.Kind]string{resource.KindWorkload: ports.ObjectWorkload, planning.KindProxy: ports.ObjectWorkload,
		resource.KindNetwork: ports.ObjectNetwork, resource.KindVolume: ports.ObjectVolume}
	var out []release.AppliedResource
	for _, a := range applied {
		k, ok := kinds[a.Kind]
		labels, present := have[k+"/"+a.RuntimeName]
		if ok && !present {
			continue
		}
		// A container made from another spec than the one recorded (or without a digest label) drifted.
		if d := labels[ports.LabelDigest]; a.Kind == resource.KindWorkload && a.Digest != "" && d != a.Digest {
			continue
		}
		out = append(out, a)
	}
	return out, nil
}

// anonymousVolumes finds the image VOLUME paths the release's current workload containers keep in
// anonymous volumes. Such data moves to the new container on a recreate but cannot be shared by
// two, so these workloads are never replaced.
func anonymousVolumes(ctx context.Context, runtime ports.Runtime, name string) (planning.Anonymous, error) {
	objects, err := runtime.ListManaged(ctx, name)
	if err != nil {
		return nil, err
	}
	anonymous := planning.Anonymous{}
	for _, object := range objects { // found by label: a workload's container name ends with its digest
		if object.Kind != ports.ObjectWorkload || object.Labels[ports.LabelKind] != string(resource.KindWorkload) {
			continue
		}
		status, err := runtime.GetWorkload(ctx, object.Name)
		if errors.Is(err, ports.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		w := object.Labels[ports.LabelName]
		for _, m := range status.AnonymousVolumes {
			anonymous[w] = append(anonymous[w], m.Target)
		}
	}
	return anonymous, nil
}

func anonymousWarnings(anonymous planning.Anonymous) []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(anonymous)) {
		out = append(out, fmt.Sprintf("workload %s keeps image VOLUME %s in an anonymous volume: upgrades keep it, but uninstall deletes it and it is not in volume backups. Mount a Volume there.",
			name, strings.Join(anonymous[name], ", ")))
	}
	return out
}
