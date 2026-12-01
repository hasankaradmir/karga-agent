// Package platform holds what karga's proxies and probes need of the machine karga runs on: the
// proxies' control, network probes, the address pools and whether the runtime can run the proxies.
// The deployment executor, the release proxies and the gateway share one Platform.
package platform

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// IPOverlap reports whether two bind addresses can conflict: equal, or either binds every address.
func IPOverlap(a, b string) bool {
	if a == b {
		return true
	}
	unspecified := func(s string) bool {
		ip := net.ParseIP(s)
		return s == "" || (ip != nil && ip.IsUnspecified())
	}
	return unspecified(a) || unspecified(b)
}

// Platform is what karga's proxies and probes need of the machine: the proxies' control, network
// probes, the address pools, and whether the runtime can run the proxies. karga-agent makes one
// and passes it down.
type Platform struct {
	Proxies ports.ProxyControl
	Probe   ports.NetProbe
	// EdgeSubnet is the address range of the network the gateway reaches the release proxies on
	// (D42; empty: DefaultEdgeSubnet).
	EdgeSubnet string
	// ReleaseSubnets is the pool release networks get their /24 from (D51; empty:
	// DefaultReleaseSubnets).
	ReleaseSubnets string
	// supported says whether the runtime can run karga's proxies: they rely on bind-mounted unix
	// sockets, inotify and (the gateway) the host network namespace (a local, rootful Docker on Linux).
	supported atomic.Bool
}

// DefaultEdgeSubnet is the edge network's range unless karga-agent is told another one.
const DefaultEdgeSubnet = "10.213.0.0/16"

// EdgePool returns the edge network's range.
func (p *Platform) EdgePool() string {
	if p.EdgeSubnet == "" {
		return DefaultEdgeSubnet
	}
	return p.EdgeSubnet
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

// UseRuntime records whether the runtime described by info can run karga's proxies.
func (p *Platform) UseRuntime(info ports.RuntimeInfo) {
	p.supported.Store(info.Has(ports.CapGateway))
}

// Supported reports whether the runtime can run karga's proxies.
func (p *Platform) Supported() bool { return p.supported.Load() }

// ProxyReadyTimeout bounds how long a proxy may take to route to a new backend.
const ProxyReadyTimeout = 30 * time.Second

// ProxyDrainTimeout bounds how long a replaced proxy or gateway waits for its connections to end.
const ProxyDrainTimeout = 30 * time.Second

// EnvoyErr adds what an Envoy container logged about rejected configuration to err, so a config
// Envoy refused (e.g. a port it cannot bind) is reported instead of only a timeout.
func EnvoyErr(ctx context.Context, rt interface {
	Logs(ctx context.Context, name string, tail int, follow bool, w io.Writer) error
}, container string, err error) error {
	if err == nil {
		return nil
	}
	var out strings.Builder
	if lerr := rt.Logs(ctx, container, 50, false, &out); lerr != nil {
		return err
	}
	var why []string
	for _, line := range strings.Split(out.String(), "\n") {
		if strings.Contains(line, "rejected") || strings.Contains(line, "][error]") || strings.Contains(line, "][critical]") {
			why = append(why, strings.TrimSpace(line))
		}
	}
	if len(why) == 0 {
		return err
	}
	return fmt.Errorf("%w; %s logged:\n  %s", err, container, strings.Join(why[max(0, len(why)-3):], "\n  "))
}
