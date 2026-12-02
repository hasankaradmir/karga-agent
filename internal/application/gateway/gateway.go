// Package gateway runs the gateway (ADR-0011): one Envoy in the host network namespace that
// serves the listeners the host's administrator defines and forwards to the release proxies
// on the karga-edge network (D42). Packages only attach Services to listeners; they cannot open one.
package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/application/journal"
	"github.com/hasankaradmir/karga-agent/internal/application/platform"
	gatewaydomain "github.com/hasankaradmir/karga-agent/internal/domain/gateway"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// ContainerName is the gateway's container: the machine's single Envoy, which belongs to no
// release; karga creates it when a Service is exposed and removes it when none is.
const ContainerName = "karga-gateway"

// Gateway is the gateway as karga-agent runs it: a container on rt, configured through the
// host's proxies, with its files.
type Gateway struct {
	rt       Runtime
	platform *platform.Platform
	files    Files
	log      *slog.Logger
}

// New returns the gateway on rt, with its files.
func New(rt Runtime, platform *platform.Platform, files Files) *Gateway {
	return &Gateway{rt: rt, platform: platform, files: files}
}

// WithLog makes g log the releases it leaves out (their files cannot be read).
func (g *Gateway) WithLog(log *slog.Logger) *Gateway {
	g.log = log
	return g
}

// leftOut reports a release the gateway leaves out: one release's broken files do not stop the
// others' routes.
func (g *Gateway) leftOut(rel string, err error) {
	if g.log != nil {
		g.log.Warn("gateway: release left out", "release", rel, "error", err)
	}
}

// Runtime is what the gateway needs of a container runtime.
type Runtime interface {
	ports.Remover
	EnsureImage(ctx context.Context, ref, policy string, progress func(current, total int64)) error
	CreateWorkload(ctx context.Context, req ports.WorkloadRequest) error
	StartWorkload(ctx context.Context, name string) error
	ListLabeled(ctx context.Context, key string) ([]ports.Object, error)
	Logs(ctx context.Context, name string, tail int, follow bool, w io.Writer) error
}

// Sync rewrites the gateway from the settings and every release's proxy, and creates or removes
// the gateway container as needed. It returns the targets it routes to.
func (g *Gateway) Sync(ctx context.Context) ([]Target, error) {
	if g.files.Gateway.Exposed() {
		g.PullImage(ctx) // a gateway may be needed
	}
	ctx, unlock, err := journal.LockGateway(ctx, g.files.Gateway)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return g.syncLocked(ctx, "")
}

// PullImage pulls the gateway's image when Docker does not have it, before the caller takes the
// gateway lock: a slow registry then holds no other release's gateway update (SA-22). It is best
// effort: the calls under the lock (create, validateEnvoy) pull again and report the error.
func (g *Gateway) PullImage(ctx context.Context) {
	if !g.platform.Supported() {
		return
	}
	_ = g.rt.EnsureImage(ctx, g.platform.Proxies.Container().Image, "if-not-present", nil)
}

// SyncLocked is Sync for a caller that holds the gateway lock (Lock).
func (g *Gateway) SyncLocked(ctx context.Context) ([]Target, error) {
	return g.syncLocked(ctx, "")
}

