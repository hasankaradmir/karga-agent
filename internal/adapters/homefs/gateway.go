package homefs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/hasankaradmir/karga-server/internal/domain/hostgateway"
	"github.com/hasankaradmir/karga-server/internal/fsutil"
	homedir "github.com/hasankaradmir/karga-server/internal/home"
	"github.com/hasankaradmir/karga-server/internal/ports"
)

// Gateway are the host gateway's files under a KARGA_HOME (ports.GatewayFiles) and its settings
// revisions (ports.GatewaySettings).
type Gateway struct{ Home string }

var (
	_ ports.GatewayFiles    = Gateway{}
	_ ports.GatewaySettings = Gateway{}
)

func (f Gateway) layout() homedir.Layout { return homedir.Layout(f.Home) }

// Dir holds the gateway's configuration and admin socket.
func (f Gateway) Dir() string { return f.layout().Gateway() }

// MakeDir creates dir, private to the karga user.
func (Gateway) MakeDir(dir string) error { return os.MkdirAll(dir, 0o700) }

// RemoveDir removes dir with what it holds.
func (Gateway) RemoveDir(dir string) error { return os.RemoveAll(dir) }

// WriteFile replaces dir/name atomically with mode 0600, leaving an identical file alone.
func (Gateway) WriteFile(dir, name string, data []byte) error {
	return writeFile(filepath.Join(dir, name), data)
}

// writeFile replaces path atomically with mode 0600, leaving an identical file alone.
func writeFile(path string, data []byte) error {
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, data) {
		return nil
	}
	return fsutil.WriteFile(path, data, 0o600)
}

