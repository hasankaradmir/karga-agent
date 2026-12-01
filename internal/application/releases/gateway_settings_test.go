package releases

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hasankaradmir/karga-sdk/packages"

	"github.com/hasankaradmir/karga-agent/internal/adapters/envoy"
	"github.com/hasankaradmir/karga-agent/internal/adapters/filestore"
	"github.com/hasankaradmir/karga-agent/internal/adapters/homefs"
	"github.com/hasankaradmir/karga-agent/internal/adapters/netprobe"
	"github.com/hasankaradmir/karga-agent/internal/application/gateway"
	"github.com/hasankaradmir/karga-agent/internal/application/journal"
	"github.com/hasankaradmir/karga-agent/internal/application/platform"
	gatewaydomain "github.com/hasankaradmir/karga-agent/internal/domain/gateway"
	"github.com/hasankaradmir/karga-agent/internal/ports"
	"github.com/hasankaradmir/karga-agent/internal/ports/runtimetest"
	"github.com/hasankaradmir/karga-agent/internal/testing/fakeruntime"
)

// failingProxies is envoy.Offline whose next failures WaitReady calls fail.
type failingProxies struct {
	envoy.Offline
	failures atomic.Int32
}

func (f *failingProxies) WaitReady(context.Context, string, map[string]string, time.Duration) error {
	if f.failures.Add(-1) >= 0 {
		return errors.New("not ready")
	}
	return nil
}

