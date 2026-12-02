package ports

import (
	"context"
	"io"
	"os"

	"github.com/hasankaradmir/karga-agent/internal/domain/gateway"
	"github.com/hasankaradmir/karga-agent/internal/domain/materials"
	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
)

// The files karga-agent keeps under KARGA_HOME besides the state, one narrow port per user. The
// application never touches the filesystem itself: what it needs of a file is a method here.

// KeyStore holds the key every digest of secret material is keyed with ($KARGA_HOME/state.key).
type KeyStore interface {
	// Key returns the key, creating it on first use. Losing it only means secrets are applied again
	// once.
	Key() ([]byte, error)
}

// ReleaseFiles are a release's files on the host: each revision's Config and Secret files, which its
// workloads bind mount, and the release proxy's directory.
type ReleaseFiles interface {
	// Materialize writes dirs (materials.DirsOf: a revision's Config and Secret files) for revision
	// of rel and returns the directory of each resource, for bind mounting. Directories are updated
	// in place, never removed and recreated: running containers keep the directory they mounted.
	// Changed files are replaced atomically; files and resources dirs no longer has are removed.
	Materialize(rel string, revision int, dirs []materials.Dir) (map[planning.Key]string, error)
	// ReadMounted reads file name of a directory Materialize returned.
	ReadMounted(dir, name string) ([]byte, error)
	// SecretValue reads key of Secret secret as revision of rel materialized it (ErrNotFound: gone,
	// e.g. pruned).
	SecretValue(rel string, revision int, secret, key string) ([]byte, error)
	// SecretValues are the Secret values every revision of rel kept on disk.
	SecretValues(rel string) ([][]byte, error)
	// RemoveRevision removes the files of revision of rel; RemoveRelease those of all its revisions.
	RemoveRevision(rel string, revision int) error
	RemoveRelease(rel string) error
	// ProxyDir holds rel's release proxy configuration and admin sockets; it outlives revisions.
	ProxyDir(rel string) string
	// RemoveProxyConfig removes the proxy configuration of rel (its listeners, clusters and
	// exposures); RemoveProxyInstance the directory of one proxy instance; RemoveProxyDir all of it.
	RemoveProxyConfig(rel string) error
	RemoveProxyInstance(rel, instance string) error
	RemoveProxyDir(rel string) error
}

// GatewayFiles are the gateway's files: its directory (configuration, certificates, admin
// sockets, mounted into its container), what each release exposes, the edge addresses given to
// release proxies, and the host-wide gateway lock.
type GatewayFiles interface {
	// Dir holds the gateway's configuration, certificates and admin sockets.
	Dir() string
	// MakeDir creates dir (Dir or a directory below it), private to the karga user; RemoveDir
	// removes it with what it holds.
	MakeDir(dir string) error
	RemoveDir(dir string) error
	// WriteFile replaces file name of dir atomically, leaving an identical file alone.
	WriteFile(dir, name string, data []byte) error
	// SyncCerts writes certs (file name: content) under dir/certs; with prune it removes the
	// certificates certs does not name.
	SyncCerts(dir string, certs map[string][]byte, prune bool) error
	// ReadExpose reads what rel exposes (nil: nothing); WriteExpose replaces it (empty: removes it).
	// Exposed reports whether any release exposes something.
	ReadExpose(rel string) ([]byte, error)
	WriteExpose(rel string, data []byte) error
	Exposed() bool
	// ReadEdge reads the edge addresses given (nil: none yet); WriteEdge replaces them.
	ReadEdge() ([]byte, error)
	WriteEdge(data []byte) error
	// Lock takes the gateway lock of this KARGA_HOME, in this process and against another one,
	// waiting until it is free or ctx ends.
	Lock(ctx context.Context) (unlock func(), err error)
}

// GatewaySettings keeps the revisions of the gateway settings (D40): each a document, with who
// applied it and how; the highest is in force, the last gateway.KeepRevisions are kept.
type GatewaySettings interface {
	// Revisions lists the revisions kept, oldest first.
	Revisions() ([]gateway.SettingsRevision, error)
	// Settings returns revision n (0: the one in force, or the defaults when none was applied)
	// and its number; a revision not kept is ErrNotFound.
	Settings(n int) (gateway.Settings, int, error)
	// WriteRevision validates s and stores it as the next revision, pruning the oldest; the caller
	// holds the gateway lock.
	WriteRevision(s gateway.Settings, actor, source string) (int, error)
	// DropRevision removes revision n, which did not serve: the one before is in force again.
	DropRevision(n int) error
	// MarkPending records that revisions after prev are not confirmed yet; ClearPending removes the
	// mark; RevertPending drops the revisions after a mark left by an interrupted apply and
	// reports the revision in force again and whether there was a mark.
	MarkPending(prev int) error
	ClearPending() error
	RevertPending() (prev int, reverted bool, err error)
}

// VolumeFiles are the files volume operations keep: copies of backups on their way out, uploaded
// backups an interrupted restore finishes from, and the restore points a restore leaves.
type VolumeFiles interface {
	// BackupCopy creates a private file for a backup on its way to the client; the caller closes
	// it and removes it (Remove).
	BackupCopy() (*os.File, error)
	// Keep copies an uploaded backup where an interrupted restore finds it again, and returns its
	// path.
	Keep(r io.Reader) (string, error)
	// Open opens a kept backup or a restore point; Exists reports whether one is there, Size how
	// large it is; Remove removes it (a missing one is fine).
	Open(path string) (io.ReadSeekCloser, error)
	Exists(path string) bool
	Size(path string) (int64, error)
	Remove(path string) error
	// RestorePoint is where a restore keeps the previous files of vol of rel. SaveRestorePoint
	// writes it with write, replacing the last one only once the copy is complete;
	// RemoveRestorePoints removes rel's.
	RestorePoint(rel, vol string) string
	SaveRestorePoint(rel, vol string, write func(io.Writer) error) (string, error)
	RemoveRestorePoints(rel string) error
	// FreeSpace is how many bytes can still be written where these files are kept, Where.
	FreeSpace() (uint64, error)
	Where() string
}

// Files are the file ports as the composition root wires them.
type Files struct {
	Keys            KeyStore
	Releases        ReleaseFiles
	Gateway         GatewayFiles
	GatewaySettings GatewaySettings
	Volumes         VolumeFiles
}
