package releases

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/hasankaradmir/karga-sdk/packages"

	"github.com/hasankaradmir/karga-agent/internal/adapters/envoy"
	"github.com/hasankaradmir/karga-agent/internal/adapters/filestore"
	"github.com/hasankaradmir/karga-agent/internal/adapters/homefs"
	"github.com/hasankaradmir/karga-agent/internal/adapters/netprobe"
	"github.com/hasankaradmir/karga-agent/internal/application/platform"
	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
	"github.com/hasankaradmir/karga-agent/internal/ports/runtimetest"
	"github.com/hasankaradmir/karga-agent/internal/testing/fakeruntime"
)

const redisPkg = "../../../tests/testdata/redis"

type env struct {
	t    *testing.T
	svc  *Service
	rt   *fakeruntime.Runtime
	port string
	home string
}

// newEnv is a release service on a fake runtime; options change its Deps.
func newEnv(t *testing.T, options ...func(*Deps)) *env {
	t.Helper()
	home := t.TempDir()
	store, err := filestore.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	runtime := fakeruntime.New().WithGateway()
	platform := &platform.Platform{Proxies: envoy.Offline{}, Probe: netprobe.Prober{}}
	info, err := runtime.Info(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	platform.UseRuntime(info)
	deps := Deps{Store: store, Runtime: runtime, Platform: platform, Files: homefs.Files(home)}
	for _, option := range options {
		option(&deps)
	}
	svc, err := New(deps)
	if err != nil {
		t.Fatal(err)
	}
	return &env{t: t, svc: svc, rt: runtime, home: home, port: strconv.Itoa(runtimetest.FreePort(t))}
}

func (e *env) opts(sets ...string) Values {
	return Values{Sets: packages.Sets(append([]string{"service.enabled=false"}, sets...)...)}
}

func common() CommonOptions {
	return CommonOptions{Timeout: time.Second}
}

func (e *env) install(sets ...string) (*Result, error) {
	return e.svc.Lifecycle.Install(context.Background(), InstallRequest{CommonOptions: common(), Name: "cache", Package: redisPkg, Values: e.opts(sets...)}, nil)
}

func (e *env) upgrade(sets ...string) (*Result, error) {
	return e.svc.Lifecycle.Upgrade(context.Background(), UpgradeRequest{CommonOptions: common(), Name: "cache", Package: redisPkg, Values: e.opts(sets...)}, nil)
}

func (e *env) release() release.Release {
	e.t.Helper()
	current, err := e.svc.journal.Store.GetRelease(context.Background(), "cache")
	if err != nil {
		e.t.Fatal(err)
	}
	return current
}

func (e *env) image() string { return e.rt.Workload("cache-redis").Request.Image }

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func deadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

const webPkg = "../../../tests/integration/testdata/web"

const pgPkg = "../../../tests/testdata/postgres"

// scratchPkg writes a package whose volume "scratch" (retention delete) exists while .Values.scratch is true.
func scratchPkg(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"Package.yaml": "apiVersion: karga.io/v1alpha1\nname: scratch\nversion: 0.1.0\nruntime:\n  supported: [docker]\n",
		"values.yaml":  "scratch: true\n",
		"templates/r.yaml": `{{- if .Values.scratch }}
apiVersion: karga.io/v1alpha1
kind: Volume
metadata: {name: scratch}
spec: {retention: delete}
---
{{- end }}
apiVersion: karga.io/v1alpha1
kind: Workload
metadata: {name: app}
spec:
  image: busybox:1.37
  command: [sleep, "300"]
`,
	}
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// changed reports whether a plan touches the runtime.
func changed(plan []planning.Summary) bool {
	for _, c := range plan {
		if c.Action != planning.ActionUnchanged {
			return true
		}
	}
	return false
}