// Expose records what release rel exposes and syncs the gateway, checking again under the gateway
// lock that no other release took the same listeners, hosts or paths since the pre-flight.
// proxy is the release proxy container the gateway sends the release's traffic to. Undo puts back
// what the release exposed before and syncs again, for a gateway that did not route with it.
func (g *Gateway) Expose(ctx context.Context, rel, proxy string, rs []resource.Resource, routes []Route) (targets []Target, undo func(context.Context) error, err error) {
	if len(routes) > 0 {
		g.PullImage(ctx)
	}
	ctx, unlock, err := journal.LockGateway(ctx, g.files.Gateway)
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	// Preflight reported the warnings; this check runs again under the lock only for the errors.
	if _, err := g.Check(ctx, rel, rs); err != nil {
		return nil, nil, err
	}
	before, err := g.files.Gateway.ReadExpose(rel)
	if err != nil {
		return nil, nil, err
	}
	undo = func(ctx context.Context) error {
		ctx, unlock, err := journal.LockGateway(ctx, g.files.Gateway)
		if err != nil {
			return err
		}
		defer unlock()
		if before == nil {
			err = g.files.Gateway.WriteExpose(rel, nil)
		} else {
			err = g.files.Gateway.WriteExpose(rel, before)
		}
		if err != nil {
			return err
		}
		_, err = g.syncLocked(ctx, "")
		return err
	}
	if err := g.writeExpose(rel, proxy, routes); err != nil {
		return nil, nil, err
	}
	targets, err = g.syncLocked(ctx, rel)
	if err != nil {
		err = errors.Join(err, undo(context.WithoutCancel(ctx)))
	}
	return targets, undo, err
}

// gateways returns the gateway containers on the host (more than one while one replaces another).
func gateways(ctx context.Context, rt Runtime) ([]ports.Object, error) {
	objs, err := rt.ListLabeled(ctx, ports.LabelComponent)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(objs, func(o ports.Object) bool { return o.Labels[ports.LabelComponent] != "gateway" }), nil
}

func (g *Gateway) syncLocked(ctx context.Context, self string) ([]Target, error) {
	targets, err := g.targetsOf(ctx, self)
	if err != nil {
		return nil, err
	}
	dir := g.files.Gateway.Dir()
	exposed := slices.ContainsFunc(targets, func(t Target) bool { return len(t.Routes) > 0 })
	gws, err := gateways(ctx, g.rt)
	if err != nil {
		return nil, err
	}
	// The machine has one gateway. Another KARGA_HOME's is never replaced nor removed: two servers
	// would replace each other's for ever (one karga-agent per host).
	if o, ok := foreignGateway(gws, dir); ok {
		if !exposed {
			return nil, g.files.Gateway.RemoveDir(dir)
		}
		other, _, _ := strings.Cut(o.Labels[labelSource], " ")
		return nil, fmt.Errorf("%w: the host gateway %s is the one of the karga-agent with its state in %s; one karga-agent runs per host",
			ports.ErrConflict, o.Name, filepath.Dir(other))
	}
	if !exposed {
		return nil, g.removeAll(ctx, gws, dir)
	}
	settings, err := ReadSettings(g.files.Settings)
	if err != nil {
		return nil, err
	}
	if err := g.writeConfig(ctx, dir, settings, targets); err != nil {
		return nil, err
	}
	want := request(g.platform.Proxies, dir)
	have, old := splitGateways(gws, want.Name)
	if !have {
		if err := g.create(ctx, want); err != nil {
			return nil, err
		}
	}
	if err := g.startIfStopped(ctx, want.Name); err != nil {
		return targets, err
	}
	if len(old) == 0 {
		return targets, nil
	}
	return targets, g.handOver(ctx, settings, targets, want.Name, have, old)
}

// foreignGateway is the first of gws another KARGA_HOME's karga-agent made (its source is not dir).
func foreignGateway(gws []ports.Object, dir string) (ports.Object, bool) {
	for _, o := range gws {
		if !strings.HasPrefix(o.Labels[labelSource], dir+" ") {
			return o, true
		}
	}
	return ports.Object{}, false
}

// removeAll removes every gateway container of gws, then the gateway directory dir.
func (g *Gateway) removeAll(ctx context.Context, gws []ports.Object, dir string) error {
	for _, o := range gws {
		if err := ports.RemoveWorkload(ctx, g.rt, o.Name); err != nil && !errors.Is(err, ports.ErrNotFound) {
			return err
		}
	}
	return g.files.Gateway.RemoveDir(dir)
}

