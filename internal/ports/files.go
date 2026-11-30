package ports

import (
	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-server/internal/domain/planning"
)

// The files karga-server keeps under KARGA_HOME besides the state, one narrow port per user. The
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
	// Materialize writes the Configs and Secrets of rs for revision of rel and returns the directory
	// of each, for bind mounting. Directories are updated in place, never removed and recreated:
	// running containers keep the directory they mounted. Changed files are replaced atomically;
	// files and resources rs no longer has are removed.
	Materialize(rel string, revision int, rs []resource.Resource) (map[planning.Key]string, error)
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
