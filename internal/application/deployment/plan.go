package deployment

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-server/internal/domain/planning"
	"github.com/hasankaradmir/karga-server/internal/domain/release"
)

// Digest is "hmac-sha256:<hex>" of data under the digest key, or "sha256:<hex>" without one (tests;
// karga-server always sets the key from $KARGA_HOME/state.key before it plans).
func (e *Env) Digest(data []byte) string {
	if len(e.key) > 0 {
		m := hmac.New(sha256.New, e.key)
		m.Write(data)
		return "hmac-sha256:" + hex.EncodeToString(m.Sum(nil))
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Diff compares the desired manifest with what is applied (planning.Make) and refuses what this host
// cannot run. strategy overrides the workloads' updateStrategy when not empty.
func (e *Env) Diff(releaseName string, desired []resource.Resource, applied []release.AppliedResource, strategy resource.Strategy, anon planning.Anonymous) (planning.Plan, error) {
	if strategy != "" && strategy != resource.StrategyRecreate && strategy != resource.StrategyReplace {
		return planning.Plan{}, fmt.Errorf("unknown strategy %q (want recreate or replace)", strategy)
	}
	svcs := servicesOf(desired)
	in := planning.Input{Release: releaseName, Desired: desired, Applied: applied, Strategy: strategy, Anonymous: anon, Digest: e.Digest}
	if len(svcs.svc) > 0 {
		spec := e.proxySpecFor(svcs)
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
func (e *Env) unsupported(ordered []resource.Resource, svcs services) []string {
	var errs []string
	if !e.host.Supported() && len(svcs.svc) > 0 {
		errs = append(errs, fmt.Sprintf("services %s need karga's gateway and release proxy (Linux with a local, rootful Docker)", strings.Join(svcs.names(), ", ")))
	}
	for _, r := range ordered {
		w, ok := r.Spec.(*resource.WorkloadSpec)
		if !ok {
			continue
		}
		if why := e.probeReachable(w); why != "" {
			errs = append(errs, fmt.Sprintf("workload %q: %s", r.Metadata.Name, why))
		}
	}
	return errs
}
