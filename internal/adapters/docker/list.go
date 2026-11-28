package docker

import (
	"context"
	"strings"

	"github.com/moby/moby/client"

	"github.com/hasankaradmir/karga-server/internal/ports"
)

func managedFilter(release string) client.Filters {
	return client.Filters{}.
		Add("label", ports.LabelManaged+"=true").
		Add("label", ports.LabelRelease+"="+release)
}

// ListManaged implements ports.Runtime.
func (r *Runtime) ListManaged(ctx context.Context, release string) ([]ports.Object, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	var out []ports.Object
	cs, err := r.c.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: managedFilter(release)})
	if err != nil {
		return nil, wrap(err, "list workloads")
	}
	for _, c := range cs.Items {
		if len(c.Names) > 0 && ports.OfHome(r.home, c.Labels) {
			out = append(out, ports.Object{Kind: ports.ObjectWorkload, Name: strings.TrimPrefix(c.Names[0], "/"), Labels: c.Labels})
		}
	}
	ns, err := r.c.NetworkList(ctx, client.NetworkListOptions{Filters: managedFilter(release)})
	if err != nil {
		return nil, wrap(err, "list networks")
	}
	for _, n := range ns.Items {
		if ports.OfHome(r.home, n.Labels) {
			out = append(out, ports.Object{Kind: ports.ObjectNetwork, Name: n.Name, Labels: n.Labels})
		}
	}
	vs, err := r.c.VolumeList(ctx, client.VolumeListOptions{Filters: managedFilter(release)})
	if err != nil {
		return nil, wrap(err, "list volumes")
	}
	for _, v := range vs.Items {
		if ports.OfHome(r.home, v.Labels) {
			out = append(out, ports.Object{Kind: ports.ObjectVolume, Name: v.Name, Labels: v.Labels})
		}
	}
	return out, nil
}

// ListLabeled implements ports.Runtime.
func (r *Runtime) ListLabeled(ctx context.Context, key string) ([]ports.Object, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	cs, err := r.c.ContainerList(ctx, client.ContainerListOptions{All: true,
		Filters: client.Filters{}.Add("label", ports.LabelManaged+"=true").Add("label", key)})
	if err != nil {
		return nil, wrap(err, "list workloads")
	}
	var out []ports.Object
	for _, c := range cs.Items {
		if len(c.Names) > 0 {
			out = append(out, ports.Object{Kind: ports.ObjectWorkload, Name: strings.TrimPrefix(c.Names[0], "/"), Labels: c.Labels})
		}
	}
	return out, nil
}

// PublishedPorts implements ports.Runtime.
func (r *Runtime) PublishedPorts(ctx context.Context) ([]ports.PublishedPort, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	cs, err := r.c.ContainerList(ctx, client.ContainerListOptions{})
	if err != nil {
		return nil, wrap(err, "list containers")
	}
	var out []ports.PublishedPort
	for _, c := range cs.Items {
		name := ""
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		for _, p := range c.Ports {
			if p.PublicPort == 0 {
				continue
			}
			ip := ""
			if p.IP.IsValid() {
				ip = p.IP.String()
			}
			out = append(out, ports.PublishedPort{
				HostIP: ip, Port: int(p.PublicPort), Protocol: p.Type,
				Release: c.Labels[ports.LabelRelease], Workload: name,
			})
		}
	}
	return out, nil
}
