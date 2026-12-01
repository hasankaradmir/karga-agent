package secrets

import (
	"context"

	"github.com/hasankaradmir/karga-agent/internal/domain/release"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// MaskingStore is a state store that masks secret values in what operations record: their error
// and their steps' errors carry the messages of whatever failed, which may quote a secret.
type MaskingStore struct {
	ports.StateStore
	mask func(string) string
}

// Masking returns store with mask applied to what operations record.
func Masking(store ports.StateStore, mask func(string) string) MaskingStore {
	return MaskingStore{store, mask}
}

func (ms MaskingStore) masked(operation release.Operation) release.Operation {
	operation.Error = ms.mask(operation.Error)
	operation.Steps = ms.steps(operation.Steps)
	return operation
}

func (ms MaskingStore) steps(steps []release.Step) []release.Step {
	out := make([]release.Step, len(steps))
	for i, s := range steps {
		s.Error = ms.mask(s.Error)
		out[i] = s
	}
	return out
}

func (ms MaskingStore) BeginOperation(ctx context.Context, operation release.Operation, onRunning func(*release.Operation) error) (int64, error) {
	return ms.StateStore.BeginOperation(ctx, ms.masked(operation), onRunning)
}

func (ms MaskingStore) FinishOperation(ctx context.Context, operation release.Operation) error {
	return ms.StateStore.FinishOperation(ctx, ms.masked(operation))
}

func (ms MaskingStore) SaveOperationSteps(ctx context.Context, releaseName string, id int64, steps []release.Step) error {
	return ms.StateStore.SaveOperationSteps(ctx, releaseName, id, ms.steps(steps))
}

func (ms MaskingStore) InTx(ctx context.Context, fn func(ports.StateStore) error) error {
	return ms.StateStore.InTx(ctx, func(tx ports.StateStore) error { return fn(MaskingStore{tx, ms.mask}) })
}
