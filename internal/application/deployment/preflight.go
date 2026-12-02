package deployment

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// Preflight finds problems before anything is created: runtime support, missing capabilities and
// exposures the gateway cannot serve (unknown listeners, or ones other releases or host processes
// hold). What the same release already holds is allowed (an upgrade keeps it).
// allowedCaps are the capabilities, besides resource.DefaultCaps, the host administrator allows
// packages to add.
// Problems that do not stop the deployment are returned as warnings.
func (e *Env) Preflight(ctx context.Context, rt ports.Runtime, info ports.RuntimeInfo, release string, supported []string, rs []resource.Resource) (warnings []string, err error) {
	var errs []error
	if !slices.Contains(supported, info.Name) {
		errs = append(errs, fmt.Errorf("package does not support runtime %q (runtime.supported: %v)", info.Name, supported))
	}
	for _, r := range rs {
		for _, n := range specNeeds(r) {
			if !info.Has(n.capability) {
				errs = append(errs, fmt.Errorf("%s %q: %s is not supported by %s %s", r.Kind, r.Metadata.Name, n.what, info.Name, info.Version))
			}
		}
		errs = append(errs, e.disallowedCaps(r)...)
	}

	if e.platform.Supported() {
		var gwErr error
		warnings, gwErr = e.gateway(rt).Check(ctx, release, rs)
		errs = append(errs, gwErr)
	}
	return warnings, errors.Join(errs...)
}

// capNeed is a runtime capability a resource needs, and what of it needs it.
type capNeed struct{ capability, what string }

// specNeeds are the runtime capabilities r needs, in the order they are checked.
func specNeeds(r resource.Resource) []capNeed {
	switch s := r.Spec.(type) {
	case *resource.NetworkSpec:
		return []capNeed{{ports.CapNetworkDriver(s.Driver), "network driver " + s.Driver}}
	case *resource.VolumeSpec:
		return []capNeed{{ports.CapVolumeDriver(s.Driver), "volume driver " + s.Driver}}
	case *resource.WorkloadSpec:
		var needs []capNeed
		if s.Resources != nil && s.Resources.Memory != "" {
			needs = append(needs, capNeed{ports.CapResourcesMemory, "a memory limit"})
		}
		if s.Resources != nil && s.Resources.CPU != "" {
			needs = append(needs, capNeed{ports.CapResourcesCPU, "a cpu limit"})
		}
		if s.HealthCheck != nil && s.HealthCheck.Type == resource.HealthExec {
			needs = append(needs, capNeed{ports.CapHealthcheckExec, "an exec healthcheck"})
		}
		return needs
	}
	return nil
}

// disallowedCaps refuses the Linux capabilities workload r adds that the host administrator does
// not allow.
func (e *Env) disallowedCaps(r resource.Resource) []error {
	s, ok := r.Spec.(*resource.WorkloadSpec)
	if !ok || s.Security == nil {
		return nil
	}
	var errs []error
	for _, c := range s.Security.CapAdd {
		if !capAllowed(c, e.allowedCaps) {
			errs = append(errs, fmt.Errorf("%s %q: capability %s is not allowed: it gives the container power over the host. "+
				"The host administrator can allow it with karga-agent --allow-capabilities %s", r.Kind, r.Metadata.Name, c, capName(c)))
		}
	}
	return errs
}

// capName is a capability name without the optional CAP_ prefix, in upper case.
func capName(c string) string { return strings.TrimPrefix(strings.ToUpper(c), "CAP_") }

func capAllowed(c string, allowed []string) bool {
	c = capName(c)
	if slices.Contains(resource.DefaultCaps(), c) {
		return true
	}
	for _, a := range allowed {
		if a = capName(a); a == c || a == "ALL" {
			return true
		}
	}
	return false
}
