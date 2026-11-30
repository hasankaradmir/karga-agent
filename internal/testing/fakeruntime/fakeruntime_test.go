package fakeruntime

import (
	"context"
	"slices"
	"testing"

	"github.com/hasankaradmir/karga-server/internal/ports"
	"github.com/hasankaradmir/karga-server/internal/ports/runtimetest"
)

func TestContract(t *testing.T) {
	rt := New("redis:7.4")
	rt.ImageVolumes = map[string][]string{"redis:7.4": {"/data"}}
	runtimetest.Run(t, rt, runtimetest.Config{
		Image:          "busybox:1.37",
		SleepCommand:   []string{"sleep", "300"},
		HealthyCommand: []string{"true"},
		VolumeImage:    "redis:7.4",
		VolumePath:     "/data",
	})
}

// TestHomeLabel: with a Home, what the runtime creates carries it, and ListManaged leaves out
// another home's objects but keeps those without the label (created before it) (SI-04).
func TestHomeLabel(t *testing.T) {
	ctx := context.Background()
	rt := New()
	rt.Home = "/var/lib/karga"
	lbl := func(home string) map[string]string {
		l := map[string]string{ports.LabelManaged: "true", ports.LabelRelease: "web"}
		if home != "" {
			l[ports.LabelHome] = home
		}
		return l
	}
	if err := rt.CreateNetwork(ctx, ports.NetworkRequest{Name: "mine", Labels: lbl("")}); err != nil {
		t.Fatal(err)
	}
	if got := rt.Networks["mine"].Labels[ports.LabelHome]; got != rt.Home {
		t.Fatalf("created with home %q", got)
	}
	rt.Networks["theirs"] = ports.NetworkRequest{Name: "theirs", Labels: lbl("/srv/other")}
	rt.Networks["old"] = ports.NetworkRequest{Name: "old", Labels: lbl("")}
	objs, err := rt.ListManaged(ctx, "web")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, o := range objs {
		names = append(names, o.Name)
	}
	if !slices.Equal(names, []string{"mine", "old"}) {
		t.Fatalf("listed %v", names)
	}
}
