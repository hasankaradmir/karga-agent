// Package addressing holds the rules of karga's address pools: the edge network's range, the pool
// release networks get their /24 from, and the pair of edge addresses each release proxy gets.
package addressing

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"slices"

	"github.com/hasankaradmir/karga-sdk/packages"

	"github.com/hasankaradmir/karga-agent/internal/domain/fault"
)

// DefaultEdgeSubnet is the edge network's range unless karga-agent is told another one.
const DefaultEdgeSubnet = "10.213.0.0/16"

// DefaultReleaseSubnets is the pool release networks get their subnets from unless karga-agent is
// told another one (D51); packages see it as .Host.ReleaseSubnets.
const DefaultReleaseSubnets = packages.DefaultReleaseSubnets

// ValidateReleaseSubnets checks a pool of release network subnets: IPv4, from /8 to /24, apart from
// the edge network's range.
func ValidateReleaseSubnets(s, edge string) error {
	p, err := netip.ParsePrefix(s)
	switch {
	case err != nil:
		return fmt.Errorf("release subnets %q: %w", s, err)
	case !p.Addr().Is4() || p.Bits() < 8 || p.Bits() > 24:
		return fmt.Errorf("release subnets %q: want an IPv4 range from /8 to /24", s)
	case p.Masked() != p:
		return fmt.Errorf("release subnets %q: want the range's first address, %s", s, p.Masked())
	}
	if e, err := netip.ParsePrefix(edge); err == nil && e.Overlaps(p) {
		return fmt.Errorf("release subnets %q overlaps the edge subnet %s", s, edge)
	}
	return nil
}

// FreeReleaseSubnet returns the first /24 of pool that no network in taken overlaps.
func FreeReleaseSubnet(pool string, taken []netip.Prefix) (string, error) {
	p, err := netip.ParsePrefix(pool)
	if err != nil {
		return "", fmt.Errorf("release subnets %q: %w", pool, err)
	}
	for a, ok := p.Masked().Addr(), true; ok && p.Contains(a); a, ok = next24(a) {
		if next := netip.PrefixFrom(a, 24); !overlapsAny(next, taken) {
			return next.String(), nil
		}
	}
	return "", fmt.Errorf("no free /24 left in the release subnets %s: remove unused networks, or give karga-agent a larger --release-subnets", pool)
}

// overlapsAny reports whether a prefix of taken overlaps p.
func overlapsAny(p netip.Prefix, taken []netip.Prefix) bool {
	return slices.ContainsFunc(taken, func(t netip.Prefix) bool { return t.Overlaps(p) })
}

// next24 is the first address of the /24 after a's; false past the last of the IPv4 space.
func next24(a netip.Addr) (netip.Addr, bool) {
	b := a.As4()
	switch {
	case b[2] < 255:
		b[2]++
	case b[1] < 255: // the next /24 is in the next /16
		b[1]++
		b[2] = 0
	case b[0] < 255:
		b[0]++
		b[1], b[2] = 0, 0
	default:
		return a, false
	}
	return netip.AddrFrom4(b), true
}

// ValidateEdgeSubnet checks an edge network range: IPv4, from /16 to /28.
func ValidateEdgeSubnet(s string) error {
	p, err := netip.ParsePrefix(s)
	switch {
	case err != nil:
		return fmt.Errorf("edge subnet %q: %w", s, err)
	case !p.Addr().Is4() || p.Bits() < 16 || p.Bits() > 28:
		return fmt.Errorf("edge subnet %q: want an IPv4 range from /16 to /28", s)
	case p.Masked() != p:
		return fmt.Errorf("edge subnet %q: want the range's first address, %s", s, p.Masked())
	}
	return nil
}

// PickPair takes the next two addresses of subnet that used does not hold, from offset next on
// (wrapping), leaving out the network address, Docker's gateway (the first) and the broadcast
// address. It returns the pair and the offset to look from next time.
func PickPair(subnet string, used map[string]bool, next uint32) (pair []string, nextAfter uint32, err error) {
	prefix, err := netip.ParsePrefix(subnet)
	if err != nil {
		return nil, next, err
	}
	base := binary.BigEndian.Uint32(prefix.Masked().Addr().AsSlice())
	size := uint32(1) << (32 - prefix.Bits())
	first, last := uint32(2), size-2 // offsets: .0 is the network, .1 Docker's gateway, size-1 broadcast
	count := last - first + 1
	nextAfter = next
	for i := uint32(0); i < count && len(pair) < 2; i++ {
		n := (next + i) % count
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], base+first+n)
		if ip := netip.AddrFrom4(b).String(); !used[ip] {
			pair = append(pair, ip)
			nextAfter = (n + 1) % count
		}
	}
	if len(pair) < 2 {
		return nil, next, fmt.Errorf("edge network %s: no free addresses left: %w", subnet, fault.ErrConflict)
	}
	return pair, nextAfter, nil
}
