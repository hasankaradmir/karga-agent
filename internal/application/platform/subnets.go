package platform

import (
	"fmt"
	"net/netip"

	"github.com/hasankaradmir/karga-sdk/packages"
)

// DefaultReleaseSubnets is the pool release networks get their subnets from unless karga-agent is
// told another one (D51); packages see it as .Host.ReleaseSubnets.
const DefaultReleaseSubnets = packages.DefaultReleaseSubnets

// ReleasePool returns the pool of release network subnets.
func (p *Platform) ReleasePool() string {
	if p.ReleaseSubnets == "" {
		return DefaultReleaseSubnets
	}
	return p.ReleaseSubnets
}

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
	for a := p.Masked().Addr(); p.Contains(a); {
		next := netip.PrefixFrom(a, 24)
		free := true
		for _, t := range taken {
			if t.Overlaps(next) {
				free = false
				break
			}
		}
		if free {
			return next.String(), nil
		}
		b := a.As4()
		if b[2] == 255 { // the next /24 is in the next /16
			if b[1] == 255 {
				if b[0] == 255 {
					break
				}
				b[0]++
			}
			b[1]++
			b[2] = 0
		} else {
			b[2]++
		}
		a = netip.AddrFrom4(b)
	}
	return "", fmt.Errorf("no free /24 left in the release subnets %s: remove unused networks, or give karga-agent a larger --release-subnets", pool)
}
