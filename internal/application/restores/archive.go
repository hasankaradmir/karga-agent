// Reading a backup into a volume.

package restores

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/hasankaradmir/karga-agent/internal/application/backups"
	"github.com/hasankaradmir/karga-agent/internal/domain/mounts"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// checkBackup refuses a file that is not a karga volume backup, or one of another volume without Force.
func (s *Service) checkBackup(in restoreInput) error {
	f, err := s.files.Open(in.From)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	// Read to the end before the volume is emptied: a file cut short fails its gzip check here.
	if gz, err := gzip.NewReader(f); err == nil {
		_, err = io.Copy(io.Discard, gz)
		if err != nil {
			return fmt.Errorf("%s is cut short or damaged: %w: %w", in.Name, ports.ErrInvalid, err)
		}
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	man, _, err := backups.Open(f, in.Name)
	if err != nil {
		return err
	}
	if (man.Release != in.Release || man.Volume != in.Volume) && !in.Force {
		return fmt.Errorf("%s is a backup of volume %q of release %s; use --from-other-volume to restore it into %q of %s: %w",
			in.Name, man.Volume, man.Release, in.Volume, in.Release, ports.ErrInvalid)
	}
	return nil
}

// importBackup writes the backup's files into the volume, through dst (stopped or created). It
// writes at the mount itself, not its parent: that works with a read-only root filesystem too.
func (s *Service) importBackup(ctx context.Context, in restoreInput, dst mounts.Mounter) error {
	f, err := s.files.Open(in.From)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	_, tr, err := backups.Open(f, in.Name)
	if err != nil {
		return err
	}
	pr, pw := io.Pipe()
	converted := make(chan struct{})
	// The conversion ends before this returns, even if the import stopped reading early.
	defer func() { _ = pr.Close(); <-converted }()
	go func() {
		defer close(converted)
		tw := tar.NewWriter(pw)
		err := backups.Extract(tr, tw)
		if err == nil {
			err = tw.Close()
		}
		pw.CloseWithError(err)
	}()
	if err := s.runtime.ImportPath(ctx, dst.Runtime, dst.Path, pr); err != nil {
		_ = pr.CloseWithError(err)
		return err
	}
	return nil
}

// errWrite marks a restore that failed changing the volume: it did not restore anything to report.
var errWrite = errors.New("writing the backup failed")
