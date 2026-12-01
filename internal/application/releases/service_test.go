package releases

import (
	"reflect"
	"slices"
	"testing"

	"github.com/hasankaradmir/karga-agent/internal/application/recovery"
	"github.com/hasankaradmir/karga-agent/internal/application/repairs"
)

// Each use case offers its own operations only: nothing of the journal, the deployment steps or
// another use case reaches callers through it.
func TestUseCasesExposeOnlyTheirOperations(t *testing.T) {
	for useCase, want := range map[any][]string{
		&Lifecycle{}:         {"Install", "Rollback", "Uninstall", "Upgrade"},
		&repairs.Repairs{}:   {"NextRepair", "Pause", "Repair", "RepairEmptyVolumes"},
		&recovery.Recovery{}: {"Resume"},
		&Reads{}:             {"Diff", "History", "List", "Manifest", "Notes", "Operations", "Resources", "Status", "Values"},
		&Containers{}:        {"Exec", "Logs"},
		&Service{}:           {"RegisterSecrets", "Watch"},
	} {
		typ := reflect.TypeOf(useCase)
		var got []string
		for i := range typ.NumMethod() {
			got = append(got, typ.Method(i).Name)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s offers %v, want %v", typ.Elem().Name(), got, want)
		}
	}
}
