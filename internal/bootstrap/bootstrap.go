// Package bootstrap is karga-agent's composition root: it takes the KARGA_HOME, builds the adapters
// (the file store, Envoy, the host network) and the release service on the runtime it is given,
// serves the API (socketapi) on the unix socket and runs the reconciler.
package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/hasankaradmir/karga-agent/internal/adapters/envoy"
	"github.com/hasankaradmir/karga-agent/internal/adapters/homefs"
	"github.com/hasankaradmir/karga-agent/internal/adapters/netprobe"
	"github.com/hasankaradmir/karga-agent/internal/fsutil"

	"github.com/hasankaradmir/karga-agent/internal/application/platform"

	"github.com/hasankaradmir/karga-agent/internal/infrastructure/logging"

	"github.com/hasankaradmir/karga-agent/internal/adapters/socketapi"

	"github.com/hasankaradmir/karga-agent/internal/adapters/filestore"
	"github.com/hasankaradmir/karga-agent/internal/application/reconciler"
	"github.com/hasankaradmir/karga-agent/internal/application/releases"
	homedir "github.com/hasankaradmir/karga-agent/internal/home"
	"github.com/hasankaradmir/karga-agent/internal/infrastructure/config"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// Config is how karga-agent runs.
type Config struct {
	Home   string
	Socket string
	// SocketMode is the socket's permission (default 0660: the server's user and group).
	SocketMode os.FileMode
	Log        *slog.Logger
	// Redactor masks the secrets the service registers in everything Log writes; Log must use it.
	// Nil: secrets are registered nowhere (tests).
	Redactor *logging.Redactor
	// AllowedCaps are the Linux capabilities, besides the default set, packages may add.
	AllowedCaps []string
	// ReconcileInterval is the time between full reconciliation passes (0: events only).
	ReconcileInterval time.Duration
	// NoReconcile turns reconciliation off (tests).
	NoReconcile bool
	// EdgeSubnet is the address range of the network the gateway reaches release proxies on
	// (empty: addressing.DefaultEdgeSubnet).
	EdgeSubnet string
	// ReleaseSubnets is the address range release networks get their /24 from (D51; empty:
	// addressing.DefaultReleaseSubnets).
	ReleaseSubnets string
}

// DefaultReconcileInterval is how often every release is looked at besides runtime events.
const DefaultReconcileInterval = 30 * time.Second

// Server is a running karga-agent.
type Server struct {
	cfg    Config
	svc    *releases.Service
	loop   *reconciler.Loop
	store  *filestore.Store
	unlock func()
}

