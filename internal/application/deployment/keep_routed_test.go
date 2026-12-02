package deployment

import (
	"errors"
	"slices"
	"testing"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/domain/release"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// keepRouted keeps what traffic goes to: the recorded container while it is routed, else the
// routed one, recorded anew.
func TestKeepRouted(t *testing.T) {
	obj := func(name string) ports.Object {
		return ports.Object{Kind: ports.ObjectWorkload, Name: name, Labels: map[string]string{ports.LabelDigest: "d-" + name}}
	}
	web := release.AppliedResource{Kind: resource.KindWorkload, Name: "web", RuntimeName: "web-1", Digest: "d-web-1"}
	for _, c := range []struct {
		name     string
		applied  []release.AppliedResource
		objs     []ports.Object
		routed   string
		removeFn error
		removed  []string
		repaired []string // RuntimeName/Digest of what is recorded anew
		err      bool
	}{
		{"recorded routed: the other goes", []release.AppliedResource{web}, []ports.Object{obj("web-1"), obj("web-2")}, "", nil, []string{"web-2"}, nil, false},
		{"other routed: the recorded goes", []release.AppliedResource{web}, []ports.Object{obj("web-1"), obj("web-2")}, "web-2", nil, []string{"web-1"}, []string{"web-2/d-web-2"}, false},
		{"recorded gone: the other is recorded", []release.AppliedResource{web}, []ports.Object{obj("web-2")}, "", nil, nil, []string{"web-2/d-web-2"}, false},
		{"two others, the first routed", []release.AppliedResource{web}, []ports.Object{obj("web-1"), obj("web-2"), obj("web-3")}, "web-2", nil,
			[]string{"web-1", "web-3"}, []string{"web-2/d-web-2"}, false},
		{"another kind is left", []release.AppliedResource{{Kind: resource.KindVolume, Name: "web", RuntimeName: "v"}}, []ports.Object{obj("web-2")}, "", nil, nil, nil, false},
		{"not a workload object", []release.AppliedResource{web}, []ports.Object{{Kind: ports.ObjectVolume, Name: "web-2"}}, "", nil, nil, nil, false},
		{"a removal fails", []release.AppliedResource{web}, []ports.Object{obj("web-1"), obj("web-2")}, "", errors.New("busy"), []string{"web-2"}, nil, true},
	} {
		var removed []string
		r := replacement{kind: resource.KindWorkload,
			mine:   func(a release.AppliedResource, o ports.Object) bool { return a.Name == "web" },
			routed: func(a release.AppliedResource, o ports.Object) bool { return o.Name == c.routed },
			remove: func(name string) error { removed = append(removed, name); return c.removeFn },
		}
		got, err := keepRouted(c.applied, c.objs, r)
		var repaired []string
		for _, a := range got {
			repaired = append(repaired, a.RuntimeName+"/"+a.Digest)
		}
		if (err != nil) != c.err || !slices.Equal(removed, c.removed) || !slices.Equal(repaired, c.repaired) {
			t.Errorf("%s: removed %v, repaired %v, error %v", c.name, removed, repaired, err)
		}
	}
}
