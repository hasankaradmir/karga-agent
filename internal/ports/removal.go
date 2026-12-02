package ports

import (
	"context"
	"errors"
	"time"
)

// Remover is what removing karga's workloads needs of a container runtime.
type Remover interface {
	GetWorkload(ctx context.Context, name string) (WorkloadStatus, error)
	StopWorkload(ctx context.Context, name string, timeout time.Duration) error
	DeleteWorkload(ctx context.Context, name string) error
	DeleteVolume(ctx context.Context, name string) error
}

// RemoveWorkload stops a container gracefully and deletes it with its anonymous volumes; a missing
// one is fine.
func RemoveWorkload(ctx context.Context, rt Remover, name string) error {
	if err := rt.StopWorkload(ctx, name, 0); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	return DeleteWorkload(ctx, rt, name)
}

// DeleteWorkload deletes a container for good, with the anonymous volumes the runtime made for its
// image's VOLUME paths (nothing else can use them); a missing one is fine.
func DeleteWorkload(ctx context.Context, rt Remover, name string) error {
	st, err := rt.GetWorkload(ctx, name)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := rt.DeleteWorkload(ctx, name); err != nil {
		return err
	}
	var errs []error
	for _, m := range st.AnonymousVolumes {
		errs = append(errs, rt.DeleteVolume(ctx, m.Source))
	}
	return errors.Join(errs...)
}
