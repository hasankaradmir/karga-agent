// What the gateway routes to: each release proxy's address, ports and routes.

package gateway

import (
	"context"
	"net"
	"slices"
	"sort"
	"strconv"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/application/edge"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// Port is a service port of a release proxy the gateway forwards to, at the proxy's edge address
// (D42).
type Port struct {
	Service string
	Port    int
}

// Route attaches a service port to a gateway listener: by Host and Path (a prefix) on an http or
// https listener, or alone on a tcp one.
type Route struct {
	Service  string `yaml:"service"`
	Port     int    `yaml:"port"`
	Listener string `yaml:"listener"`
	Host     string `yaml:"host,omitempty"`
	// Path and PathType (prefix, by segment, or exact) select the requests; To (with a prefix)
	// replaces the prefix in what the service receives.
	Path     string `yaml:"path,omitempty"`
	PathType string `yaml:"pathType,omitempty"`
	To       string `yaml:"to,omitempty"`
	// TLSSecret and CertDir (its materialized directory, with tls.crt and tls.key) serve HTTPS.
	TLSSecret string `yaml:"tlsSecret,omitempty"`
	CertDir   string `yaml:"certDir,omitempty"`
}

// key is what the route takes on its listener (resource.Exposure.RouteKey).
func (r Route) key() string {
	return resource.Exposure{Host: r.Host, Path: r.Path, PathType: r.PathType}.RouteKey()
}

// Target is one release proxy the gateway forwards to, with what its release exposes.
type Target struct {
	Release, Container string
	// IP is the proxy's address on the edge network.
	IP     string
	Ports  []Port
	Routes []Route
}

// upstream is where the gateway reaches a service port of the target: its proxy's edge address
// and the service port itself.
func (t Target) upstream(service string, port int) (string, bool) {
	if !slices.ContainsFunc(t.Ports, func(p Port) bool { return p.Service == service && p.Port == port }) {
		return "", false
	}
	return net.JoinHostPort(t.IP, strconv.Itoa(port)), true
}

// findTargets lists every release proxy that publishes upstream ports, with its release's routes.
func (g *Gateway) findTargets(ctx context.Context) ([]Target, error) {
	rt := g.rt
	objs, err := rt.ListLabeled(ctx, edge.LabelIP)
	if err != nil {
		return nil, err
	}
	var out []Target
	revisions := map[string]int{}
	revision := func(o ports.Object) int { n, _ := strconv.Atoi(o.Labels[ports.LabelRevision]); return n }
	for _, o := range objs {
		rel := o.Labels[ports.LabelRelease]
		proxy, routes, err := g.readExpose(rel)
		if err != nil {
			g.leftOut(rel, err)
			continue
		}
		t := Target{Release: rel, Container: o.Name, IP: o.Labels[edge.LabelIP], Routes: routes}
		for _, r := range routes {
			if _, seen := t.upstream(r.Service, r.Port); !seen {
				t.Ports = append(t.Ports, Port{Service: r.Service, Port: r.Port})
			}
		}
		// While a proxy replaces another, both are labeled: the gateway uses the one Expose named,
		// or else the newer one.
		i := slices.IndexFunc(out, func(x Target) bool { return x.Release == rel })
		switch {
		case i < 0:
			out = append(out, t)
		case proxy == o.Name || proxy != out[i].Container && revision(o) > revisions[out[i].Container]:
			out[i] = t
		}
		revisions[o.Name] = revision(o)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Release < out[j].Release })
	return out, nil
}

// targetsOf is what the gateway routes to. Another release's certificate that cannot be read leaves
// its routes out; self's fails.
func (g *Gateway) targetsOf(ctx context.Context, self string) ([]Target, error) {
	targets, err := g.findTargets(ctx)
	if err != nil {
		return nil, err
	}
	for i := range targets {
		if err := g.readableCerts(targets[i]); err != nil {
			if targets[i].Release == self {
				return nil, err
			}
			g.leftOut(targets[i].Release, err)
			targets[i].Routes, targets[i].Ports = nil, nil
		}
	}
	return targets, nil
}
