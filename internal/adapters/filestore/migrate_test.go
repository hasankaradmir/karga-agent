package filestore

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/hasankaradmir/karga-server/internal/domain/release"
)

// A format 1 state (every operation of a release in one file) is converted at Open: each operation
// to its own file, the running one marked; a conversion stopped half way runs again.
func TestMigrateOperationsPerFile(t *testing.T) {
	home := t.TempDir()
	state := filepath.Join(home, "state")
	write := func(name, data string) {
		t.Helper()
		p := filepath.Join(state, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("version.yaml", "version: 1\n")
	write("next-operation.yaml", "id: 4\n")
	write("operations/web.yaml", "---\nid: 1\nrelease: web\ntype: install\nrevision: 1\nstatus: succeeded\nsteps: []\nstartedAt: 2026-11-01T10:00:00Z\n"+
		"---\nid: 3\nrelease: web\ntype: upgrade\nrevision: 2\nstatus: running\nactor: alice\nsteps:\n  - {kind: Workload, name: redis, action: update, status: done}\nstartedAt: 2026-11-02T10:00:00Z\n")
	write("operations/db.yaml", "---\nid: 2\nrelease: db\ntype: install\nrevision: 1\nstatus: failed\nerror: boom\nsteps: []\nstartedAt: 2026-11-01T11:00:00Z\nfinishedAt: 2026-11-01T11:01:00Z\n")
	write("releases/web/release.yaml", "name: web\nstatus: upgrading\ncurrentRevision: 1\n")
	write("releases/db/release.yaml", "name: db\nstatus: failed\n")
	// Stopped half way: db's operation was written, its old file not removed yet.
	write("operations/db/2.yaml", "id: 2\nrelease: db\ntype: install\nrevision: 1\nstatus: failed\nerror: boom\nsteps: []\nstartedAt: 2026-11-01T11:00:00Z\n")

	for range 2 { // the second Open finds format 2 and changes nothing
		s, err := Open(home)
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		running, err := s.RunningOperation(ctx, "web")
		if err != nil || running.ID != 3 || running.Actor != "alice" || len(running.Steps) != 1 || running.Steps[0].Status != release.StepDone {
			t.Fatalf("web's running operation: %+v %v", running, err)
		}
		all, err := s.ListOperations(ctx, "", 0, 0)
		all = slices.DeleteFunc(all, func(o release.Operation) bool { return o.ID > 3 }) // this test's own
		if err != nil || len(all) != 3 || all[0].ID != 3 || all[1].ID != 2 || all[1].Error != "boom" || all[2].ID != 1 {
			t.Fatalf("operations: %+v %v", all, err)
		}
		for _, old := range []string{"operations/web.yaml", "operations/db.yaml"} {
			if _, err := os.Stat(filepath.Join(state, old)); !os.IsNotExist(err) {
				t.Fatalf("%s still there: %v", old, err)
			}
		}
		if data, _ := os.ReadFile(filepath.Join(state, "version.yaml")); string(data) != "version: 2\n" {
			t.Fatalf("version: %q", data)
		}
		id, err := s.BeginOperation(ctx, release.Operation{Release: "db", Type: "upgrade"}, nil)
		if err != nil || id < 4 {
			t.Fatalf("next operation: %d %v", id, err)
		}
		if err := s.FinishOperation(ctx, release.Operation{ID: id, Release: "db", Status: release.OperationSucceeded}); err != nil {
			t.Fatal(err)
		}
	}
}

// The operations of a release that is gone stay for keepDeletedFor after the newest one ended.
func TestOperationsOfAGoneReleaseArePruned(t *testing.T) {
	home := t.TempDir()
	s, err := Open(home)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, rel := range []string{"old", "recent", "kept"} {
		id, err := s.BeginOperation(ctx, release.Operation{Release: rel, Type: "install"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.FinishOperation(ctx, release.Operation{ID: id, Release: rel, Status: release.OperationSucceeded}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SaveRelease(ctx, release.Release{Name: "kept", Status: release.StatusDeployed}); err != nil {
		t.Fatal(err)
	}
	if err := s.pruneGone(time.Now().Add(keepDeletedFor / 2)); err != nil {
		t.Fatal(err)
	}
	if all, _ := s.ListOperations(ctx, "", 0, 0); len(all) != 3 {
		t.Fatalf("pruned too early: %+v", all)
	}
	if err := s.pruneGone(time.Now().Add(keepDeletedFor + time.Hour)); err != nil {
		t.Fatal(err)
	}
	all, _ := s.ListOperations(ctx, "", 0, 0)
	if len(all) != 1 || all[0].Release != "kept" {
		t.Fatalf("after %s: %+v", keepDeletedFor, all)
	}
}

// A running operation is found however many operations came after it, of any release: only the
// markers are read.
func TestRunningOperationsAmongMany(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	if _, err := s.BeginOperation(ctx, release.Operation{Release: "gone", Type: "uninstall"}, nil); err != nil {
		t.Fatal(err)
	}
	for i := range 60 {
		rel := []string{"a", "b", "c", "d", "e", "f"}[i%6]
		id, err := s.BeginOperation(ctx, release.Operation{Release: rel, Type: "reconcile"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.FinishOperation(ctx, release.Operation{ID: id, Release: rel, Status: release.OperationSucceeded}); err != nil {
			t.Fatal(err)
		}
	}
	ops, err := s.RunningOperations(ctx)
	if err != nil || len(ops) != 1 || ops[0].Release != "gone" {
		t.Fatalf("running: %+v %v", ops, err)
	}
}
