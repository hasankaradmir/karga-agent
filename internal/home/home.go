// Package home names what karga-server keeps in its KARGA_HOME, in one place: a directory renamed
// here moves for every package that uses it.
package home

import (
	"path/filepath"
	"strconv"
)

// Layout is a KARGA_HOME directory.
type Layout string

// State holds the release state (filestore).
func (h Layout) State() string { return filepath.Join(string(h), "state") }

// StateKey is the key of the Secret digests in the state.
func (h Layout) StateKey() string { return filepath.Join(string(h), "state.key") }

// ServerLock is the file one karga-server per home locks.
func (h Layout) ServerLock() string { return filepath.Join(string(h), "server.lock") }

// Tmp holds uploads, packages and backup copies while they are used; it is emptied at start.
func (h Layout) Tmp() string { return filepath.Join(string(h), "tmp") }

// Restores holds the backups restores read, until they are done.
func (h Layout) Restores() string { return filepath.Join(string(h), "restores") }

// RestorePoints holds the restore points of rel's volumes.
func (h Layout) RestorePoints(rel string) string {
	return filepath.Join(string(h), "restore-points", rel)
}

// Releases holds every release's revision files.
func (h Layout) Releases() string { return filepath.Join(string(h), "releases") }

// Release holds the revision files of rel.
func (h Layout) Release(rel string) string { return filepath.Join(h.Releases(), rel) }

// Revision holds the files (Configs, Secrets) of revision n of rel.
func (h Layout) Revision(rel string, n int) string {
	return filepath.Join(h.Release(rel), strconv.Itoa(n))
}

// Proxies holds the proxy configurations of rel.
func (h Layout) Proxies(rel string) string { return filepath.Join(string(h), "proxies", rel) }

// Gateway holds the host gateway's configuration.
func (h Layout) Gateway() string { return filepath.Join(string(h), "gateway") }

// GatewayLock is the file the gateway's changes lock.
func (h Layout) GatewayLock() string { return filepath.Join(string(h), "gateway.lock") }

// GatewaySettings holds the gateway settings revisions.
func (h Layout) GatewaySettings() string { return filepath.Join(string(h), "gateway-settings") }

// Edge records the addresses of the edge network.
func (h Layout) Edge() string { return filepath.Join(string(h), "edge.yaml") }
