package repairs

import (
	"testing"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/domain/release"
)

// What is applied but gone is recreated by the plan; a lost volume instead waits for the user, and
// so does everything with it, unless emptyVolumes.
func TestMissing(t *testing.T) {
	a := func(kind resource.Kind, name string) release.AppliedResource {
		return release.AppliedResource{Kind: kind, Name: name}
	}
	applied := []release.AppliedResource{a(resource.KindWorkload, "web"), a(resource.KindVolume, "data"), a(resource.KindNetwork, "net")}
	type got struct {
		what     string
		recreate bool
		lost     bool
	}
	for _, c := range []struct {
		name         string
		present      []release.AppliedResource
		emptyVolumes bool
		want         []got
	}{
		{"nothing gone", applied, false, nil},
		{"a workload and a network gone", []release.AppliedResource{a(resource.KindVolume, "data")}, false,
			[]got{{"Workload/web", true, false}, {"Network/net", true, false}}},
		{"the volume gone: it waits, the rest too", []release.AppliedResource{a(resource.KindNetwork, "net")}, false,
			[]got{{"Volume/data", false, true}}},
		{"the volume gone, emptyVolumes: all recreated", []release.AppliedResource{a(resource.KindNetwork, "net")}, true,
			[]got{{"Workload/web", true, false}, {"Volume/data", true, false}}},
	} {
		var out []got
		for _, p := range missing("app", applied, c.present, c.emptyVolumes) {
			if p.key.Release != "app" || p.action != "create" || p.key.What != string(p.kind)+"/"+p.name {
				t.Errorf("%s: %+v", c.name, p)
			}
			out = append(out, got{p.key.What, p.recreate, p.do != nil})
		}
		if len(out) != len(c.want) {
			t.Fatalf("%s: %+v", c.name, out)
		}
		for i := range out {
			if out[i] != c.want[i] {
				t.Errorf("%s: %+v, want %+v", c.name, out[i], c.want[i])
			}
		}
	}
}
