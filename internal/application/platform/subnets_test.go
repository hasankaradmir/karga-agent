package platform

import (
	"net/netip"
	"strings"
	"testing"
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
