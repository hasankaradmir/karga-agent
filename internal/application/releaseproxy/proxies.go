package releaseproxy

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/application/edge"
	"github.com/hasankaradmir/karga-agent/internal/application/gateway"
	"github.com/hasankaradmir/karga-agent/internal/application/platform"
	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// RevisionOf returns the revision of the container a workload runs as, of names (see
// Plan.containers): the first running one, else the first that exists (a failed replace leaves its
// new container stopped next to the old one, which still serves).
func RevisionOf(ctx context.Context, rt ports.Runtime, names []string) (int, error) {
	var found *ports.WorkloadStatus
	for _, name := range names {
		st, err := rt.GetWorkload(ctx, name)
		if err != nil {
			continue
		}
		if st.State == ports.StateRunning {
			return strconv.Atoi(st.Labels[ports.LabelRevision])
		}
		if found == nil {
			found = &st
		}
	}
	if found == nil {
		return 0, fmt.Errorf("no container of %v: %w", names, ports.ErrNotFound)
	}
	return strconv.Atoi(found.Labels[ports.LabelRevision])
}

// Want is what the release proxy must route to for workload's services to reach it via alias.
func Want(svcs Services, workload, alias string) map[string]string {
	want := map[string]string{}
	for _, n := range svcs.Targeting(workload) {
		for _, p := range svcs.svc[n].Ports {
			if _, ok := svcs.Target(n, p); ok {
				want[cluster(n, p.Port)] = alias // Envoy reports a DNS cluster's host by name
			}
		}
	}
	return want
}

// Clusters are the clusters of the services that send traffic to workload.
func Clusters(svcs Services, workload string) []string {
	var out []string
	for _, n := range svcs.Targeting(workload) {
		for _, p := range svcs.svc[n].Ports {
			out = append(out, cluster(n, p.Port))
		}
	}
	return out
}

// config listens on every service port and routes it to the backend alias of the container
// running the service's workload (override names another alias per workload, for a replace). A
// service whose workload has no container yet is left out until it has one.
func config(ctx context.Context, rt ports.Runtime, plan planning.Plan, svcs Services, override map[string]string) ports.ProxyConfig {
	var cfg ports.ProxyConfig
	for _, n := range svcs.Names() {
		s := svcs.svc[n]
		w := svcs.wl[s.Workload]
		if w == nil {
			continue
		}
		alias, ok := override[s.Workload]
		if !ok {
			rev, err := RevisionOf(ctx, rt, plan.Containers(s.Workload))
			if err != nil {
				continue
			}
			alias = planning.BackendAlias(s.Workload, rev)
		}
		for _, p := range s.Ports {
			port, ok := svcs.Target(n, p)
			if !ok {
				continue
			}
			cluster := cluster(n, p.Port)
			cfg.TCP = append(cfg.TCP, ports.ProxyTCPListener{Address: "0.0.0.0", Port: p.Port, Cluster: cluster})
			cfg.Clusters = append(cfg.Clusters, ports.ProxyCluster{Name: cluster, Host: alias, Port: port, DNS: true})
		}
	}
	return cfg
}

// Write writes the configuration of the release proxy of releaseName for what plan runs (override
// names another backend alias per workload, for a replace).
func (p *Proxies) Write(ctx context.Context, rt ports.Runtime, releaseName string, plan planning.Plan, svcs Services, override map[string]string) error {
	return p.platform.Proxies.Write(ctx, p.files.Releases.ProxyDir(releaseName), config(ctx, rt, plan, svcs, override))
}

// Routes are what the release exposes on the gateway, written next to the proxy's
// configuration for the gateway to read.
func Routes(svcs Services, paths map[planning.Key]string) []gateway.Route {
	var out []gateway.Route
	for _, n := range svcs.Names() {
		s := svcs.svc[n]
		for _, e := range s.Expose {
			p, ok := s.PortNamed(e.Port)
			if !ok {
				continue
			}
			r := gateway.Route{Service: n, Port: p.Port, Listener: e.Listener, Host: e.Host, Path: e.Path, PathType: e.PathType, To: e.To}
			if e.TLS != nil {
				r.TLSSecret, r.CertDir = e.TLS.Secret, paths[planning.Key{Kind: resource.KindSecret, Name: e.TLS.Secret}]
			}
			out = append(out, r)
		}
	}
	return out
}

