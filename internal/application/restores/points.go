// Restore points: the files a restore replaced, kept so that an undo-restore can put them back.

package restores

import (
	"context"
	"fmt"
	"io"

	"github.com/hasankaradmir/karga-agent/internal/application/backups"
	"github.com/hasankaradmir/karga-agent/internal/domain/mounts"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// RestorePointStep marks, in a restore's steps, that its restore point was kept.
const RestorePointStep = "restore-point"

// roomForRestorePoint refuses a restore whose restore point (about as large as the backup) would not
// fit under KARGA_HOME.
func (s *Service) roomForRestorePoint(from string) error {
	size, err := s.files.Size(from)
	if err != nil {
		return err
	}
	need := uint64(size) + uint64(size)/10 //nolint:gosec // a file size is not negative
	free, err := s.FreeSpace()
	if err != nil {
		return err
	}
	if free < need {
		return fmt.Errorf("not enough space under %s for a restore point (%d MB free, about %d MB needed): free some, or restore with --no-restore-point: %w",
			s.files.Where(), free>>20, need>>20, ports.ErrInvalid)
	}
	return nil
}

// saveRestorePoint copies the volume, through src, to its restore point, replacing the last one only
// once the copy is complete.
func (s *Service) saveRestorePoint(ctx context.Context, in restoreInput, src mounts.Mounter) (string, error) {
	return s.files.SaveRestorePoint(in.Release, in.Volume, func(w io.Writer) error {
		return backups.Write(ctx, s.runtime, s.journal.Now, in.Release, in.Volume, src, w)
	})
}
