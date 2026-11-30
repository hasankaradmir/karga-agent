package deployment

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-server/internal/domain/planning"
	homedir "github.com/hasankaradmir/karga-server/internal/home"
)

// ProxyAdminDir is the directory holding the admin socket of proxy container name: its instance
// directory below ProxyDir.
func ProxyAdminDir(home, release, name string) string {
	return filepath.Join(ProxyDir(home, release), proxyInstance(release, name))
}

// proxyInstance is the instance (WriteInstance) of proxy container name: its digest suffix.
func proxyInstance(release, name string) string {
	return strings.TrimPrefix(name, planning.ProxyBase(release)+"-")
}

// ProxyDir holds a release proxy's configuration and admin socket. It outlives revisions.
func ProxyDir(home, release string) string {
	return homedir.Layout(home).Proxies(release)
}

// proxyCluster names the cluster of one service port.
func proxyCluster(service string, port int) string { return fmt.Sprintf("%s-p%d", service, port) }

// services is a release's Services and the workloads they send traffic to.
type services struct {
	svc map[string]*resource.ServiceSpec
	wl  map[string]*resource.WorkloadSpec // only workloads some service targets
}

// servicesOf collects the Services of rs. Every workload a Service targets is behind the release
// proxy: it answers to its backend alias only.
func servicesOf(rs []resource.Resource) services {
	all := map[string]*resource.WorkloadSpec{}
	out := services{svc: map[string]*resource.ServiceSpec{}, wl: map[string]*resource.WorkloadSpec{}}
	for _, r := range rs {
		switch s := r.Spec.(type) {
		case *resource.WorkloadSpec:
			all[r.Metadata.Name] = s
		case *resource.ServiceSpec:
			out.svc[r.Metadata.Name] = s
		}
	}
	for _, s := range out.svc {
		if w := all[s.Workload]; w != nil {
			out.wl[s.Workload] = w
		}
	}
	return out
}

func (s services) names() []string { return slices.Sorted(maps.Keys(s.svc)) }

// targeting returns the services that send traffic to workload.
func (s services) targeting(workload string) []string {
	var out []string
	for _, n := range s.names() {
		if s.svc[n].Workload == workload {
			out = append(out, n)
		}
	}
	return out
}

// target returns the container port service port p goes to.
func (s services) target(svc string, p resource.ServicePort) (int, bool) {
	w := s.wl[s.svc[svc].Workload]
	if w == nil {
		return 0, false
	}
	wp, ok := w.TargetPort(p.TargetPort)
	return wp.ContainerPort, ok
}

// published returns, per service, the ports exposed on the gateway.
func (s services) published() map[string][]int {
	out := map[string][]int{}
	for _, n := range s.names() {
		for _, e := range s.svc[n].Expose {
			if p, ok := s.svc[n].PortNamed(e.Port); ok && !slices.Contains(out[n], p.Port) {
				out[n] = append(out[n], p.Port)
			}
		}
		slices.Sort(out[n])
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (e *Env) proxySpecFor(s services) planning.ProxySpec {
	spec := planning.ProxySpec{Image: e.host.Proxies.Container().Image, Limits: e.host.Proxies.Container().Source, Networks: map[string][]string{}}
	for _, n := range s.names() {
		if w := s.wl[s.svc[n].Workload]; w != nil {
			for _, net := range w.Networks {
				spec.Networks[net] = append(spec.Networks[net], n)
			}
		}
	}
	return spec
}
