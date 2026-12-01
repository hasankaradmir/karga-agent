package fakeruntime

import (
	"context"
	"fmt"
	"net/netip"
	"strings"

	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// EnsureImage implements ports.Runtime. Images under "missing/" or "karga.invalid/" cannot be pulled.
func (r *Runtime) EnsureImage(ctx context.Context, ref, policy string, _ func(current, total int64)) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.call("EnsureImage", ref); err != nil {
		return err
	}
	if policy == "if-not-present" && r.Images[ref] {
		return nil
	}
	if r.hangPulls && policy != "never" {
		r.mu.Unlock()
		<-ctx.Done()
		r.mu.Lock()
		return fmt.Errorf("pull %s: %w", ref, ctx.Err())
	}
	if policy == "never" {
		if r.Images[ref] {
			return nil
		}
		return fmt.Errorf("image %s is not present and pullPolicy is never: %w", ref, ports.ErrImageNotFound)
	}
	if strings.HasPrefix(ref, "missing/") || strings.HasPrefix(ref, "karga.invalid/") {
		return fmt.Errorf("pull %s: %w", ref, ports.ErrImageNotFound)
	}
	r.Calls = append(r.Calls, "Pull:"+ref)
	r.Images[ref] = true
	return nil
}

// RemoveImage implements ports.Runtime: an image a workload uses is ErrConflict.
func (r *Runtime) RemoveImage(_ context.Context, ref string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.call("RemoveImage", ref); err != nil {
		return err
	}
	for n, w := range r.Workloads {
		if w.Request.Image == ref {
			return fmt.Errorf("image %s is used by %s: %w", ref, n, ports.ErrConflict)
		}
	}
	delete(r.Images, ref)
	return nil
}

// CreateNetwork implements ports.Runtime.
func (r *Runtime) CreateNetwork(_ context.Context, req ports.NetworkRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.call("CreateNetwork", req.Name); err != nil {
		return err
	}
	if _, ok := r.Networks[req.Name]; ok {
		return fmt.Errorf("network %s: %w", req.Name, ports.ErrConflict)
	}
	if p, err := netip.ParsePrefix(req.Subnet); err == nil {
		for _, n := range r.Networks {
			if q, err := netip.ParsePrefix(n.Subnet); err == nil && q.Overlaps(p) {
				return fmt.Errorf("network %s: %s: %w", req.Name, req.Subnet, ports.ErrSubnetTaken)
			}
		}
	}
	req.Labels = ports.WithHome(r.Home, req.Labels)
	r.Networks[req.Name] = req
	return nil
}

// DeleteNetwork implements ports.Runtime.
// NetworkSubnets implements ports.Runtime: the subnets the networks were created with.
func (r *Runtime) NetworkSubnets(_ context.Context) ([]netip.Prefix, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.call("NetworkSubnets", ""); err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for _, n := range r.Networks {
		if p, err := netip.ParsePrefix(n.Subnet); err == nil {
			out = append(out, p)
		}
	}
	return out, nil
}

func (r *Runtime) DeleteNetwork(_ context.Context, name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.call("DeleteNetwork", name); err != nil {
		return err
	}
	delete(r.Networks, name)
	return nil
}

// CreateVolume implements ports.Runtime.
func (r *Runtime) CreateVolume(_ context.Context, req ports.VolumeRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.call("CreateVolume", req.Name); err != nil {
		return err
	}
	if _, ok := r.Volumes[req.Name]; ok {
		return fmt.Errorf("volume %s: %w", req.Name, ports.ErrConflict)
	}
	req.Labels = ports.WithHome(r.Home, req.Labels)
	r.Volumes[req.Name] = req
	return nil
}

// DeleteVolume implements ports.Runtime.
func (r *Runtime) DeleteVolume(_ context.Context, name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.call("DeleteVolume", name); err != nil {
		return err
	}
	// Docker refuses to remove a volume a container (running or not) mounts.
	for wn, w := range r.Workloads {
		for _, m := range w.Request.Mounts {
			if m.Type == ports.MountVolume && m.Source == name {
				return fmt.Errorf("volume %s is in use by %s: %w", name, wn, ports.ErrConflict)
			}
		}
	}
	delete(r.Volumes, name)
	delete(r.VolumeFiles, name)
	return nil
}
