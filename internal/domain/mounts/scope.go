// Package mounts is what a volume operation acts on (D45): the workloads that mount a volume, and
// what a backup or restore stops and starts again, in which order.
package mounts

import (
	"slices"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
)

// WithDependents returns the workloads among names and those that depend on them through
// dependsOn (one of their Services), at any depth, in start order: dependencies first. Stopping
// them goes the other way.
func WithDependents(rs []resource.Resource, names []string) ([]string, error) {
	target := serviceTargets(rs)
	ordered, err := orderedWorkloads(rs, target)
	if err != nil {
		return nil, err
	}
	in := map[string]bool{}
	for _, n := range names {
		in[n] = true
	}
	for _, r := range ordered { // dependencies come first, so one pass reaches every depth
		w := r.Spec.(*resource.WorkloadSpec)
		if slices.ContainsFunc(w.DependsOn, func(s string) bool { return in[target[s]] }) {
			in[r.Metadata.Name] = true
		}
	}
	var out []string
	for _, r := range ordered {
		if in[r.Metadata.Name] {
			out = append(out, r.Metadata.Name)
		}
	}
	return out, nil
}

// serviceTargets are the workload each Service of rs targets, by Service name.
func serviceTargets(rs []resource.Resource) map[string]string {
	target := map[string]string{}
	for _, r := range rs {
		if s, ok := r.Spec.(*resource.ServiceSpec); ok {
			target[r.Metadata.Name] = s.Workload
		}
	}
	return target
}

// orderedWorkloads are the workloads of rs in start order, by dependsOn alone (through target): rs
// need not hold networks, volumes or files.
func orderedWorkloads(rs []resource.Resource, target map[string]string) ([]resource.Resource, error) {
	var ws []resource.Resource
	for _, r := range rs {
		if _, ok := r.Spec.(*resource.WorkloadSpec); ok {
			ws = append(ws, r)
		}
	}
	return planning.OrderBy(ws, func(r resource.Resource) []planning.Key {
		var deps []planning.Key
		for _, s := range r.Spec.(*resource.WorkloadSpec).DependsOn {
			if w, ok := target[s]; ok {
				deps = append(deps, planning.Key{Kind: resource.KindWorkload, Name: w})
			}
		}
		return deps
	})
}

// Mounter is a workload that mounts a volume: its name, container and mount.
type Mounter struct {
	Name, Runtime, Path string
	ReadOnly            bool
}

// Mounters lists the applied workloads that mount volume; known reports whether volume is applied.
func Mounters(volume string, applied []release.AppliedResource) (out []Mounter, known bool, err error) {
	for _, a := range applied {
		known = known || (a.Kind == resource.KindVolume && a.Name == volume)
		if a.Kind != resource.KindWorkload {
			continue
		}
		r, err := resource.DecodeStored(a.Spec)
		if err != nil {
			return nil, known, err
		}
		for _, m := range r.Spec.(*resource.WorkloadSpec).Mounts {
			if m.Volume == volume {
				out = append(out, Mounter{a.Name, a.RuntimeName, m.MountPath, m.ReadOnly})
			}
		}
	}
	return out, known, nil
}

// Scope is what a volume operation stops and starts again: workloads in start order (those they
// depend on first), with their containers and specs.
type Scope struct {
	Order     []string
	Container map[string]string
	Spec      map[string]*resource.WorkloadSpec
}

// ScopeOf is the mounters ms (only those writing to the volume, with writers) and every workload
// that depends on them through dependsOn. The dependencies come from manifest, the current
// revision's (the applied specs leave dependsOn out); containers and specs from applied.
func ScopeOf(manifest []resource.Resource, applied []release.AppliedResource, ms []Mounter, writers bool) (Scope, error) {
	sc := Scope{Container: map[string]string{}, Spec: map[string]*resource.WorkloadSpec{}}
	for _, a := range applied {
		if a.Kind != resource.KindWorkload {
			continue
		}
		r, err := resource.DecodeStored(a.Spec)
		if err != nil {
			return Scope{}, err
		}
		sc.Container[a.Name], sc.Spec[a.Name] = a.RuntimeName, r.Spec.(*resource.WorkloadSpec)
	}
	var names []string
	for _, m := range ms {
		if !writers || !m.ReadOnly {
			names = append(names, m.Name)
		}
	}
	order, err := WithDependents(manifest, names)
	for _, n := range order {
		if _, ok := sc.Container[n]; ok { // applied: it has a container to stop
			sc.Order = append(sc.Order, n)
		}
	}
	return sc, err
}
