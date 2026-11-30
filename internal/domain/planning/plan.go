// Package planning makes a release's plan: resource digests, the diff against what is applied, the
// dependency order, the update strategy of each change and the release proxy's spec.
package planning

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/domain/release"
)

// Summary is what a plan does to one resource, as shown to the user.
type Summary struct {
	Kind   resource.Kind
	Name   string
	Action string
	Fields []FieldChange
	// Strategy is how a workload update is applied (recreate or replace); StrategyReason says why
	// a requested replace fell back to recreate.
	Strategy       resource.Strategy
	StrategyReason string
	// Notice says what deleting a volume does to its data ("" for other changes).
	Notice string
}

// Label returns the strategy shown next to a change, e.g. "replace" or "recreate: mounts volume x read-write".
func (c Summary) Label() string {
	if c.StrategyReason != "" {
		return string(c.Strategy) + ": " + c.StrategyReason
	}
	return string(c.Strategy)
}

// FieldChange is one changed field, as JSON values. Secret values show only that they changed.
type FieldChange struct {
	Path, Old, New string
}

// ResourceDiff is how one resource differs between two revisions.
type ResourceDiff struct {
	Kind   resource.Kind
	Name   string
	Action string // create, update or delete (from the first to the second)
	Fields []FieldChange
}

// Change is what a plan does to one resource: its summary, and what the executor needs to apply it.
type Change struct {
	Summary
	// Resource is the desired resource (nil for delete).
	Resource *resource.Resource `json:"-"`
	// Spec and Digest describe the desired state to record once applied.
	Spec   json.RawMessage `json:"-"`
	Digest string          `json:"-"`
	// Applied is the current state (nil for create).
	Applied *release.AppliedResource `json:"-"`
	// RuntimeName is the runtime object the change creates or replaces.
	RuntimeName string `json:"-"`
	// Proxy is the desired proxy of a KindProxy change (nil for delete).
	Proxy *ProxySpec `json:"-"`
}

// Plan is the ordered set of changes from the applied state to a manifest.
type Plan struct {
	Changes []Change
}

// Summaries are the plan's changes as shown to the user.
func (p Plan) Summaries() []Summary {
	out := make([]Summary, len(p.Changes))
	for i, c := range p.Changes {
		out[i] = c.Summary
	}
	return out
}

// HasChanges reports whether applying the plan would touch the runtime.
func (p Plan) HasChanges() bool {
	for _, c := range p.Changes {
		if c.Action != ActionUnchanged {
			return true
		}
	}
	return false
}

// Actions in a plan.
const (
	ActionCreate    = "create"
	ActionUpdate    = "update"
	ActionDelete    = "delete"
	ActionUnchanged = "unchanged"
)

// Containers names the containers workload may run as while the plan runs: the one the plan gives
// it, then the one it ran as before (a recreate removes that one first, a replace last).
func (p Plan) Containers(workload string) []string {
	var out []string
	for _, c := range p.Changes {
		if c.Kind != resource.KindWorkload || c.Name != workload {
			continue
		}
		if c.Action != ActionDelete {
			out = append(out, c.RuntimeName)
		}
		if c.Applied != nil && c.Applied.RuntimeName != c.RuntimeName {
			out = append(out, c.Applied.RuntimeName)
		}
	}
	return out
}

// withoutStrategy drops updateStrategy and dependsOn: they decide how and when a change is applied,
// not what runs.
func withoutStrategy(r resource.Resource) resource.Resource {
	if w, ok := r.Spec.(*resource.WorkloadSpec); ok && (w.UpdateStrategy != nil || w.DependsOn != nil) {
		c := *w
		c.UpdateStrategy, c.DependsOn = nil, nil
		r.Spec = &c
	}
	return r
}

// Anonymous are, per workload name, the image VOLUME paths its current container keeps in anonymous
// volumes (no Volume is mounted there). They are found in the runtime before planning.
type Anonymous map[string][]string

// Deletions are the changes that delete what is applied and no longer desired: workloads first,
// then by name.
func Deletions(current map[Key]release.AppliedResource) []Change {
	var removed []release.AppliedResource
	for _, a := range current {
		removed = append(removed, a)
	}
	sort.Slice(removed, func(i, j int) bool {
		if kindRank[removed[i].Kind] != kindRank[removed[j].Kind] {
			return kindRank[removed[i].Kind] > kindRank[removed[j].Kind] // workloads first
		}
		return removed[i].Name < removed[j].Name
	})
	var out []Change
	for _, a := range removed {
		c := Change{Summary: Summary{Kind: a.Kind, Name: a.Name, Action: ActionDelete}, Applied: &a, RuntimeName: a.RuntimeName}
		c.Notice = c.note()
		out = append(out, c)
	}
	return out
}

// StrategyFor decides how a workload update is applied. replace runs the new container next to the
// old one, which is only safe without read-write volumes (two writers on the same data) and with a
// healthcheck (to know it is ready).
func StrategyFor(w *resource.WorkloadSpec, anon []string, override resource.Strategy) (resource.Strategy, string) {
	requested, _ := w.Strategy()
	if override != "" {
		requested = override
	}
	if requested != resource.StrategyReplace {
		return resource.StrategyRecreate, ""
	}
	return Eligible(w, anon)
}

// Eligible checks whether w can be replaced, ignoring what was requested.
func Eligible(w *resource.WorkloadSpec, anon []string) (resource.Strategy, string) {
	for _, m := range w.Mounts {
		if m.Volume != "" && !m.ReadOnly {
			return resource.StrategyRecreate, fmt.Sprintf("mounts volume %s read-write", m.Volume)
		}
	}
	if len(anon) > 0 {
		return resource.StrategyRecreate, fmt.Sprintf("keeps image VOLUME %s in an anonymous volume", strings.Join(anon, ", "))
	}
	if w.HealthCheck == nil {
		return resource.StrategyRecreate, "no healthCheck to verify readiness"
	}
	return resource.StrategyReplace, ""
}

// DeletedVolumes lists the volumes the plan deletes with their data (retention delete).
func (p Plan) DeletedVolumes() []string {
	var out []string
	for _, c := range p.Changes {
		if c.DeletesVolume() {
			out = append(out, c.Name)
		}
	}
	return out
}

// DeletesVolume reports whether c deletes a volume and its data (retention delete).
func (c Change) DeletesVolume() bool {
	return c.Action == ActionDelete && c.Kind == resource.KindVolume && c.Applied != nil && VolumeRetention(c.Applied.Spec) == "delete"
}

// note explains what deleting a volume does to its data ("" for other changes).
func (c Change) note() string {
	switch {
	case c.Action != ActionDelete || c.Kind != resource.KindVolume:
		return ""
	case c.DeletesVolume():
		return "its data is deleted"
	default:
		return "kept in the runtime: retention retain"
	}
}

// Key identifies a resource inside a release.
type Key struct {
	Kind resource.Kind
	Name string
}

func KeyOf(r resource.Resource) Key { return Key{Kind: r.Kind, Name: r.Metadata.Name} }

func VolumeRetention(spec []byte) string {
	var v struct {
		Spec resource.VolumeSpec `json:"spec"`
	}
	_ = json.Unmarshal(spec, &v) // a spec karga stored; unreadable keeps the volume (retention "")
	return v.Spec.Retention
}
