package socketapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/hasankaradmir/karga-sdk/api"

	"github.com/hasankaradmir/karga-server/internal/application/gatewaysettings"
	"github.com/hasankaradmir/karga-server/internal/application/releases"
	"github.com/hasankaradmir/karga-server/internal/ports"
)

// The service's errors reach the client with their kind and reason.
func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		err    error
		want   error
		reason api.Reason
	}{
		{fmt.Errorf("x: %w", ports.ErrNotFound), api.ErrNotFound, ""},
		{fmt.Errorf("x: %w", ports.ErrInvalid), api.ErrInvalid, ""},
		{fmt.Errorf("x: %w: %w: risk", ports.ErrInvalid, gatewaysettings.ErrNeedsConfirmation), api.ErrInvalid, api.ReasonNeedsConfirmation},
		{fmt.Errorf("pull: %w", ports.ErrImageNotFound), api.ErrNotFound, ""},
		{releases.ErrLocked, api.ErrConflict, api.ReasonLocked},
		{releases.ErrInterrupted, api.ErrConflict, api.ReasonInterrupted},
		{releases.ErrExists, api.ErrConflict, api.ReasonExists},
		{ports.ErrPortInUse, api.ErrConflict, api.ReasonPortInUse},
		{ports.ErrConflict, api.ErrConflict, ""},
		{fmt.Errorf("list: %w", ports.ErrUnavailable), api.ErrUnavailable, ""},
		{fmt.Errorf("create: %w", ports.ErrPermission), api.ErrPermission, ""},
		{errors.New("anything else"), nil, ""},
	} {
		got := classify(tc.err)
		if !errors.Is(got, tc.want) || (tc.want == nil && got != nil) || api.ReasonOf(got) != tc.reason {
			t.Errorf("classify(%v) = %v %q, want %v %q", tc.err, got, api.ReasonOf(got), tc.want, tc.reason)
		}
	}
}

// An empty list goes out as [], not null: clients range over it.
func TestWireAllEmpty(t *testing.T) {
	for _, in := range [][]int{nil, {}} {
		b, err := json.Marshal(wireAllEmpty(in, func(int) int { return 0 }))
		if err != nil || string(b) != "[]" {
			t.Fatalf("%v: %s %v", in, b, err)
		}
	}
	if got := wireAllEmpty([]int{1, 2}, func(i int) int { return i * 10 }); len(got) != 2 || got[1] != 20 {
		t.Fatalf("%v", got)
	}
}
