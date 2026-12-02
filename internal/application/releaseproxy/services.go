package releaseproxy

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
)

// AdminDir is the directory holding the admin socket of proxy container name of release
// releaseName: its instance directory below the release's proxy directory.
func (p *Proxies) AdminDir(releaseName, name string) string {
	return filepath.Join(p.files.Releases.ProxyDir(releaseName), instance(releaseName, name))
}

// instance is the instance (WriteInstance) of proxy container name: its digest suffix.
func instance(release, name string) string {
	return strings.TrimPrefix(name, planning.ProxyBase(release)+"-")
}

// cluster names the cluster of one service port.
func cluster(service string, port int) string { return fmt.Sprintf("%s-p%d", service, port) }

// Services are a release's Services and the workloads they send traffic to.
type Services struct {
	svc map[string]*resource.ServiceSpec
	wl  map[string]*resource.WorkloadSpec // only workloads some service targets
}

// ServicesOf collects the Services of rs. Every workload a Service targets is behind the release
// proxy: it answers to its backend alias only.
func ServicesOf(rs []resource.Resource) Services {
	all := map[string]*resource.WorkloadSpec{}
	out := Services{svc: map[string]*resource.ServiceSpec{}, wl: map[string]*resource.WorkloadSpec{}}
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

// Names are the Services, sorted.
func (s Services) Names() []string { return slices.Sorted(maps.Keys(s.svc)) }

// Empty reports whether the release has no Service: then it needs no release proxy.
func (s Services) Empty() bool { return len(s.svc) == 0 }

// Service is the Service of that name (nil if none).
func (s Services) Service(name string) *resource.ServiceSpec { return s.svc[name] }

// Behind reports whether a Service sends traffic to workload: then it is behind the release proxy.
func (s Services) Behind(workload string) bool { return s.wl[workload] != nil }

// Targeting returns the services that send traffic to workload.
func (s Services) Targeting(workload string) []string {
	var out []string
	for _, n := range s.Names() {
		if s.svc[n].Workload == workload {
			out = append(out, n)
		}
	}
	return out
}

// Target returns the container port service port p goes to.
func (s Services) Target(svc string, p resource.ServicePort) (int, bool) {
	w := s.wl[s.svc[svc].Workload]
	if w == nil {
		return 0, false
	}
	wp, ok := w.TargetPort(p.TargetPort)
	return wp.ContainerPort, ok
}

// Published returns, per service, the ports exposed on the gateway.
func (s Services) Published() map[string][]int {
	out := map[string][]int{}
	for _, n := range s.Names() {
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

// Spec is the release proxy the Services s need: its image, limits and the networks it joins with
// the Services' names.
func (p *Proxies) Spec(s Services) planning.ProxySpec {
	spec := planning.ProxySpec{Image: p.platform.Proxies.Container().Image, Limits: p.platform.Proxies.Container().Source, Networks: map[string][]string{}}
	for _, n := range s.Names() {
		if w := s.wl[s.svc[n].Workload]; w != nil {
			for _, net := range w.Networks {
				spec.Networks[net] = append(spec.Networks[net], n)
			}
		}
	}
	return spec
}