// SyncCerts writes certs under dir/certs (0600; the gateway reads them as root) and, with prune,
// removes the others.
func (Gateway) SyncCerts(dir string, certs map[string][]byte, prune bool) error {
	path := filepath.Join(dir, "certs")
	for name, data := range certs {
		if err := os.MkdirAll(path, 0o700); err != nil {
			return err
		}
		if err := writeFile(filepath.Join(path, name), data); err != nil {
			return err
		}
	}
	if !prune {
		return nil
	}
	entries, err := os.ReadDir(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if _, keep := certs[e.Name()]; !keep {
			if err := os.Remove(filepath.Join(path, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// exposeFile lists what a release exposes. It lives in the release proxy's directory, so changing
// a host or path rewrites a file instead of recreating the proxy container.
func (f Gateway) exposeFile(rel string) string {
	return filepath.Join(f.layout().Proxies(rel), "expose.yaml")
}

// ReadExpose reads what rel exposes; nil when it exposes nothing.
func (f Gateway) ReadExpose(rel string) ([]byte, error) { return readIfAny(f.exposeFile(rel)) }

// WriteExpose replaces what rel exposes; empty data removes the file.
func (f Gateway) WriteExpose(rel string, data []byte) error {
	if len(data) == 0 {
		if err := os.Remove(f.exposeFile(rel)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := fsutil.MkdirAll(filepath.Dir(f.exposeFile(rel)), 0o700); err != nil {
		return err
	}
	return writeFile(f.exposeFile(rel), data)
}

// Exposed reports whether any release exposes something.
func (f Gateway) Exposed() bool {
	exposures, _ := filepath.Glob(f.exposeFile("*"))
	return len(exposures) > 0
}

// ReadEdge reads the edge addresses given; nil when none was given yet.
func (f Gateway) ReadEdge() ([]byte, error) { return readIfAny(f.layout().Edge()) }

// WriteEdge replaces the edge addresses given.
func (f Gateway) WriteEdge(data []byte) error { return writeFile(f.layout().Edge(), data) }

// readIfAny reads path; nil when it does not exist.
func readIfAny(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// Lock serializes gateway updates of releases deployed at once (release locks are per release),
// in this process (a semaphore per home) and against another (a file lock). It waits until the
// gateway is free or ctx ends.
func (f Gateway) Lock(ctx context.Context) (func(), error) {
	sem := semaphore(f.Home)
	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		return nil, fmt.Errorf("waiting for the gateway: %w", ctx.Err())
	}
	release := func() { <-sem }
	if err := os.MkdirAll(f.Home, 0o700); err != nil {
		release()
		return nil, err
	}
	file, err := os.OpenFile(f.layout().GatewayLock(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		release()
		return nil, err
	}
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			// Closing the file releases the file lock.
			return func() { _ = file.Close(); release() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			_ = file.Close()
			release()
			return nil, fmt.Errorf("lock the gateway: %w", err)
		}
		select { // another process holds it
		case <-ctx.Done():
			_ = file.Close()
			release()
			return nil, fmt.Errorf("waiting for the gateway: %w", ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

var (
	semsMu sync.Mutex
	sems   = map[string]chan struct{}{}
)

// semaphore is home's in-process gateway lock.
func semaphore(home string) chan struct{} {
	if abs, err := filepath.Abs(home); err == nil {
		home = abs
	}
	semsMu.Lock()
	defer semsMu.Unlock()
	if sems[home] == nil {
		sems[home] = make(chan struct{}, 1)
	}
	return sems[home]
}

// The gateway settings are revisions karga keeps (D40): $KARGA_HOME/gateway-settings/<n>.yaml,
// each a document (kind Gateway), and history.yaml, who applied each and how. The highest is in
// force; the last hostgateway.KeepRevisions are kept.
func (f Gateway) settingsDir() string { return f.layout().GatewaySettings() }
func (f Gateway) historyPath() string { return filepath.Join(f.settingsDir(), "history.yaml") }
func (f Gateway) revisionPath(n int) string {
	return filepath.Join(f.settingsDir(), strconv.Itoa(n)+".yaml")
}

// Revisions lists the revisions kept, oldest first.
func (f Gateway) Revisions() ([]hostgateway.SettingsRevision, error) {
	data, err := readIfAny(f.historyPath())
	if err != nil || data == nil {
		return nil, err
	}
	var out []hostgateway.SettingsRevision
	if err := yaml.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("%s: %w", f.historyPath(), err)
	}
	return out, nil
}

// Settings returns revision n (0: the one in force, or the defaults when none was applied).
func (f Gateway) Settings(n int) (hostgateway.Settings, int, error) {
	if n == 0 {
		revs, err := f.Revisions()
		if err != nil || len(revs) == 0 {
			return hostgateway.WithDefaults(hostgateway.Settings{}), 0, err
		}
		n = revs[len(revs)-1].Revision
	}
	data, err := os.ReadFile(f.revisionPath(n))
	if errors.Is(err, os.ErrNotExist) {
		return hostgateway.Settings{}, n, fmt.Errorf("gateway settings revision %d: %w", n, ports.ErrNotFound)
	}
	if err != nil {
		return hostgateway.Settings{}, n, err
	}
	s, err := hostgateway.ParseDocument(data)
	if err == nil {
		err = hostgateway.Validate(s)
	}
	if err != nil {
		return s, n, fmt.Errorf("%s: %w", f.revisionPath(n), err)
	}
	return s, n, nil
}

// WriteRevision validates s and stores it as the next revision; revisions beyond
// hostgateway.KeepRevisions are pruned.
func (f Gateway) WriteRevision(s hostgateway.Settings, actor, source string) (int, error) {
	if err := hostgateway.Validate(s); err != nil {
		return 0, err
	}
	revs, err := f.Revisions()
	if err != nil {
		return 0, err
	}
	n := 1
	if len(revs) > 0 {
		n = revs[len(revs)-1].Revision + 1
	}
	if err := fsutil.MkdirAll(f.settingsDir(), 0o700); err != nil {
		return 0, err
	}
	if err := writeFile(f.revisionPath(n), hostgateway.Document(s)); err != nil {
		return 0, err
	}
	revs = append(revs, hostgateway.SettingsRevision{Revision: n, Time: time.Now().UTC().Truncate(time.Second), Actor: actor, Source: source})
	for len(revs) > hostgateway.KeepRevisions {
		if err := os.Remove(f.revisionPath(revs[0].Revision)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return 0, err
		}
		revs = revs[1:]
	}
	return n, f.writeHistory(revs)
}

// DropRevision removes revision n, which did not serve: the one before is in force again.
func (f Gateway) DropRevision(n int) error {
	revs, err := f.Revisions()
	if err != nil {
		return err
	}
	revs = slices.DeleteFunc(revs, func(r hostgateway.SettingsRevision) bool { return r.Revision == n })
	if err := f.writeHistory(revs); err != nil {
		return err
	}
	if err := os.Remove(f.revisionPath(n)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (f Gateway) writeHistory(revs []hostgateway.SettingsRevision) error {
	data, err := yaml.Marshal(revs)
	if err != nil {
		return err
	}
	return writeFile(f.historyPath(), data)
}

// pendingPath marks an apply in progress (SA-09): it holds the revision in force before it. A
// karga-server stopped between writing the new revision and the gateway routing with it finds the
// mark when it starts and goes back to that revision (RevertPending).
func (f Gateway) pendingPath() string { return filepath.Join(f.settingsDir(), "pending.yaml") }

type pending struct {
	Prev int `yaml:"prev"`
}

// MarkPending records that revisions after prev are not confirmed yet.
func (f Gateway) MarkPending(prev int) error {
	if err := fsutil.MkdirAll(f.settingsDir(), 0o700); err != nil {
		return err
	}
	data, _ := yaml.Marshal(pending{Prev: prev}) // plain struct
	return writeFile(f.pendingPath(), data)
}

// ClearPending removes the mark MarkPending wrote.
func (f Gateway) ClearPending() error {
	if err := os.Remove(f.pendingPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// RevertPending drops the revisions an interrupted apply wrote after the one it marked, so that
// revision is in force again, and removes the mark.
func (f Gateway) RevertPending() (prev int, reverted bool, err error) {
	data, err := readIfAny(f.pendingPath())
	if err != nil || data == nil {
		return 0, false, err
	}
	var p pending
	if err := yaml.Unmarshal(data, &p); err != nil {
		return 0, false, fmt.Errorf("%s: %w", f.pendingPath(), err)
	}
	revs, err := f.Revisions()
	if err != nil {
		return p.Prev, false, err
	}
	for _, r := range revs {
		if r.Revision > p.Prev {
			if err := f.DropRevision(r.Revision); err != nil {
				return p.Prev, false, err
			}
		}
	}
	return p.Prev, true, f.ClearPending()
}
