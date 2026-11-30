package homefs

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/hasankaradmir/karga-server/internal/fsutil"
	homedir "github.com/hasankaradmir/karga-server/internal/home"
	"github.com/hasankaradmir/karga-server/internal/ports"
)

// Volumes are the files of volume operations under a KARGA_HOME (ports.VolumeFiles).
type Volumes struct{ Home string }

var _ ports.VolumeFiles = Volumes{}

func (f Volumes) layout() homedir.Layout { return homedir.Layout(f.Home) }

// BackupCopy creates a private file under tmp for a backup on its way to the client.
func (f Volumes) BackupCopy() (*os.File, error) {
	dir := f.layout().Tmp()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return os.CreateTemp(dir, "karga-backup-")
}

// Keep copies an uploaded backup to KARGA_HOME/restores, so a restore can be finished from it.
func (f Volumes) Keep(r io.Reader) (string, error) {
	dir := f.layout().Restores()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	file, err := os.CreateTemp(dir, "restore-*.tar.gz")
	if err != nil {
		return "", err
	}
	_, err = io.Copy(file, r)
	err = errors.Join(err, file.Sync(), file.Close())
	if err != nil {
		_ = os.Remove(file.Name())
		return "", fmt.Errorf("keeping the backup: %w", err)
	}
	return file.Name(), nil
}

// Open opens a kept backup or a restore point.
func (Volumes) Open(path string) (io.ReadSeekCloser, error) { return os.Open(path) }

// Exists reports whether path is there.
func (Volumes) Exists(path string) bool { _, err := os.Stat(path); return err == nil }

// Size is how large path is.
func (Volumes) Size(path string) (int64, error) {
	st, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

// Remove removes path; a missing one is fine.
func (Volumes) Remove(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// RestorePoint is where a restore keeps vol's previous files.
func (f Volumes) RestorePoint(rel, vol string) string {
	return filepath.Join(f.layout().RestorePoints(rel), vol+".tar.gz")
}

// SaveRestorePoint writes the restore point of vol of rel with write, replacing the last one only
// once the copy is complete.
func (f Volumes) SaveRestorePoint(rel, vol string, write func(io.Writer) error) (string, error) {
	dst := f.RestorePoint(rel, vol)
	if err := fsutil.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return "", err
	}
	file, err := os.OpenFile(dst+".tmp", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	err = write(file)
	err = errors.Join(err, file.Sync(), file.Close())
	if err == nil {
		err = os.Rename(dst+".tmp", dst)
	}
	if err != nil {
		_ = os.Remove(dst + ".tmp")
		if errors.Is(err, syscall.ENOSPC) {
			return "", fmt.Errorf("not enough space under %s for a restore point: free some, or restore with --no-restore-point: %w", f.Home, err)
		}
		return "", fmt.Errorf("restore point: %w", err)
	}
	return dst, nil
}

// RemoveRestorePoints removes the restore points of rel's volumes.
func (f Volumes) RemoveRestorePoints(rel string) error {
	return os.RemoveAll(f.layout().RestorePoints(rel))
}

// FreeSpace is how many bytes an unprivileged user can still write under KARGA_HOME.
func (f Volumes) FreeSpace() (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(f.Home, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil //nolint:gosec // Bsize is positive
}

// Where is KARGA_HOME.
func (f Volumes) Where() string { return f.Home }