// New opens the state in cfg.Home (taking it for this server alone) and prepares the service on rt.
func New(ctx context.Context, cfg Config, rt ports.Runtime) (*Server, error) {
	if cfg.SocketMode == 0 {
		cfg.SocketMode = 0o660
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	store, unlock, err := openHome(cfg.Home)
	if err != nil {
		return nil, err
	}
	var redact func(string)
	var mask func(string) string
	if cfg.Redactor != nil {
		redact, mask = cfg.Redactor.Add, cfg.Redactor.Redact
	}
	// The composition root: Envoy runs the proxies, the platform's network runs probes and port tests.
	platform := &platform.Platform{Proxies: envoy.Proxies{}, Probe: netprobe.Prober{}, EdgeSubnet: cfg.EdgeSubnet, ReleaseSubnets: cfg.ReleaseSubnets}
	// The queue comes first: the service tells it what changed, the loop takes from it.
	q := reconciler.NewQueue(0)
	notify := q.Notify
	if cfg.NoReconcile {
		notify = nil
	}
	svc, err := releases.New(releases.Deps{Store: store, Runtime: rt,
		Platform: platform, Files: homefs.Files(cfg.Home), Redact: redact, Mask: mask, Log: cfg.Log, AllowedCaps: cfg.AllowedCaps, Notify: notify})
	if err != nil {
		_ = store.Close()
		unlock()
		return nil, err
	}
	info, err := rt.Info(ctx)
	if err != nil {
		_ = store.Close()
		unlock()
		return nil, err
	}
	platform.UseRuntime(info)
	s := &Server{cfg: cfg, svc: svc, store: store, unlock: unlock}
	if !cfg.NoReconcile {
		s.loop = reconciler.New(q, svc.Reads, svc.Repairs, rt, reconciler.Options{Interval: cfg.ReconcileInterval, Log: cfg.Log})
	}
	return s, nil
}

// openHome makes KARGA_HOME ready, takes it for this process, removes what a crash left half
// written (nothing writes there yet) and opens the state. unlock lets the home go.
func openHome(home string) (store *filestore.Store, unlock func(), err error) {
	if err := config.EnsureHome(config.Config{Home: home}); err != nil {
		return nil, nil, err
	}
	// Uploaded packages and volume backups wait here, private to karga-agent.
	if err := os.MkdirAll(homedir.Layout(home).Tmp(), 0o700); err != nil {
		return nil, nil, err
	}
	if unlock, err = lockHome(home); err != nil {
		return nil, nil, err
	}
	// Gateway settings, proxy configurations, a revision's files and the state's own.
	if err := fsutil.RemoveTemporary(home); err != nil {
		unlock()
		return nil, nil, err
	}
	if store, err = filestore.Open(home); err != nil {
		unlock()
		return nil, nil, err
	}
	return store, unlock, nil
}

// lockHome makes sure only one server uses a KARGA_HOME.
func lockHome(home string) (func(), error) {
	f, err := os.OpenFile(homedir.Layout(home).ServerLock(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("another karga-agent uses %s", home)
	}
	return func() { _ = f.Close() }, nil
}

// Listen opens the unix socket, replacing a stale one a crashed server left.
func (s *Server) Listen() (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(s.cfg.Socket), 0o755); err != nil {
		return nil, err
	}
	if c, err := net.Dial("unix", s.cfg.Socket); err == nil {
		_ = c.Close()
		return nil, fmt.Errorf("a server already listens on %s", s.cfg.Socket)
	}
	if err := os.Remove(s.cfg.Socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	l, err := net.Listen("unix", s.cfg.Socket)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(s.cfg.Socket, s.cfg.SocketMode); err != nil {
		_ = l.Close()
		return nil, err
	}
	return l, nil
}

// mask masks the secret values the service registered (none without a Redactor).
func (s *Server) mask(v string) string {
	if s.cfg.Redactor == nil {
		return v
	}
	return s.cfg.Redactor.Redact(v)
}

// Serve answers on l until ctx is done, then waits for running operations (at most grace).
func (s *Server) Serve(ctx context.Context, l net.Listener, grace time.Duration) error {
	started := time.Now()
	// Nothing runs yet: what an earlier process left in tmp (uploads, packages, backup copies) goes.
	s.removeLeftovers(homedir.Layout(s.cfg.Home).Tmp(), started)
	streams, endStreams := context.WithCancel(context.Background())
	defer endStreams()
	hs := socketapi.NewHTTPServer(s.svc, streams, socketapi.Options{TempDir: homedir.Layout(s.cfg.Home).Tmp(), Mask: s.mask})
	// Secret values are masked in the log from the start, not only once a release is applied again.
	s.svc.RegisterSecrets(ctx)
	// Operations a stopped karga-agent left running are resumed in the background: Resume holds
	// their releases first, so a command on one waits for its resume and never meets it half done,
	// while every other release is served at once. The reconciler starts when they are done.
	// An interrupted gateway settings change is undone before any resume syncs the gateway.
	s.svc.Gateway.Recover(ctx)
	resumed := s.svc.Recovery.Resume(ctx)
	errc := make(chan error, 1)
	go func() { errc <- hs.Serve(l) }()
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		select {
		case <-resumed:
		case <-ctx.Done():
			return
		}
		// The resumed restores took the backups they kept; the others' are left over.
		s.removeLeftovers(homedir.Layout(s.cfg.Home).Restores(), started)
		if s.loop != nil {
			s.loop.Run(ctx)
		}
	}()
	s.cfg.Log.Info("karga-agent listening", "socket", s.cfg.Socket, "home", s.cfg.Home)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	endStreams() // log streams and exec sessions end; operations are waited for
	// Operations in progress finish (they do not depend on their clients), at most grace.
	err := hs.Shutdown(shutdown)
	for _, done := range []<-chan struct{}{loopDone, resumed} {
		select {
		case <-done:
		case <-shutdown.Done():
		}
	}
	_ = os.Remove(s.cfg.Socket)
	return err
}

// removeLeftovers removes the files in dir older than before (an earlier process's), logging what
// it cannot.
func (s *Server) removeLeftovers(dir string, before time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return // none yet
	}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || !info.ModTime().Before(before) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			s.cfg.Log.Warn("remove leftover", "path", filepath.Join(dir, e.Name()), "error", err)
		} else {
			s.cfg.Log.Info("removed leftover", "path", filepath.Join(dir, e.Name()))
		}
	}
}

// Close releases the state.
func (s *Server) Close() error {
	defer s.unlock()
	return s.store.Close()
}
