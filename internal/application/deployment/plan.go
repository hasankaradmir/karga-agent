package deployment

import (
	"fmt"
	"strings"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/application/releaseproxy"
	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
)

// Digest is the keyed digest of data (Secrets.Digest).
func (e *Env) Digest(data []byte) string { return e.secrets.Digest(data) }

// Diff compares the desired manifest with what is applied (planning.Make) and refuses what this host
// cannot run. strategy overrides the workloads' updateStrategy when not empty.
func (e *Env) Diff(releaseName string, desired []resource.Resource, applied []release.AppliedResource, strategy resource.Strategy, anon planning.Anonymous) (planning.Plan, error) {
	if strategy != "" && strategy != resource.StrategyRecreate && strategy != resource.StrategyReplace {
		return planning.Plan{}, fmt.Errorf("unknown strategy %q (want recreate or replace)", strategy)
	}
	svcs := releaseproxy.ServicesOf(desired)
	in := planning.Input{Release: releaseName, Desired: desired, Applied: applied, Strategy: strategy, Anonymous: anon, Digest: e.Digest}
	if !svcs.Empty() {
		spec := e.proxies.Spec(svcs)
		in.Proxy = &spec
	}
	plan, why, err := planning.Make(in)
	if err != nil {
		return planning.Plan{}, err
	}
	ordered, _ := planning.Order(desired) // Make ordered it already
	if errs := append(e.unsupported(ordered, svcs), why...); len(errs) > 0 {
		return plan, fmt.Errorf("release %s: %s", releaseName, strings.Join(errs, "; "))
	}
	return plan, nil
}

// unsupported lists what this host cannot run of a release: Services without the gateway, and
// workloads whose probes the host cannot reach.
func (e *Env) unsupported(ordered []resource.Resource, svcs releaseproxy.Services) []string {
	var errs []string
	if !e.platform.Supported() && !svcs.Empty() {
		errs = append(errs, fmt.Sprintf("services %s need karga's gateway and release proxy (Linux with a local, rootful Docker)", strings.Join(svcs.Names(), ", ")))
	}
	for _, r := range ordered {
		w, ok := r.Spec.(*resource.WorkloadSpec)
		if !ok {
			continue
		}
		if why := e.ready.Unreachable(w); why != "" {
			errs = append(errs, fmt.Sprintf("workload %q: %s", r.Metadata.Name, why))
		}
	}
	return errs
}