// splitGateways tells whether gws holds the container want, and names the others.
func splitGateways(gws []ports.Object, want string) (have bool, old []string) {
	for _, o := range gws {
		if o.Name == want {
			have = true
		} else {
			old = append(old, o.Name)
		}
	}
	return have, old
}

// startIfStopped starts the gateway container name unless it runs.
func (g *Gateway) startIfStopped(ctx context.Context, name string) error {
	if st, err := g.rt.GetWorkload(ctx, name); err != nil || st.State != ports.StateRunning {
		return g.rt.StartWorkload(ctx, name)
	}
	return nil
}

// writeConfig writes the gateway's configuration and certificates into dir. Certificates go first:
// a listener referencing a missing file would be rejected.
func (g *Gateway) writeConfig(ctx context.Context, dir string, settings gatewaydomain.Settings, targets []Target) error {
	if err := g.files.Gateway.MakeDir(dir); err != nil {
		return err
	}
	if err := g.syncCerts(dir, targets, false); err != nil {
		return err
	}
	cfg := buildConfig(settings, targets, g.platform.Proxies.Container().MountPath)
	cfg.AccessLog = settings.AccessLog
	// The socket is created by root in the 0700 directory, which keeps other users out.
	if err := g.platform.Proxies.Write(ctx, dir, cfg); err != nil {
		return err
	}
	return g.syncCerts(dir, targets, true)
}

// create creates the gateway container want, with its own Envoy instance of the gateway's directory.
func (g *Gateway) create(ctx context.Context, want ports.WorkloadRequest) error {
	if err := g.rt.EnsureImage(ctx, g.platform.Proxies.Container().Image, "if-not-present", nil); err != nil {
		return err
	}
	if err := g.platform.Proxies.WriteInstance(g.files.Gateway.Dir(), instance(want.Name), "gateway", 0o666); err != nil {
		return err
	}
	return g.rt.CreateWorkload(ctx, want)
}

// handOver moves traffic from the old gateways to name. Another image or limits (D38): the new
// gateway binds the same ports (SO_REUSEPORT) and takes traffic once it routes; the old one stops
// accepting, its connections finish, and it goes. A new gateway (not have) that does not get ready
// is removed.
func (g *Gateway) handOver(ctx context.Context, settings gatewaydomain.Settings, targets []Target, name string, have bool, old []string) error {
	rt := g.rt
	all := Want(settings, targets, func(t Target) bool { return len(t.Routes) > 0 })
	if err := g.platform.Proxies.WaitReady(ctx, g.adminDir(name), all, platform.ProxyReadyTimeout); err != nil {
		if !have {
			err = errors.Join(err, g.removeGateway(ctx, rt, name))
		}
		return err
	}
	for _, o := range old {
		_, _ = g.platform.Proxies.Drain(ctx, g.adminDir(o), false, platform.ProxyDrainTimeout) // a gone one is drained
		if err := g.removeGateway(ctx, rt, o); err != nil {
			return err
		}
	}
	return nil
}

// removeGateway deletes a gateway container and its instance directory.
func (g *Gateway) removeGateway(ctx context.Context, rt Runtime, name string) error {
	if err := ports.RemoveWorkload(ctx, rt, name); err != nil && !errors.Is(err, ports.ErrNotFound) {
		return err
	}
	return g.files.Gateway.RemoveDir(filepath.Join(g.files.Gateway.Dir(), instance(name)))
}

// Wait waits until the gateway routes to every exposed port of release rel ("": of every release).
func (g *Gateway) Wait(ctx context.Context, rel string, targets []Target) error {
	h := g.platform
	settings, err := ReadSettings(g.files.Settings)
	if err != nil {
		return err
	}
	want := Want(settings, targets, func(t Target) bool { return (rel == "" || t.Release == rel) && len(t.Routes) > 0 })
	if len(want) == 0 {
		return nil
	}
	name, err := g.Current(ctx)
	if err != nil {
		return err
	}
	return h.Proxies.WaitReady(ctx, g.adminDir(name), want, platform.ProxyReadyTimeout)
}