// TestGatewayDocuments: a gateway document is diffed and applied as a revision; a failed apply
// drops it and the revision before keeps serving; the history says who applied what.
func TestGatewayDocuments(t *testing.T) {
	ctx := journal.WithActor(context.Background(), "alice")
	home := t.TempDir()
	store, err := filestore.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	runtime := fakeruntime.New().WithGateway()
	px := &failingProxies{}
	platform := &platform.Platform{Proxies: px, Probe: netprobe.Prober{}}
	info, _ := runtime.Info(ctx)
	platform.UseRuntime(info)
	svc, err := New(Deps{Store: store, Runtime: runtime, Platform: platform, Files: homefs.Files(home)})
	if err != nil {
		t.Fatal(err)
	}
	port := runtimetest.FreePort(t)
	p, spare := strconv.Itoa(port), strconv.Itoa(port+1)
	doc := func(spec string) []byte {
		return []byte("apiVersion: karga.io/v1alpha1\nkind: Gateway\nspec:\n" + spec)
	}
	listeners := func(web string) string {
		return "  listen: [127.0.0.1]\n  listeners:\n    - {name: http, port: " + p + ", protocol: http" + web + "}\n    - {name: spare, port: " + spare + ", protocol: http}\n"
	}
	if _, err := svc.Gateway.Apply(ctx, doc(listeners("")), "", true, 0); err != nil { // the defaults' websecure goes
		t.Fatal(err)
	}
	if _, err := svc.Lifecycle.Install(ctx, InstallRequest{CommonOptions: common(), Name: "site", Package: webPkg,
		Values: Values{Sets: packages.Sets("route=site.local", "routeListener=http")}}, nil); err != nil {
		t.Fatal(err)
	}
	current := func() gatewaydomain.Settings {
		t.Helper()
		s, err := gateway.ReadSettings(homefs.Gateway{Home: home})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	// Problems refuse a document: a typo, a wrong kind, a value that does not validate, a listener
	// in use removed.
	for content, want := range map[string]string{
		string(doc("  listenrs: []\n")):                                             "field listenrs not found",
		"apiVersion: karga.io/v1alpha1\nkind: Gate\n":                               `kind "Gate"`,
		string(doc(listeners(", timeout: soon"))):                                   `timeout: "soon" is not a duration`,
		string(doc("  listeners:\n    - {name: spare, port: 1, protocol: http}\n")): "listener http is used by site/web",
	} {
		plan, err := svc.Gateway.Diff(ctx, []byte(content))
		if err != nil || !strings.Contains(strings.Join(plan.Problems, "\n"), want) {
			t.Errorf("%q: want a problem %q, got %+v %v", content, want, plan.Problems, err)
		}
		if _, err := svc.Gateway.Apply(ctx, []byte(content), "", true, 0); !errors.Is(err, ports.ErrInvalid) {
			t.Errorf("%q: apply: %v", content, err)
		}
	}

	// A change: diffed, then applied as revision 2 by the actor; the same document again is a no-op.
	plan, err := svc.Gateway.Diff(ctx, doc(listeners(", timeout: 30s")))
	if err != nil || len(plan.Problems) != 0 || len(plan.Changes) != 1 || plan.Changes[0].Fields[0] != "timeout: - -> 30s" || plan.Risk != "" {
		t.Fatalf("plan: %+v %v", plan, err)
	}
	if rev, err := svc.Gateway.Apply(ctx, doc(listeners(", timeout: 30s")), "", false, 0); err != nil || rev.Revision != 2 {
		t.Fatalf("apply: %d %v", rev.Revision, err)
	}
	if rev, err := svc.Gateway.Apply(ctx, doc(listeners(", timeout: 30s")), "", false, 0); err != nil || rev.Revision != 2 {
		t.Fatalf("apply without a change: %d %v", rev.Revision, err)
	}
	if l := current().Listeners[0]; l.Timeout != "30s" {
		t.Fatalf("in force: %+v", l)
	}

	// Envoy refuses what karga's checks pass: a problem, found in a container of its own.
	runtime.ValidateExit, runtime.ValidateOutput = 1, "[critical][main] error initializing configuration '/etc/karga-proxy/envoy.yaml': bad certificate\n"
	plan, err = svc.Gateway.Diff(ctx, doc(listeners(", timeout: 45s")))
	if err != nil || len(plan.Problems) != 1 || !strings.Contains(plan.Problems[0], "envoy: ") || !strings.Contains(plan.Problems[0], "bad certificate") {
		t.Fatalf("envoy refusal: %+v %v", plan.Problems, err)
	}
	if _, ok := runtime.Lookup("karga-gateway-validate"); ok {
		t.Fatal("the validation container is left")
	}
	runtime.ValidateExit = 0

	// The gateway does not route with the new settings: revision 3 is dropped, 2 keeps serving.
	px.failures.Store(1)
	if _, err := svc.Gateway.Apply(ctx, doc(listeners(", timeout: 60s")), "", false, 0); err == nil || !strings.Contains(err.Error(), "the gateway kept revision 2") {
		t.Fatalf("failed apply: %v", err)
	}
	if l := current().Listeners[0]; l.Timeout != "30s" {
		t.Fatalf("in force after a failed apply: %+v", l)
	}

	// A risk (another address, a listener removed) needs the confirmation.
	risky := doc("  listen: [127.0.0.1, 0.0.0.0]\n  listeners:\n    - {name: http, port: " + p + ", protocol: http}\n")
	plan, _ = svc.Gateway.Diff(ctx, risky)
	if !strings.Contains(plan.Risk, "reachable on 0.0.0.0") || !strings.Contains(plan.Risk, "removes listener spare") {
		t.Fatalf("risk: %q", plan.Risk)
	}
	if _, err := svc.Gateway.Apply(ctx, risky, "", false, 0); !errors.Is(err, ports.ErrInvalid) || !strings.Contains(err.Error(), "confirmation needed") {
		t.Fatalf("unconfirmed risk: %v", err)
	}
	if _, err := svc.Gateway.Apply(ctx, risky, "", true, 0); err != nil {
		t.Fatal(err)
	}

	// The history says who and how; a revision exports as a document that applies again (a
	// rollback).
	edited := current()
	edited.AccessLog = true
	if _, err := svc.Gateway.Apply(ctx, gatewaydomain.Document(edited), "edit", true, 0); err != nil {
		t.Fatal(err)
	}
	history, err := svc.Gateway.History()
	var got []string
	for _, r := range history {
		got = append(got, strconv.Itoa(r.Revision)+" "+r.Actor+" "+r.Source)
	}
	if err != nil || strings.Join(got, ",") != "1 alice apply,2 alice apply,3 alice apply,4 alice edit" {
		t.Fatalf("history: %v %v", got, err)
	}
	old, err := svc.Gateway.Export(2)
	if err != nil {
		t.Fatal(err)
	}
	if rev, err := svc.Gateway.Apply(ctx, old, "rollback 2", true, 0); err != nil || rev.Revision != 5 {
		t.Fatalf("rollback: %d %v", rev.Revision, err)
	}
	if s := current(); len(s.Listeners) != 2 || s.Listeners[0].Timeout != "30s" || s.AccessLog || len(s.Listen) != 1 {
		t.Fatalf("after the rollback: %+v", s)
	}
	if h, _ := svc.Gateway.Health(ctx); h.Revision != 5 {
		t.Fatalf("health revision: %d", h.Revision)
	}
}

// TestInterruptedGatewayChangeIsUndone: revisions an apply wrote before karga-agent stopped,
// unconfirmed, go when it starts; the revision before is in force again (SA-09). Without a mark,
// and after an apply that ended, nothing changes.
func TestInterruptedGatewayChangeIsUndone(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	store, err := filestore.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	runtime := fakeruntime.New().WithGateway()
	platform := &platform.Platform{Proxies: &envoy.Offline{}, Probe: netprobe.Prober{}}
	info, _ := runtime.Info(ctx)
	platform.UseRuntime(info)
	svc, err := New(Deps{Store: store, Runtime: runtime, Platform: platform, Files: homefs.Files(home)})
	if err != nil {
		t.Fatal(err)
	}
	doc := func(port int) []byte {
		return []byte("apiVersion: karga.io/v1alpha1\nkind: Gateway\nspec:\n  listen: [127.0.0.1]\n  listeners:\n    - {name: http, port: " + strconv.Itoa(port) + ", protocol: http}\n")
	}
	first := runtimetest.FreePort(t)
	if _, err := svc.Gateway.Apply(ctx, doc(first), "", true, 0); err != nil {
		t.Fatal(err)
	}
	inForce := func() int {
		t.Helper()
		_, number, err := (homefs.Gateway{Home: home}).Settings(0)
		if err != nil {
			t.Fatal(err)
		}
		return number
	}
	svc.Gateway.Recover(ctx)
	if n := inForce(); n != 1 {
		t.Fatalf("an apply that ended was undone: revision %d in force", n)
	}

	// Stopped after it wrote revision 2, before the gateway routed with it.
	if err := (homefs.Gateway{Home: home}).MarkPending(1); err != nil {
		t.Fatal(err)
	}
	s, err := gatewaydomain.ParseDocument(doc(first + 1))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (homefs.Gateway{Home: home}).WriteRevision(s, "", "apply"); err != nil {
		t.Fatal(err)
	}
	svc.Gateway.Recover(ctx)
	if n := inForce(); n != 1 {
		t.Fatalf("revision %d in force after recovery, want 1", n)
	}
	if _, reverted, err := (homefs.Gateway{Home: home}).RevertPending(); err != nil || reverted {
		t.Fatalf("the mark stayed: %v %v", reverted, err)
	}
	got, err := gateway.ReadSettings(homefs.Gateway{Home: home})
	if err != nil || got.Listeners[0].Port != first {
		t.Fatalf("settings in force: %+v %v", got.Listeners, err)
	}
}

// TestApplyAtTheDiffsRevision: a diff says which revision it compares with; an apply expecting it
// is refused once another change landed since (SC-16).
func TestApplyAtTheDiffsRevision(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	store, err := filestore.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	runtime := fakeruntime.New().WithGateway()
	platform := &platform.Platform{Proxies: &envoy.Offline{}, Probe: netprobe.Prober{}}
	info, _ := runtime.Info(ctx)
	platform.UseRuntime(info)
	svc, err := New(Deps{Store: store, Runtime: runtime, Platform: platform, Files: homefs.Files(home)})
	if err != nil {
		t.Fatal(err)
	}
	port := runtimetest.FreePort(t)
	doc := func(port int) []byte {
		return []byte("apiVersion: karga.io/v1alpha1\nkind: Gateway\nspec:\n  listen: [127.0.0.1]\n  listeners:\n    - {name: http, port: " + strconv.Itoa(port) + ", protocol: http}\n")
	}
	if _, err := svc.Gateway.Apply(ctx, doc(port), "", true, 0); err != nil {
		t.Fatal(err)
	}
	plan, err := svc.Gateway.Diff(ctx, doc(port+1))
	if err != nil || plan.Revision != 1 {
		t.Fatalf("diff at revision %d: %v", plan.Revision, err)
	}
	if _, err := svc.Gateway.Apply(ctx, doc(port+2), "", true, 0); err != nil { // someone else's change
		t.Fatal(err)
	}
	if _, err := svc.Gateway.Apply(ctx, doc(port+1), "", true, plan.Revision); !errors.Is(err, ports.ErrConflict) || !strings.Contains(err.Error(), "changed since the diff") {
		t.Fatalf("apply on a changed gateway: %v", err)
	}
	if rev, err := svc.Gateway.Apply(ctx, doc(port+1), "", true, 2); err != nil || rev.Revision != 3 {
		t.Fatalf("apply at the revision in force: %+v %v", rev, err)
	}
}

// A listener opened on an address other machines reach needs the user's agreement; one on a
// loopback address, or one that keeps its port, does not.
func TestReachableListenerIsARisk(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	port, port2 := strconv.Itoa(runtimetest.FreePort(t)), strconv.Itoa(runtimetest.FreePort(t))
	doc := func(listen, listeners string) []byte {
		return []byte("apiVersion: karga.io/v1alpha1\nkind: Gateway\nspec:\n  listen: [" + listen + "]\n  listeners:\n" + listeners)
	}
	pg := "    - {name: pg, port: " + port + ", protocol: tcp}\n"
	pg2 := "    - {name: pg2, port: " + port2 + ", protocol: tcp}\n"
	if _, err := e.svc.Gateway.Apply(ctx, doc("127.0.0.1", pg), "", true, 0); err != nil { // the defaults go
		t.Fatal(err)
	}
	if plan, err := e.svc.Gateway.Diff(ctx, doc("127.0.0.1", pg+pg2)); err != nil || plan.Risk != "" {
		t.Errorf("loopback: risk %q %v", plan.Risk, err)
	}
	plan, err := e.svc.Gateway.Diff(ctx, doc("127.0.0.1, 192.0.2.1", pg+pg2))
	if err != nil || !strings.Contains(plan.Risk, "listener pg2 opens 192.0.2.1:"+port2+" to other machines") || strings.Contains(plan.Risk, "listener pg ") {
		t.Errorf("reachable: risk %q %v", plan.Risk, err)
	}
	// Kept with its port, the listener opens nothing new.
	public := doc("127.0.0.1, 192.0.2.1", pg)
	if _, err := e.svc.Gateway.Apply(ctx, public, "", true, 0); err != nil {
		t.Fatal(err)
	}
	if plan, err := e.svc.Gateway.Diff(ctx, public); err != nil || plan.Risk != "" {
		t.Fatalf("unchanged listener: risk %q %v", plan.Risk, err)
	}
}
