package edge

import (
	"context"
	"errors"
	"testing"

	"github.com/hasankaradmir/karga-agent/internal/adapters/homefs"
	"github.com/hasankaradmir/karga-agent/internal/ports"
	"github.com/hasankaradmir/karga-agent/internal/testing/fakeruntime"
)

func TestEdgeAddresses(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	rt := fakeruntime.New("img")
	const subnet = "10.213.0.0/29" // .2 to .6 usable
	if err := Ensure(ctx, rt, subnet); err != nil {
		t.Fatal(err)
	}
	if err := Ensure(ctx, rt, subnet); err != nil {
		t.Fatalf("again: %v", err)
	}
	if n := rt.Networks[Network]; !n.Internal || n.Subnet != subnet || !n.Isolated {
		t.Fatalf("edge network: %+v", n)
	}
	ip := func(rel, avoid string) string {
		t.Helper()
		got, err := IP(ctx, rt, homefs.Gateway{Home: home}, subnet, rel, avoid)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	// A release keeps its pair; a replace takes the other address of it.
	if a, a2, b := ip("a", ""), ip("a", ""), ip("a", "10.213.0.2"); a != "10.213.0.2" || a2 != a || b != "10.213.0.3" {
		t.Fatalf("pair of a: %s %s %s", a, a2, b)
	}
	if b := ip("a", "10.213.0.3"); b != "10.213.0.2" {
		t.Fatalf("back to the first: %s", b)
	}
	// A proxy holding an address (made elsewhere) is skipped.
	if err := rt.CreateWorkload(ctx, ports.WorkloadRequest{Name: "x", Image: "img", Labels: map[string]string{ports.LabelManaged: "true", LabelIP: "10.213.0.4"}}); err != nil {
		t.Fatal(err)
	}
	if c := ip("c", ""); c != "10.213.0.5" {
		t.Fatalf("c: %s", c)
	}
	// c took .5 and .6; a release that goes leaves its pair, given again only after the counter
	// wraps (here at once: the subnet is tiny).
	if err := Release(ctx, homefs.Gateway{Home: home}, "a"); err != nil {
		t.Fatal(err)
	}
	if d := ip("d", ""); d != "10.213.0.2" {
		t.Fatalf("d after the wrap: %s", d)
	}
	if _, err := IP(ctx, rt, homefs.Gateway{Home: home}, subnet, "e", ""); !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("a full subnet: %v", err)
	}
}
