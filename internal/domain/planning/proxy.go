package planning

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-server/internal/domain/release"
)

// KindProxy is the derived resource for a release's Envoy proxy (ADR-0011). It is not written in
// packages: karga adds it to the plan when the release has Services.
const KindProxy = "Proxy"

// ProxyResource is the name of the release proxy in the plan and the applied state.
const ProxyResource = "proxy"

// ProxyBase is what a release proxy's container name starts with; a Service, which has no
// container of its own, records it as its runtime name.
func ProxyBase(rel string) string {
	return rel + "-" + resource.ReservedPrefix + "proxy"
}

// ProxyName is the container name of a release proxy of spec digest: like a workload's (D34), it
// ends with 8 hex of the digest, so a new proxy can start next to the one it replaces.
func ProxyName(rel, digest string) string {
	return release.WorkloadName(rel, resource.ReservedPrefix+"proxy", digest)
}

// BackendAlias is the network alias a workload container of a revision answers to; only the release
// proxy uses it. Workloads get no alias of their own name.
func BackendAlias(workload string, revision int) string {
	return fmt.Sprintf("%s%s-r%d", resource.ReservedPrefix, workload, revision)
}

// ProxySpec is the desired proxy container: what forces a recreate or a network reconnect when it
// changes. Listeners, backends and routes are not part of it; they only rewrite the proxy's files.
type ProxySpec struct {
	Image  string `json:"image"`
	Limits string `json:"limits"`
	// Networks maps each network to the service names the proxy answers to on it.
	Networks map[string][]string `json:"networks"`
}

// ProxyApplied is the applied state of the release proxy of spec: its digest names its container.
func ProxyApplied(releaseName string, spec ProxySpec) (release.AppliedResource, error) {
	js, err := json.Marshal(spec)
	if err != nil {
		return release.AppliedResource{}, err
	}
	sum := sha256.Sum256(js)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	return release.AppliedResource{Kind: KindProxy, Name: ProxyResource, RuntimeName: ProxyName(releaseName, digest),
		Spec: js, Digest: digest}, nil
}

// Proxy strategies: a new proxy starts next to the old one and takes over (replace), or, when the
// new name is the old one's, the old one goes first (recreate).
const (
	ProxyReplace  = "replace"
	ProxyRecreate = "recreate"
)

// ProxyChange plans the release proxy. Docker cannot change a running container's image, ports
// or aliases, so a changed proxy is a new container: it starts next to the old one, the gateway
// switches to it, and the old one drains and goes.
func ProxyChange(releaseName string, spec ProxySpec, current map[Key]release.AppliedResource) (Change, error) {
	want, err := ProxyApplied(releaseName, spec)
	if err != nil {
		return Change{}, err
	}
	c := Change{Kind: KindProxy, Name: ProxyResource, Spec: want.Spec, Digest: want.Digest, RuntimeName: want.RuntimeName, Proxy: &spec}
	have, exists := current[Key{KindProxy, ProxyResource}]
	switch {
	case !exists:
		c.Action = ActionCreate
	case have.Digest == want.Digest:
		c.Action, c.RuntimeName = ActionUnchanged, have.RuntimeName
	default:
		c.Action, c.Applied = ActionUpdate, &have
		c.Fields = fieldChanges(KindProxy, have.Spec, want.Spec)
		c.Strategy = ProxyReplace
		if c.RuntimeName == have.RuntimeName {
			// shortcut: 8 hex can collide (1 in 4 billion per change); the old proxy then goes first.
			c.Strategy, c.StrategyReason = ProxyRecreate, "the new proxy's name is the old one's: brief interruption"
		}
	}
	return c, nil
}
