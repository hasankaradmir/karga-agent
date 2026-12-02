// What the gateway serves and how it is: the reads, apart from the syncs that change it.

package gateway

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/hasankaradmir/karga-sdk/resource"

	gatewaydomain "github.com/hasankaradmir/karga-agent/internal/domain/gateway"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// Current returns the gateway container: the one made from this server's settings if it exists,
// else any; ports.ErrNotFound when there is none.
func (g *Gateway) Current(ctx context.Context) (string, error) {
	gws, err := gateways(ctx, g.rt)
	if err != nil {
		return "", err
	}
	if len(gws) == 0 {
		return "", fmt.Errorf("gateway %w", ports.ErrNotFound)
	}
	want := request(g.platform.Proxies, g.files.Gateway.Dir()).Name
	if i := slices.IndexFunc(gws, func(o ports.Object) bool { return o.Name == want }); i >= 0 {
		return gws[i].Name, nil
	}
	return gws[0].Name, nil
}

// State is the health of the gateway.
type State struct {
	// Container is the gateway container's state, or "missing" when no release needs it.
	Container string
	Ready     bool
	Version   string
	Image     string
	Listen    []string
	AccessLog bool
	// Revision is the settings revision in force (0: the defaults, none applied).
	Revision int
	// Error says why the admin API could not be read, if it could not.
	Error string
}

// Health reads the gateway container and Envoy's admin API.
func (g *Gateway) Health(ctx context.Context) (State, error) {
	rt, h := g.rt, g.platform
	settings, rev, err := g.files.Settings.Settings(0)
	if err != nil {
		return State{}, err
	}
	st := State{AccessLog: settings.AccessLog, Listen: settings.Listen, Revision: rev}
	name, err := g.Current(ctx)
	var ws ports.WorkloadStatus
	if err == nil {
		ws, err = rt.GetWorkload(ctx, name)
	}
	switch {
	case errors.Is(err, ports.ErrNotFound):
		st.Container = "missing"
		return st, nil
	case err != nil:
		return st, err
	}
	st.Container = ws.State
	if src := ws.Labels[labelSource]; strings.Contains(src, " ") {
		st.Image = src[strings.LastIndex(src, " ")+1:]
	}
	if st.Ready, err = h.Proxies.Live(ctx, g.adminDir(name)); err != nil {
		st.Error = err.Error()
		return st, nil
	}
	st.Version, _ = h.Proxies.Version(ctx, g.adminDir(name))
	return st, nil
}

// Exposed is a service port the gateway serves on a listener.
type Exposed struct {
	Listener string // name:port
	Route    string // "tcp" or host+path
	Release  string
	Service  string // name:port
	Upstream string
}

// Routes lists what the gateway serves, as computed from the release proxies.
func (g *Gateway) Routes(ctx context.Context) ([]Exposed, error) {
	settings, err := ReadSettings(g.files.Settings)
	if err != nil {
		return nil, err
	}
	targets, err := g.findTargets(ctx)
	if err != nil {
		return nil, err
	}
	var out []Exposed
	for _, t := range targets {
		for _, r := range t.Routes {
			up, ok := t.upstream(r.Service, r.Port)
			l, defined := gatewaydomain.ListenerOf(settings, r.Listener)
			if !ok || !defined {
				continue
			}
			route := routeText(r)
			out = append(out, Exposed{Listener: fmt.Sprintf("%s:%d", l.Name, l.Port), Route: route, Release: t.Release,
				Service: fmt.Sprintf("%s:%d", r.Service, r.Port), Upstream: up})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Listener != out[j].Listener {
			return out[i].Listener < out[j].Listener
		}
		return out[i].Route < out[j].Route
	})
	return out, nil
}

// routeText shows route r: tcp, or its host and path, exact or rewritten to its to.
func routeText(r Route) string {
	if r.Host == "" {
		return "tcp"
	}
	route := r.Host + r.Path
	switch {
	case r.PathType == resource.PathExact:
		route += " (exact)"
	case r.To != "":
		route += " → " + r.To
	}
	return route
}

// Users returns, per listener, the release/service names that expose something on it.
func (g *Gateway) Users(ctx context.Context) (map[string][]string, error) {
	targets, err := g.findTargets(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, t := range targets {
		for _, r := range t.Routes {
			if u := t.Release + "/" + r.Service; !slices.Contains(out[r.Listener], u) {
				out[r.Listener] = append(out[r.Listener], u)
			}
		}
	}
	return out, nil
}
