package planning

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/domain/release"
)

// Digest is the keyed digest of data: "hmac-sha256:<hex>" under the state key.
type Digest func(data []byte) string

// Redacted returns r with secret values replaced by their digests, for storage and display: only a
// keyed digest of a secret value is kept.
func Redacted(r resource.Resource, digest Digest) resource.Resource {
	s, ok := r.Spec.(*resource.SecretSpec)
	if !ok {
		return r
	}
	masked := &resource.SecretSpec{Values: map[string]string{}}
	for k, v := range s.Values {
		masked.Values[k] = digest([]byte(v))
	}
	r.Spec = masked
	return r
}

// Specs returns the canonical redacted JSON and digest of every resource. A workload's digest also
// covers the Config and Secret resources it mounts or reads variables from, and a Service's the
// Secrets it serves TLS with, so changing their content applies them again.
func Specs(rs []resource.Resource, digest Digest) (map[Key]release.AppliedResource, error) {
	out := map[Key]release.AppliedResource{}
	for p := range 3 { // Configs and Secrets first: the others fold their digests in
		for _, r := range rs {
			if specPass(r) != p {
				continue
			}
			js, err := json.Marshal(withoutStrategy(Redacted(r, digest)))
			if err != nil {
				return nil, err
			}
			out[KeyOf(r)] = release.AppliedResource{Kind: r.Kind, Name: r.Metadata.Name, Spec: js, Digest: digestOf(r, js, out)}
		}
	}
	return out, nil
}

// specPass is the pass Specs digests r in: Configs, Secrets and volumes first, then Services, then
// workloads.
func specPass(r resource.Resource) int {
	switch r.Spec.(type) {
	case *resource.ServiceSpec:
		return 1
	case *resource.WorkloadSpec:
		return 2
	}
	return 0
}

// digestOf is the digest of r's canonical JSON js, with the digests (in out) of the Configs and
// Secrets a workload uses or a Service serves TLS with.
func digestOf(r resource.Resource, js []byte, out map[Key]release.AppliedResource) string {
	h := sha256.New()
	h.Write(js)
	switch s := r.Spec.(type) {
	case *resource.WorkloadSpec:
		writeWorkloadDeps(h, s, out)
	case *resource.ServiceSpec:
		for _, name := range s.TLSSecrets() {
			_, _ = fmt.Fprintf(h, "\ntls/%s=%s", name, out[Key{resource.KindSecret, name}].Digest) // a new certificate updates the gateway
		}
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// writeWorkloadDeps writes to h the digests of the Configs and Secrets workload w mounts or reads
// variables from.
func writeWorkloadDeps(h hash.Hash, w *resource.WorkloadSpec, out map[Key]release.AppliedResource) {
	for _, m := range w.Mounts {
		kind, name := m.Target()
		if kind != resource.KindVolume {
			_, _ = fmt.Fprintf(h, "\n%s/%s=%s", kind, name, out[Key{kind, name}].Digest) // hash writes never fail
		}
	}
	// The container's environment holds the values: a new value needs a new container.
	for _, e := range w.EnvironmentFrom {
		_, _ = fmt.Fprintf(h, "\nenv/%s=%s", e.Secret, out[Key{resource.KindSecret, e.Secret}].Digest)
	}
}

// ChangeFor is what becomes of desired resource r (want: its spec and digest) given what is applied
// of it (have; nil: nothing); why says a change that is not supported.
func ChangeFor(releaseName string, r resource.Resource, want release.AppliedResource, have *release.AppliedResource, strategy resource.Strategy, anon Anonymous) (c Change, why string) {
	k := KeyOf(r)
	c = Change{Summary: Summary{Kind: k.Kind, Name: k.Name}, Resource: &r, Spec: want.Spec, Digest: want.Digest, RuntimeName: release.RuntimeName(releaseName, k.Name)}
	if k.Kind == resource.KindService {
		c.RuntimeName = ProxyBase(releaseName) // a Service has no container; the release proxy serves it
	}
	switch {
	case have == nil:
		c.Action = ActionCreate
	case have.Digest == want.Digest:
		c.Action = ActionUnchanged
	default:
		c.Action, c.Applied = ActionUpdate, have
		c.Fields = fieldChanges(k.Kind, have.Spec, want.Spec)
		if w, isWorkload := r.Spec.(*resource.WorkloadSpec); isWorkload {
			c.Strategy, c.StrategyReason = StrategyFor(w, anon[k.Name], strategy)
		}
		if len(c.Fields) == 0 {
			c.Fields = []FieldChange{{Path: "(mounted Config/Secret content or previous failure)"}}
		}
		if k.Kind == resource.KindNetwork || k.Kind == resource.KindVolume {
			why = fmt.Sprintf("changing %s %q is not supported (uninstall the release or rename the resource)", k.Kind, k.Name)
		}
	}
	if k.Kind == resource.KindWorkload {
		// The container's name ends with its digest: an unchanged workload keeps the one it runs as.
		c.RuntimeName = release.WorkloadName(releaseName, k.Name, want.Digest)
		if c.Action == ActionUnchanged {
			c.RuntimeName = have.RuntimeName
		}
	}
	return c, why
}

// Input is what a plan is made from.
type Input struct {
	Release string
	Desired []resource.Resource
	Applied []release.AppliedResource
	// Strategy overrides the workloads' updateStrategy when not empty.
	Strategy  resource.Strategy
	Anonymous Anonymous
	Digest    Digest
	// Proxy is the release proxy the release's Services need (nil: it has none).
	Proxy *ProxySpec
}

// Make compares the desired manifest with what is applied, in dependency order: the changes, then
// the release proxy, then what is applied and no longer desired. why lists the changes karga does
// not make: changing a Network or Volume would mean recreating it, which breaks attached workloads
// or destroys data.
func Make(in Input) (p Plan, why []string, err error) {
	specs, err := Specs(in.Desired, in.Digest)
	if err != nil {
		return Plan{}, nil, err
	}
	current := map[Key]release.AppliedResource{}
	for _, a := range in.Applied {
		current[Key{a.Kind, a.Name}] = a
	}
	ordered, err := Order(in.Desired)
	if err != nil {
		return Plan{}, nil, err
	}
	for _, r := range ordered {
		k := KeyOf(r)
		var have *release.AppliedResource
		if a, ok := current[k]; ok {
			have = &a
		}
		c, no := ChangeFor(in.Release, r, specs[k], have, in.Strategy, in.Anonymous)
		if no != "" {
			why = append(why, no)
		}
		p.Changes = append(p.Changes, c)
		delete(current, k)
	}
	if in.Proxy != nil {
		c, err := ProxyChange(in.Release, *in.Proxy, current)
		if err != nil {
			return Plan{}, nil, err
		}
		p.Changes = append(p.Changes, c)
		delete(current, Key{KindProxy, ProxyResource})
	}
	p.Changes = append(p.Changes, Deletions(current)...)
	return p, why, nil
}
