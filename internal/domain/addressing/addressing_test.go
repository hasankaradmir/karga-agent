package addressing

import (
	"errors"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/hasankaradmir/karga-agent/internal/domain/fault"
)

func prefixes(ss ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(ss))
	for i, s := range ss {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

// A release network gets the first /24 of the pool no network of the runtime overlaps.
func TestFreeReleaseSubnet(t *testing.T) {
	for _, c := range []struct {
		pool  string
		taken []netip.Prefix
		want  string
	}{
		{"10.214.0.0/16", nil, "10.214.0.0/24"},
		{"10.214.0.0/16", prefixes("10.214.0.0/24", "10.214.1.0/24", "172.17.0.0/16"), "10.214.2.0/24"},
		{"10.214.0.0/16", prefixes("10.214.0.0/23", "10.214.3.0/24"), "10.214.2.0/24"},
		{"10.214.0.0/16", prefixes("10.0.0.0/8"), ""}, // a network over the whole pool
		{"10.214.7.0/24", prefixes("10.214.7.0/24"), ""},
	} {
		got, err := FreeReleaseSubnet(c.pool, c.taken)
		if c.want == "" {
			if err == nil || !strings.Contains(err.Error(), "no free /24 left in the release subnets "+c.pool) {
				t.Fatalf("%s %v: want full, got %s %v", c.pool, c.taken, got, err)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Fatalf("%s %v: got %s %v, want %s", c.pool, c.taken, got, err, c.want)
		}
	}
}

func TestValidateReleaseSubnets(t *testing.T) {
	if err := ValidateReleaseSubnets("10.214.0.0/16", DefaultEdgeSubnet); err != nil {
		t.Fatal(err)
	}
	for in, want := range map[string]string{
		"nope":           "release subnets \"nope\"",
		"fd00::/64":      "want an IPv4 range from /8 to /24",
		"10.214.0.0/25":  "want an IPv4 range from /8 to /24",
		"10.214.0.1/16":  "want the range's first address, 10.214.0.0/16",
		"10.0.0.0/8":     "overlaps the edge subnet 10.213.0.0/16",
		"10.213.64.0/18": "overlaps the edge subnet 10.213.0.0/16",
	} {
		if err := ValidateReleaseSubnets(in, DefaultEdgeSubnet); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: want %q, got %v", in, want, err)
		}
	}
}

// PickPair takes the next two free addresses from next on, wrapping, and never the network address,
// Docker's gateway (.1) or the broadcast address.
func TestPickPair(t *testing.T) {
	// a /28 has offsets 2..14 usable: 13 addresses, .2 to .14.
	all := map[string]bool{}
	for i := 2; i <= 14; i++ {
		all["10.213.0."+strconv.Itoa(i)] = true
	}
	allBut := func(free ...string) map[string]bool {
		used := maps.Clone(all)
		for _, ip := range free {
			delete(used, ip)
		}
		return used
	}
	for _, c := range []struct {
		name     string
		subnet   string
		used     map[string]bool
		next     uint32
		want     []string
		wantNext uint32
		err      bool
	}{
		{"empty pool", "10.213.0.0/28", nil, 0, []string{"10.213.0.2", "10.213.0.3"}, 2, false},
		{"after the last pair", "10.213.0.0/28", nil, 2, []string{"10.213.0.4", "10.213.0.5"}, 4, false},
		{"skips used", "10.213.0.0/28", map[string]bool{"10.213.0.2": true, "10.213.0.4": true}, 0, []string{"10.213.0.3", "10.213.0.5"}, 4, false},
		{"wraps", "10.213.0.0/28", nil, 12, []string{"10.213.0.14", "10.213.0.2"}, 1, false},
		{"last two free", "10.213.0.0/28", allBut("10.213.0.14", "10.213.0.2"), 5, []string{"10.213.0.14", "10.213.0.2"}, 1, false},
		{"one free", "10.213.0.0/28", allBut("10.213.0.7"), 0, nil, 0, true},
		{"full", "10.213.0.0/28", all, 3, nil, 3, true},
		{"bad subnet", "nope", nil, 0, nil, 0, true},
	} {
		got, next, err := PickPair(c.subnet, c.used, c.next)
		if (err != nil) != c.err || !slices.Equal(got, c.want) || next != c.wantNext {
			t.Errorf("%s: PickPair = %v, %d, %v; want %v, %d (error %v)", c.name, got, next, err, c.want, c.wantNext, c.err)
		}
		for _, ip := range got {
			if strings.HasSuffix(ip, ".0") || strings.HasSuffix(ip, ".1") || strings.HasSuffix(ip, ".15") {
				t.Errorf("%s: %s is the network, gateway or broadcast address", c.name, ip)
			}
		}
	}
	if _, _, err := PickPair("10.213.0.0/28", all, 0); !errors.Is(err, fault.ErrConflict) || err.Error() != "edge network 10.213.0.0/28: no free addresses left: already exists" {
		t.Errorf("full pool: %v", err)
	}
}