// containerRequest is the release's Envoy container. It runs as the karga user so it can read its 0700
// directory and karga can reach its admin socket. It joins its first network at creation; the
// others are connected with their own aliases (connectProxy).
func (p *Proxies) containerRequest(request Request, name string, spec planning.ProxySpec, dir, edgeIP string) (ports.WorkloadRequest, error) {
	rel := request.Release
	wr := ports.WorkloadRequest{
		Name:    name,
		Labels:  ports.ManagedLabels(rel, request.Revision, planning.KindProxy, planning.ProxyResource),
		Image:   spec.Image,
		Command: p.platform.Proxies.Command(instance(rel, name)),
		User:    request.User,
		Sysctls: map[string]string{"net.ipv4.ip_unprivileged_port_start": "0"},
		// It binds its ports through the sysctl above and needs no capability (SI-13).
		CapDrop:         []string{"ALL"},
		NoNewPrivileges: true,
		RestartPolicy:   "always",
		Mounts:          []ports.Mount{{Type: ports.MountBind, Source: dir, Target: p.platform.Proxies.Container().MountPath}},
		MemoryBytes:     p.platform.Proxies.Container().MemoryBytes,
		MilliCPU:        p.platform.Proxies.Container().MilliCPU,
		PidsLimit:       p.platform.Proxies.Container().Pids,
		LogMaxSize:      resource.DefaultLogMaxSize,
		LogMaxFiles:     resource.DefaultLogMaxFiles,
	}
	if nets := sortedNetworks(spec); len(nets) > 0 {
		wr.Networks, wr.Aliases = []string{release.RuntimeName(rel, nets[0])}, spec.Networks[nets[0]]
	}
	// It publishes nothing: the gateway reaches it at its edge address (D42).
	wr.Labels[edge.LabelIP] = edgeIP
	return wr, nil
}

