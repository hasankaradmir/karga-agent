package homefs

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/hasankaradmir/karga-server/internal/fsutil"
	homedir "github.com/hasankaradmir/karga-server/internal/home"
	"github.com/hasankaradmir/karga-server/internal/ports"
)

// Keys is the state key of a KARGA_HOME (ports.KeyStore).
type Keys struct{ Home string }

var _ ports.KeyStore = Keys{}

// Key reads $KARGA_HOME/state.key, the digest key, creating it (32 random bytes, 0600) on first use.
// Losing it only means secrets are re-applied once.
func (f Keys) Key() ([]byte, error) {
	path := homedir.Layout(f.Home).StateKey()
	key, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		key = make([]byte, 32)
		if _, err = rand.Read(key); err == nil {
			err = writeNewFile(path, key)
			if errors.Is(err, os.ErrExist) { // created meanwhile
				key, err = os.ReadFile(path)
			}
		}
	}
	if err == nil && len(key) < 16 {
		err = fmt.Errorf("%s is too short; remove it to create a new key", path)
	}
	if err != nil {
		return nil, fmt.Errorf("state key: %w", err)
	}
	return key, nil
}

// writeNewFile creates path with data atomically: the data is written to a temporary file that is
// then linked into place, so a concurrent reader never sees it half written. It fails with
// os.ErrExist when path exists.
func writeNewFile(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	// On disk before it is linked: after a power loss the file is whole or absent, never empty.
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Link(tmp.Name(), path); err != nil {
		return err
	}
	return fsutil.SyncDir(filepath.Dir(path))
}
