// Package platform holds what karga's proxies and probes need of the machine karga runs on: the
// proxies' control, network probes, the address pools and whether the runtime can run the proxies.
// The deployment executor, the release proxies and the gateway share one Platform.
package platform

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hasankaradmir/karga-agent/internal/domain/addressing"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// Platform is what karga's proxies and probes need of the machine: the proxies' control, network
// probes, the address pools, and whether the runtime can run the proxies. karga-agent makes one
// and passes it down.
type Platform struct {
	Proxies ports.ProxyControl
	Probe   ports.NetProbe
	// EdgeSubnet is the address range of the network the gateway reaches the release proxies on
	// (D42; empty: addressing.DefaultEdgeSubnet).
	EdgeSubnet string
	// ReleaseSubnets is the pool release networks get their /24 from (D51; empty:
	// addressing.DefaultReleaseSubnets).
	ReleaseSubnets string
	// supported says whether the runtime can run karga's proxies: they rely on bind-mounted unix
	// sockets, inotify and (the gateway) the host network namespace (a local, rootful Docker on Linux).
	supported atomic.Bool
}

// EdgePool returns the edge network's range.
func (p *Platform) EdgePool() string {
	if p.EdgeSubnet == "" {
		return addressing.DefaultEdgeSubnet
	}
	return p.EdgeSubnet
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

// ReleasePool returns the pool of release network subnets.
func (p *Platform) ReleasePool() string {
	if p.ReleaseSubnets == "" {
		return addressing.DefaultReleaseSubnets
	}
	return p.ReleaseSubnets
}
