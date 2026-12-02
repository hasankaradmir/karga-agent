package deployment

import (
	"strings"
	"testing"
	"time"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/adapters/envoy"
	"github.com/hasankaradmir/karga-agent/internal/adapters/homefs"
	"github.com/hasankaradmir/karga-agent/internal/adapters/netprobe"
	"github.com/hasankaradmir/karga-agent/internal/application/platform"
	"github.com/hasankaradmir/karga-agent/internal/domain/gateway"
	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// testPlatform is where the tests deploy: fake proxies and the host's network.
var testPlatform = &platform.Platform{Proxies: envoy.Offline{}, Probe: netprobe.Prober{}}

// testEnv deploys on testPlatform with a short poll interval, for tests that need no state home.
var testEnv = envAt("")

// envAt deploys on testPlatform with home as the state home, allowing caps.
func envAt(home string, caps ...string) *Env {
	var files ports.Files
	if home != "" {
		files = homefs.Files(home)
	}
	return NewEnv(testPlatform, EnvConfig{Files: files, AllowedCaps: caps, PollInterval: time.Millisecond})
}

// withProxySupport pretends to run on Linux (or not) for the duration of a test.
func withProxySupport(t *testing.T, on bool) {
	t.Helper()
	old := testPlatform.Supported()
	set := func(on bool) {
		var caps []string
		if on {
			caps = []string{ports.CapGateway}
		}
		testPlatform.UseRuntime(ports.RuntimeInfo{Capabilities: caps})
	}
	set(on)
	t.Cleanup(func() { set(old) })
}

// withProxies controls the proxies with px for the duration of a test.
func withProxies(t *testing.T, px ports.ProxyControl) {
	t.Helper()
	old := testPlatform.Proxies
	testPlatform.Proxies = px
	t.Cleanup(func() { testPlatform.Proxies = old })
}

// replaceManifest is manifest() with a replaceable workload and Service redis on port.
func replaceManifest(port int) []resource.Resource {
	rs := manifest(port)
	w := rs[0].Spec.(*resource.WorkloadSpec)
	w.UpdateStrategy = &resource.UpdateStrategy{Type: resource.StrategyReplace, DrainTimeout: "2s"}
	w.Mounts[0].ReadOnly = true
	return append(rs, serviceRes("redis", "redis", port, "redis"))
}

// withWorkload adds a replaceable workload on network net listening on port, and a Service of the
// same name on that port.
func withWorkload(rs []resource.Resource, name string, port int) []resource.Resource {
	return append(rs, resource.Resource{Kind: resource.KindWorkload, Metadata: resource.Metadata{Name: name}, Spec: &resource.WorkloadSpec{
		Image: "app:1", PullPolicy: "if-not-present", RestartPolicy: "always", Networks: []string{"net"},
		Ports:          []resource.Port{{Name: "http", ContainerPort: port, Protocol: "tcp"}},
		HealthCheck:    &resource.HealthCheck{Type: "exec", Command: []string{"true"}},
		UpdateStrategy: &resource.UpdateStrategy{Type: resource.StrategyReplace},
	}}, serviceRes(name, name, port, "http"))
}

// serviceRes is a Service named name for workload with one port "p" going to target.
func serviceRes(name, workload string, port int, target string, expose ...resource.Exposure) resource.Resource {
	return resource.Resource{Kind: resource.KindService, Metadata: resource.Metadata{Name: name}, Spec: &resource.ServiceSpec{
		Workload: workload, Ports: []resource.ServicePort{{Name: "p", Port: port, TargetPort: target}}, Expose: expose}}
}

func changeOf(t *testing.T, p planning.Plan, kind resource.Kind, name string) planning.Change {
	t.Helper()
	for _, c := range p.Changes {
		if c.Kind == kind && (name == "" || c.Name == name) {
			return c
		}
	}
	return planning.Change{}
}

// appliedWithProxy is the applied state after installing rs, proxy rows included.
func appliedWithProxy(t *testing.T, rs []resource.Resource) []release.AppliedResource {
	t.Helper()
	p, err := testEnv.Diff("cache", rs, nil, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	var out []release.AppliedResource
	for _, c := range p.Changes {
		out = append(out, release.AppliedResource{Kind: c.Kind, Name: c.Name, RuntimeName: c.RuntimeName, Spec: c.Spec, Digest: c.Digest})
	}
	return out
}

func TestProxyPlan(t *testing.T) {
	withProxySupport(t, true)

	// Fresh install: one release proxy answering for the service.
	p, err := testEnv.Diff("cache", replaceManifest(6379), nil, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	px := changeOf(t, p, planning.KindProxy, "")
	if px.Action != planning.ActionCreate || px.Name != planning.ProxyResource || px.RuntimeName != planning.ProxyName("cache", px.Digest) || !strings.HasPrefix(px.RuntimeName, "cache-karga-proxy-") ||
		strings.Join(px.Proxy.Networks["net"], ",") != "redis" {
		t.Fatalf("proxy create: %+v %+v", px, px.Proxy)
	}

	// A workload no service targeted already has its backend alias: a Service added later leaves it.
	plain := appliedFrom(t, replaceManifest(6379)[:5])
	p, err = testEnv.Diff("cache", replaceManifest(6379), plain, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if w := changeOf(t, p, resource.KindWorkload, "redis"); w.Action != planning.ActionUnchanged {
		t.Fatalf("service added: %+v", w)
	}

	// An image change follows the strategy; the proxy stays.
	applied := appliedWithProxy(t, replaceManifest(6379))
	v2 := replaceManifest(6379)
	v2[0].Spec.(*resource.WorkloadSpec).Image = "redis:7.2"
	for override, want := range map[resource.Strategy]string{"": "replace", "recreate": "recreate"} {
		p, err = testEnv.Diff("cache", v2, applied, override, nil)
		if err != nil {
			t.Fatal(err)
		}
		if w := changeOf(t, p, resource.KindWorkload, "redis"); w.Label() != want {
			t.Fatalf("strategy %q: %+v", override, w)
		}
		if px := changeOf(t, p, planning.KindProxy, ""); px.Action != planning.ActionUnchanged {
			t.Fatalf("proxy should be unchanged: %+v", px)
		}
	}

	// A second service on the network: a new proxy, with its alias, replaces the old one.
	p, err = testEnv.Diff("cache", withWorkload(replaceManifest(6379), "web", 8080), applied, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if px := changeOf(t, p, planning.KindProxy, ""); px.Action != planning.ActionUpdate || px.Label() != "replace" || px.RuntimeName == px.Applied.RuntimeName {
		t.Fatalf("add service: %+v", px)
	}

	// Exposing a port changes nothing of the proxy: it already listens on every service port.
	exposed := replaceManifest(6379)
	exposed[len(exposed)-1].Spec.(*resource.ServiceSpec).Expose = []resource.Exposure{{Port: "p", Listener: "pg"}}
	p, err = testEnv.Diff("cache", exposed, applied, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if px := changeOf(t, p, planning.KindProxy, ""); px.Action != planning.ActionUnchanged {
		t.Fatalf("expose: %+v %+v", px, px.Proxy)
	}

	// Without services the proxy goes; the workload stays as it is.
	p, err = testEnv.Diff("cache", replaceManifest(6379)[:5], applied, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if px := changeOf(t, p, planning.KindProxy, ""); px.Action != planning.ActionDelete {
		t.Fatalf("remove proxy: %+v", px)
	}
	if w := changeOf(t, p, resource.KindWorkload, "redis"); w.Action != planning.ActionUnchanged {
		t.Fatalf("remove service: %+v", w)
	}
}

// writeSettings stores s as the gateway settings of home, as setup.
func writeSettings(home string, s gateway.Settings) error {
	_, err := (homefs.Gateway{Home: home}).WriteRevision(s, "", "settings")
	return err
}