func sortedNetworks(spec planning.ProxySpec) []string {
	var out []string
	for n := range spec.Networks {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Create writes the configuration for what runs now and starts the release proxy c names, next to
// the one it replaces if any (both serve the same files; each has its own admin socket). A container
// of that name left by an interrupted operation (owned) is removed first.
func (p *Proxies) Create(ctx context.Context, rt ports.Runtime, request Request, c planning.Change, svcs Services, owned map[string]bool) error {
	if err := p.Write(ctx, rt, request.Release, request.Plan, svcs, nil); err != nil {
		return err
	}
	dir := p.files.Releases.ProxyDir(request.Release)
	if err := p.platform.Proxies.WriteInstance(dir, instance(request.Release, c.RuntimeName), request.Release, 0o600); err != nil {
		return err
	}
	if owned[ports.ObjectWorkload+"/"+c.RuntimeName] && (c.Applied == nil || c.Applied.RuntimeName != c.RuntimeName) {
		if err := ports.RemoveWorkload(ctx, rt, c.RuntimeName); err != nil {
			return err
		}
	}
	ip, err := p.edgeAddress(ctx, rt, request.Release, c)
	if err != nil {
		return err
	}
	wr, err := p.containerRequest(request, c.RuntimeName, *c.Proxy, dir, ip)
	if err != nil {
		return err
	}
	wr.Labels[ports.LabelDigest] = c.Digest
	if err := rt.CreateWorkload(ctx, wr); err != nil {
		return err
	}
	if err := connectNetworks(ctx, rt, request.Release, wr.Name, *c.Proxy, ip); err != nil {
		return err
	}
	return rt.StartWorkload(ctx, wr.Name)
}

// edgeAddress is the edge address of proxy c, on an edge network that exists: of the release's
// pair, the one a proxy c replaces does not hold (it keeps its address until it goes).
func (p *Proxies) edgeAddress(ctx context.Context, rt ports.Runtime, rel string, c planning.Change) (string, error) {
	if err := edge.Ensure(ctx, rt, p.platform.EdgePool()); err != nil {
		return "", err
	}
	avoid := ""
	if c.Applied != nil {
		if st, err := rt.GetWorkload(ctx, c.Applied.RuntimeName); err == nil {
			avoid = st.Labels[edge.LabelIP]
		}
	}
	return edge.IP(ctx, rt, p.files.Gateway, p.platform.EdgePool(), rel, avoid)
}

// connectNetworks connects proxy container name to the release's networks after its first, and to
// the edge network at ip.
func connectNetworks(ctx context.Context, rt ports.Runtime, rel, name string, spec planning.ProxySpec, ip string) error {
	for _, n := range sortedNetworks(spec)[1:] {
		if err := rt.ConnectNetwork(ctx, name, release.RuntimeName(rel, n), spec.Networks[n], ""); err != nil {
			return err
		}
	}
	return rt.ConnectNetwork(ctx, name, edge.Network, nil, ip)
}

// Remove deletes the proxy container c had; with dropConfig the release's proxy files go too.
func (p *Proxies) Remove(ctx context.Context, rt ports.Runtime, rel string, c planning.Change, dropConfig bool) error {
	if err := p.RemoveContainer(ctx, rt, rel, c.Applied.RuntimeName); err != nil {
		return err
	}
	if !dropConfig {
		return nil
	}
	if err := edge.Release(ctx, p.files.Gateway, rel); err != nil { // the release's last proxy went
		return err
	}
	return p.files.Releases.RemoveProxyConfig(rel)
}

// RemoveContainer deletes a release proxy container and its instance directory.
func (p *Proxies) RemoveContainer(ctx context.Context, rt ports.Runtime, rel, name string) error {
	if err := ports.RemoveWorkload(ctx, rt, name); err != nil {
		return err
	}
	return p.files.Releases.RemoveProxyInstance(rel, instance(rel, name))
}

// GatewayRoutesTo reports whether the gateway sends traffic to proxy container o (to its
// edge address): then an interrupted proxy replace switched over to it.
func (p *Proxies) GatewayRoutesTo(o ports.Object) bool {
	ip := o.Labels[edge.LabelIP]
	if ip == "" {
		return false
	}
	eps, _ := p.platform.Proxies.Endpoints(p.files.Gateway.Dir())
	for _, ep := range eps {
		if strings.HasPrefix(ep, ip+":") {
			return true
		}
	}
	return false
}

// RoutedTo reports whether the release proxy routes workload name to container next: then an
// interrupted replace switched over and next is the one to keep.
func (p *Proxies) RoutedTo(ctx context.Context, rt ports.Runtime, rel, name, next string) bool {
	st, err := rt.GetWorkload(ctx, next)
	if err != nil {
		return false
	}
	rev, err := strconv.Atoi(st.Labels[ports.LabelRevision])
	if err != nil {
		return false
	}
	eps, _ := p.platform.Proxies.Endpoints(p.files.Releases.ProxyDir(rel))
	for _, ep := range eps {
		if strings.HasPrefix(ep, planning.BackendAlias(name, rev)+":") {
			return true
		}
	}
	return false
}

// Request is the deployment a release proxy is created for.
type Request struct {
	Release  string
	Revision int
	// User is the user:group the proxy runs as (karga-agent's own).
	User string
	// Plan is the deployment's plan: which container each workload runs as.
	Plan planning.Plan
}

// Proxies runs the release proxies of a state home (ADR-0010): their configuration, containers,
// edge addresses and what they route to. karga-agent makes one per home; nothing in it changes.
type Proxies struct {
	platform *platform.Platform
	files    ports.Files
}

// New returns the release proxies of platform, keeping their files in files.
func New(platform *platform.Platform, files ports.Files) *Proxies {
	return &Proxies{platform: platform, files: files}
}
