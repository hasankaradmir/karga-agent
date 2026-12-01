package releases

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hasankaradmir/karga-agent/internal/adapters/filestore"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
)

func TestOperationsRecordNoSecret(t *testing.T) {
	inner, err := filestore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := maskingStore{inner, func(v string) string { return strings.ReplaceAll(v, "hunter2", "<redacted>") }}
	ctx := context.Background()
	operation := release.Operation{Release: "db", Type: release.OpInstall, Revision: 1, Status: release.OperationRunning, StartedAt: time.Now()}
	id, err := s.BeginOperation(ctx, operation, nil)
	if err != nil {
		t.Fatal(err)
	}
	operation.ID = id
	if err := s.SaveOperationSteps(ctx, "db", id, []release.Step{{Kind: "Workload", Name: "db", Error: "start: password hunter2 refused"}}); err != nil {
		t.Fatal(err)
	}
	operation.Status, operation.Error = release.OperationFailed, "connect with hunter2: refused"
	operation.Steps = []release.Step{{Kind: "Workload", Name: "db", Error: "hunter2"}}
	if err := s.FinishOperation(ctx, operation); err != nil {
		t.Fatal(err)
	}
	operations, err := inner.ListOperations(ctx, "db", 0, 10)
	if err != nil || len(operations) != 1 {
		t.Fatalf("operations: %v %v", operations, err)
	}
	if got := operations[0].Error + operations[0].Steps[0].Error; strings.Contains(got, "hunter2") {
		t.Fatalf("a secret was recorded: %q", got)
	}
}
