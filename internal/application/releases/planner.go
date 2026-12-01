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

func (s *planner) nextRevision(ctx context.Context, name string) (int, error) {
	revs, err := s.journal.Store.RevisionNumbers(ctx, name)
	if err != nil {
		return 0, err
	}
	if len(revs) == 0 {
		return 1, nil
	}
	return revs[len(revs)-1] + 1, nil
}

// planLive plans resources rs of release name against those of applied the runtime still has. It
// returns the anonymous volumes found too.
func (s *planner) planLive(ctx context.Context, rt ports.Runtime, name string, rs []resource.Resource, applied []release.AppliedResource, strategy resource.Strategy) (planning.Plan, planning.Anonymous, error) {
	live, err := existing(ctx, rt, name, applied)
	if err != nil {
		return planning.Plan{}, nil, err
	}
	return s.diffLive(ctx, rt, name, rs, live, strategy)
}

// diffLive plans resources rs of release name against live, the applied resources the runtime has.
func (s *planner) diffLive(ctx context.Context, rt ports.Runtime, name string, rs []resource.Resource, live []release.AppliedResource, strategy resource.Strategy) (planning.Plan, planning.Anonymous, error) {
	anon, err := anonymousVolumes(ctx, rt, name)
	if err != nil {
		return planning.Plan{}, nil, err
	}
	plan, err := s.env.Diff(name, rs, live, strategy, anon)
	return plan, anon, err
}

// replan repairs leftovers of an interrupted replace and, if anything changed, plans again.
func (s *planner) replan(ctx context.Context, rt ports.Runtime, in deployInput, applied []release.AppliedResource, plan planning.Plan) (planning.Plan, error) {
	repaired, err := s.env.RepairReplace(ctx, rt, in.Name, applied)
	if err != nil || len(repaired) == 0 {
		return plan, err
	}
	for _, a := range repaired {
		s.journal.Log.Warn("repaired interrupted replace", "release", in.Name, "resource", string(a.Kind)+"/"+a.Name)
		if err := s.journal.Store.SaveResource(ctx, in.Name, a); err != nil {
			return plan, err
		}
	}
	if applied, err = s.journal.Store.ListResources(ctx, in.Name); err != nil {
		return plan, err
	}
	plan, _, err = s.planLive(ctx, rt, in.Name, in.Resources, applied, in.Strategy)
	return plan, err
}

// existing drops the recorded workloads, proxies, networks and volumes that no longer exist in the
// runtime (removed outside karga, or a state restored on another host), and the workloads whose
// container was created from another spec (changed outside karga), so the plan creates them again.
func existing(ctx context.Context, rt ports.Runtime, name string, applied []release.AppliedResource) ([]release.AppliedResource, error) {
	objs, err := rt.ListManaged(ctx, name)
	if err != nil {
		return nil, err
	}
	have := map[string]map[string]string{}
	for _, o := range objs {
		have[o.Kind+"/"+o.Name] = o.Labels
	}
	kinds := map[resource.Kind]string{resource.KindWorkload: ports.ObjectWorkload, planning.KindProxy: ports.ObjectWorkload,
		resource.KindNetwork: ports.ObjectNetwork, resource.KindVolume: ports.ObjectVolume}
	var out []release.AppliedResource
	for _, a := range applied {
		k, ok := kinds[a.Kind]
		lbl, present := have[k+"/"+a.RuntimeName]
		if ok && !present {
			continue
		}
		// A container made from another spec than the one recorded (or without a digest label) drifted.
		if d := lbl[ports.LabelDigest]; a.Kind == resource.KindWorkload && a.Digest != "" && d != a.Digest {
			continue
		}
		out = append(out, a)
	}
	return out, nil
}

// anonymousVolumes finds the image VOLUME paths the release's current workload containers keep in
// anonymous volumes. Such data moves to the new container on a recreate but cannot be shared by
// two, so these workloads are never replaced.
func anonymousVolumes(ctx context.Context, rt ports.Runtime, name string) (planning.Anonymous, error) {
	objs, err := rt.ListManaged(ctx, name)
	if err != nil {
		return nil, err
	}
	anon := planning.Anonymous{}
	for _, o := range objs { // found by label: a workload's container name ends with its digest
		if o.Kind != ports.ObjectWorkload || o.Labels[ports.LabelKind] != string(resource.KindWorkload) {
			continue
		}
		st, err := rt.GetWorkload(ctx, o.Name)
		if errors.Is(err, ports.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		w := o.Labels[ports.LabelName]
		for _, m := range st.AnonymousVolumes {
			anon[w] = append(anon[w], m.Target)
		}
	}
	return anon, nil
}

func anonymousWarnings(anon planning.Anonymous) []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(anon)) {
		out = append(out, fmt.Sprintf("workload %s keeps image VOLUME %s in an anonymous volume: upgrades keep it, but uninstall deletes it and it is not in volume backups. Mount a Volume there.",
			name, strings.Join(anon[name], ", ")))
	}
	return out
}
