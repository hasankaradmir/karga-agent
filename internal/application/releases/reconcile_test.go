package releases

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hasankaradmir/karga-agent/internal/domain/release"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

func actionsOf(result *ReconcileResult) string {
	var out []string
	for _, a := range result.Actions {
		out = append(out, a.Action+":"+string(a.Kind)+"/"+a.Name+":"+string(a.Status))
	}
	return strings.Join(out, ",")
}

func TestReconcileRepairs(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	must[*Result](t)(e.install())
	reconcile := func() *ReconcileResult {
		t.Helper()
		return must[*ReconcileResult](t)(e.svc.Repairs.Repair(ctx, "cache", true))
	}
	if result := reconcile(); len(result.Actions) != 0 || result.Skipped != "" {
		t.Fatalf("nothing to do: %+v", result)
	}

	// A removed container is created again from the current revision, without a new revision.
	if err := e.rt.DeleteWorkload(ctx, e.rt.Name("cache-redis")); err != nil {
		t.Fatal(err)
	}
	if result := reconcile(); !strings.Contains(actionsOf(result), "create:Workload/redis:done") || e.rt.Workload("cache-redis") == nil {
		t.Fatalf("missing container: %s", actionsOf(result))
	}
	if current := e.release(); current.CurrentRevision != 1 || current.Status != release.StatusDeployed {
		t.Fatalf("reconcile changed the release: %+v", current)
	}

	// A container stopped outside karga is started; an unhealthy one restarted.
	if err := e.rt.StopWorkload(ctx, e.rt.Name("cache-redis"), 0); err != nil {
		t.Fatal(err)
	}
	if result := reconcile(); actionsOf(result) != "start:Workload/redis:done" || e.rt.Workload("cache-redis").State != ports.StateRunning {
		t.Fatalf("stopped container: %s", actionsOf(result))
	}
	e.rt.Health = ports.HealthUnhealthy
	if result := reconcile(); actionsOf(result) != "restart:Workload/redis:done" {
		t.Fatalf("unhealthy container: %s", actionsOf(result))
	}
	e.rt.Health = ""

	// A container created from another spec (changed outside karga) is recreated.
	e.rt.Workload("cache-redis").Request.Labels[ports.LabelDigest] = "sha256:other"
	if result := reconcile(); !strings.Contains(actionsOf(result), "create:Workload/redis:done") {
		t.Fatalf("changed container: %s", actionsOf(result))
	}

	// A repair interrupted while the new container got ready leaves it failed; the next repair that
	// gets it running records it as applied again.
	if err := e.rt.DeleteWorkload(ctx, e.rt.Name("cache-redis")); err != nil {
		t.Fatal(err)
	}
	e.rt.Health = ports.HealthUnhealthy
	if result := reconcile(); !strings.Contains(actionsOf(result), "wait:Workload/redis:failed") {
		t.Fatalf("interrupted repair: %s", actionsOf(result))
	}
	e.rt.Health = ""
	if result := reconcile(); actionsOf(result) != "start:Workload/redis:done" {
		t.Fatalf("second repair: %s", actionsOf(result))
	}
	for _, r := range must[*StatusReport](t)(e.svc.Reads.Status(ctx, "cache")).Resources {
		if r.Kind == "Workload" && r.Desired != "applied" {
			t.Fatalf("repaired workload still %s", r.Desired)
		}
	}

	// Every repair is an event.
	operations := must[[]release.Operation](t)(e.svc.Reads.Operations(ctx, "cache", 0, 10))
	if len(operations) < 4 || operations[0].Type != ReconcileOperation {
		t.Fatalf("events: %+v", operations)
	}
	st := must[*StatusReport](t)(e.svc.Reads.Status(ctx, "cache"))
	if st.Reconcile == nil || st.Reconcile.Status != string(release.OperationSucceeded) {
		t.Fatalf("status: %+v", st.Reconcile)
	}
}

// A Volume missing in the runtime (removed, or a state restored on another host) is not created
// empty by a repair: its files are gone, and its workloads would start on nothing. The repair fails
// and says how to go on; --empty-volumes creates it.
func TestReconcileDoesNotCreateAMissingVolume(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	must[*Result](t)(e.install())
	if err := e.rt.DeleteWorkload(ctx, e.rt.Name("cache-redis")); err != nil {
		t.Fatal(err)
	}
	if err := e.rt.DeleteVolume(ctx, "cache-redis-data"); err != nil {
		t.Fatal(err)
	}
	result := must[*ReconcileResult](t)(e.svc.Repairs.Repair(ctx, "cache", true))
	if actionsOf(result) != "create:Volume/redis-data:failed" || !strings.Contains(result.Actions[0].Error, "'karga reconcile cache --empty-volumes'") {
		t.Fatalf("repair: %s %+v", actionsOf(result), result.Actions)
	}
	if _, ok := e.rt.Volumes["cache-redis-data"]; ok || e.rt.Workload("cache-redis") != nil {
		t.Fatal("the volume or its workload was created")
	}
	st := must[*StatusReport](t)(e.svc.Reads.Status(ctx, "cache"))
	if st.Reconcile == nil || st.Reconcile.Status != string(release.OperationFailed) {
		t.Fatalf("status: %+v", st.Reconcile)
	}
	result = must[*ReconcileResult](t)(e.svc.Repairs.RepairEmptyVolumes(ctx, "cache"))
	if !strings.Contains(actionsOf(result), "create:Volume/redis-data:done") || !strings.Contains(actionsOf(result), "create:Workload/redis:done") {
		t.Fatalf("--empty-volumes: %s", actionsOf(result))
	}
}

func TestReconcileLeavesAlone(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	must[*Result](t)(e.install())
	if err := e.rt.StopWorkload(ctx, e.rt.Name("cache-redis"), 0); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Repairs.Pause(ctx, "cache", true); err != nil {
		t.Fatal(err)
	}
	if result := must[*ReconcileResult](t)(e.svc.Repairs.Repair(ctx, "cache", false)); result.Skipped != "paused" || e.rt.Workload("cache-redis").State == ports.StateRunning {
		t.Fatalf("paused: %+v", result)
	}
	if err := e.svc.Repairs.Pause(ctx, "cache", false); err != nil {
		t.Fatal(err)
	}

	// A failed release is the user's to fix: no automatic rollback.
	e.rt.Health = ports.HealthUnhealthy
	if _, err := e.upgrade("image.tag=7.2"); err == nil {
		t.Fatal("expected failed upgrade")
	}
	e.rt.Health = ""
	if result := must[*ReconcileResult](t)(e.svc.Repairs.Repair(ctx, "cache", false)); !strings.Contains(result.Skipped, "failed") {
		t.Fatalf("failed release: %+v", result)
	}
}

func TestReconcileBacksOffAndGivesUp(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	must[*Result](t)(e.install())
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	e.svc.journal.Now = func() time.Time { return now }
	if err := e.rt.StopWorkload(ctx, e.rt.Name("cache-redis"), 0); err != nil {
		t.Fatal(err)
	}
	e.rt.Fail["StartWorkload:cache-redis"] = errors.New("boom")
	for i := range 5 {
		result := must[*ReconcileResult](t)(e.svc.Repairs.Repair(ctx, "cache", false))
		if actionsOf(result) != "start:Workload/redis:failed" {
			t.Fatalf("attempt %d: %s", i, actionsOf(result))
		}
		// Too early for the next attempt: backoff.
		if result := must[*ReconcileResult](t)(e.svc.Repairs.Repair(ctx, "cache", false)); len(result.Actions) != 0 {
			t.Fatalf("attempt %d retried without backoff", i)
		}
		now = now.Add(2 * time.Minute) // past the backoff (10s doubling), within the 10-minute window
	}
	now = now.Add(-time.Minute) // 5 failures in the last 9 minutes
	result := must[*ReconcileResult](t)(e.svc.Repairs.Repair(ctx, "cache", false))
	if len(result.Actions) != 0 || !strings.Contains(result.GaveUp["Workload/redis"], "boom") {
		t.Fatalf("after 5 failures: %+v", result)
	}
	// karga reconcile forgets the failures.
	delete(e.rt.Fail, "StartWorkload:cache-redis")
	if result := must[*ReconcileResult](t)(e.svc.Repairs.Repair(ctx, "cache", true)); actionsOf(result) != "start:Workload/redis:done" || result.GaveUp != nil {
		t.Fatalf("forced: %+v", result)
	}
}

// The backoff of a missing resource is its own: a proxy removed right after the workload was
// recreated is recreated at once, and only the workload removed again and again is given up on,
// by name.
func TestReconcileBacksOffPerMissingResource(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	must[*Result](t)(e.install("service.enabled=true")) // a Service: the release has a proxy too
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	e.svc.journal.Now = func() time.Time { return now }
	remove := func(base string) {
		t.Helper()
		if err := e.rt.DeleteWorkload(ctx, e.rt.Name(base)); err != nil {
			t.Fatal(err)
		}
	}
	remove("cache-redis")
	if result := must[*ReconcileResult](t)(e.svc.Repairs.Repair(ctx, "cache", false)); !strings.Contains(actionsOf(result), "create:Workload/redis:done") {
		t.Fatalf("workload: %s", actionsOf(result))
	}
	now = now.Add(15 * time.Second)
	remove("cache-karga-proxy")
	if result := must[*ReconcileResult](t)(e.svc.Repairs.Repair(ctx, "cache", false)); !strings.Contains(actionsOf(result), "create:Proxy/proxy:done") {
		t.Fatalf("proxy right after the workload: %s", actionsOf(result))
	}
	var result *ReconcileResult
	for range 20 {
		now = now.Add(15 * time.Second)
		if e.rt.Name("cache-redis") != "cache-redis" {
			remove("cache-redis")
		}
		if result = must[*ReconcileResult](t)(e.svc.Repairs.Repair(ctx, "cache", false)); len(result.GaveUp) > 0 {
			break
		}
	}
	if why := result.GaveUp["Workload/redis"]; !strings.Contains(why, "gone or stopped again within 10m0s of its last repair") || len(result.GaveUp) != 1 {
		t.Fatalf("gave up on: %+v", result.GaveUp)
	}
}

// A failed repair says when it may run again, so a loop without new events comes back.
func TestNextRepair(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	must[*Result](t)(e.install())
	if at := e.svc.Repairs.NextRepair("cache"); !at.IsZero() {
		t.Fatalf("nothing waits: %v", at)
	}
	if err := e.rt.StopWorkload(ctx, e.rt.Name("cache-redis"), 0); err != nil {
		t.Fatal(err)
	}
	e.rt.Fail = map[string]error{"StartWorkload:cache-redis": errors.New("busy")}
	now := time.Now()
	e.svc.journal.Now = func() time.Time { return now }
	must[*ReconcileResult](t)(e.svc.Repairs.Repair(ctx, "cache", false))
	if at := e.svc.Repairs.NextRepair("cache"); !at.Equal(now.Add(release.RepairFirstDelay)) {
		t.Fatalf("next repair at %v, want %v", at, now.Add(release.RepairFirstDelay))
	}
	if at := e.svc.Repairs.NextRepair("other"); !at.IsZero() {
		t.Fatalf("another release waits: %v", at)
	}
	e.rt.Fail = nil
	now = now.Add(release.RepairFirstDelay)
	must[*ReconcileResult](t)(e.svc.Repairs.Repair(ctx, "cache", false))
	if at := e.svc.Repairs.NextRepair("cache"); !at.IsZero() {
		t.Fatalf("a successful repair waits for nothing: %v", at)
	}
}

// fullDisk fails to record an operation's end while full is set.
type fullDisk struct {
	ports.StateStore
	full *bool
}

func (f fullDisk) FinishOperation(ctx context.Context, operation release.Operation) error {
	if *f.full {
		return errors.New("write operations/cache.yaml: no space left on device")
	}
	return f.StateStore.FinishOperation(ctx, operation)
}

// An operation whose end could not be written (a full disk) is not taken for interrupted once there
// is room: its end is written before the release's next operation, without --force or a restart.
func TestUnrecordedEndIsWrittenLater(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	must[*Result](t)(e.install())
	full := true
	e.svc.journal.Store = fullDisk{e.svc.journal.Store, &full}
	must[*Result](t)(e.upgrade("config.maxmemory=64mb"))
	if _, err := e.svc.journal.Store.RunningOperation(ctx, "cache"); err != nil {
		t.Fatalf("the upgrade's end was written: %v", err)
	}
	full = false
	if _, err := e.upgrade("config.maxmemory=32mb"); err != nil {
		t.Fatalf("after room came back: %v", err)
	}
	operations := must[[]release.Operation](t)(e.svc.Reads.Operations(ctx, "cache", 0, 3))
	if operations[0].Status != release.OperationSucceeded || operations[1].Status != release.OperationSucceeded || operations[1].Revision != 2 {
		t.Fatalf("operations: %+v / %+v", operations[0], operations[1])
	}
}

// Every operation's end is logged, with its status and duration; a failed one at WARN with its
// error, so failed deployments show in the journal.
func TestOperationEndIsLogged(t *testing.T) {
	e := newEnv(t)
	var buf bytes.Buffer
	e.svc.journal.Log = slog.New(slog.NewTextHandler(&buf, nil))
	must[*Result](t)(e.install())
	if out := buf.String(); !strings.Contains(out, `level=INFO msg="operation finished"`) || !strings.Contains(out, "type=install") ||
		!strings.Contains(out, "status=succeeded") || !strings.Contains(out, "duration=") {
		t.Fatalf("install:\n%s", out)
	}
	buf.Reset()
	e.rt.Health = ports.HealthUnhealthy
	if _, err := e.upgrade("image.tag=7.2"); err == nil {
		t.Fatal("expected a failed upgrade")
	}
	if out := buf.String(); !strings.Contains(out, `level=WARN msg="operation finished"`) || !strings.Contains(out, "status=failed") ||
		!strings.Contains(out, "error=") {
		t.Fatalf("failed upgrade:\n%s", out)
	}
}

// A container that stops again right after each repair is not restarted in a loop: each relapse
// within the window counts as a failure, the pauses grow, and after five karga gives up (SA-04).
func TestReconcileBacksOffACrashLoop(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	must[*Result](t)(e.install())
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	e.svc.journal.Now = func() time.Time { return now }
	starts := 0
	for range 20 {
		if err := e.rt.StopWorkload(ctx, e.rt.Name("cache-redis"), 0); err != nil {
			t.Fatal(err)
		}
		result := must[*ReconcileResult](t)(e.svc.Repairs.Repair(ctx, "cache", false))
		if actionsOf(result) == "start:Workload/redis:done" {
			starts++
		}
		if len(result.GaveUp) > 0 {
			break
		}
		now = now.Add(15 * time.Second)
	}
	result := must[*ReconcileResult](t)(e.svc.Repairs.Repair(ctx, "cache", false))
	if !strings.Contains(result.GaveUp["Workload/redis"], "gone or stopped again within 10m0s of its last repair") || starts > 6 {
		t.Fatalf("after %d starts: %+v", starts, result)
	}
	// Up for longer than the window, a later failure is repaired at once again.
	if err := e.svc.Repairs.Pause(ctx, "cache", false); err != nil { // forgets the failures, as karga resume does
		t.Fatal(err)
	}
	must[*ReconcileResult](t)(e.svc.Repairs.Repair(ctx, "cache", false))
	now = now.Add(11 * time.Minute)
	if err := e.rt.StopWorkload(ctx, e.rt.Name("cache-redis"), 0); err != nil {
		t.Fatal(err)
	}
	if result := must[*ReconcileResult](t)(e.svc.Repairs.Repair(ctx, "cache", false)); actionsOf(result) != "start:Workload/redis:done" {
		t.Fatalf("later failure: %s", actionsOf(result))
	}
}

// The status of a release installed again shows its own repairs, not those of the release the name
// had before: the operations stay after an uninstall, for karga events (B6).
func TestStatusShowsOnlyThisInstallsRepairs(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	must[*Result](t)(e.install())
	if err := e.rt.StopWorkload(ctx, e.rt.Name("cache-redis"), 0); err != nil {
		t.Fatal(err)
	}
	must[*ReconcileResult](t)(e.svc.Repairs.Repair(ctx, "cache", true))
	if st := must[*StatusReport](t)(e.svc.Reads.Status(ctx, "cache")); st.Reconcile.Last.IsZero() {
		t.Fatal("the repair is not shown")
	}
	if _, err := e.svc.Lifecycle.Uninstall(ctx, UninstallRequest{Name: "cache"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond) // the new release is created after the old one's operations
	must[*Result](t)(e.install())
	if st := must[*StatusReport](t)(e.svc.Reads.Status(ctx, "cache")); !st.Reconcile.Last.IsZero() {
		t.Fatalf("the old release's repair is shown: %+v", st.Reconcile)
	}
	if operations := must[[]release.Operation](t)(e.svc.Reads.Operations(ctx, "cache", 0, 10)); len(operations) < 4 {
		t.Fatalf("the old operations went: %d", len(operations))
	}
}

// TestRepairPullHasATimeout: a repair whose image pull does not end gives up after
// repairPullTimeout, so the loop goes on with the other releases (SA-11).
// A one-step repair (a start, a restart, a gateway sync) has a deadline too: a daemon that does
// not answer must not hold up the loop, which repairs one release at a time.
func TestRepairStepHasATimeout(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	must[*Result](t)(e.install())
	if err := e.rt.StopWorkload(ctx, e.rt.Name("cache-redis"), 0); err != nil {
		t.Fatal(err)
	}
	e.rt.SetHangStarts(true)
	defer func(d time.Duration) { repairTimeout = d }(repairTimeout)
	repairTimeout = 50 * time.Millisecond
	done := make(chan *ReconcileResult, 1)
	go func() {
		result, _ := e.svc.Repairs.Repair(ctx, "cache", true)
		done <- result
	}()
	select {
	case result := <-done:
		if result == nil || actionsOf(result) != "start:Workload/redis:failed" {
			t.Fatalf("repair: %+v; want a start that gave up", result)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the repair waits for the start")
	}
}

func TestRepairPullHasATimeout(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	must[*Result](t)(e.install())
	if err := e.rt.DeleteWorkload(ctx, e.rt.Name("cache-redis")); err != nil {
		t.Fatal(err)
	}
	clear(e.rt.Images) // the repair has to pull
	e.rt.SetHangPulls(true)
	defer func(d time.Duration) { repairPullTimeout = d }(repairPullTimeout)
	repairPullTimeout = 50 * time.Millisecond
	done := make(chan error, 1)
	go func() {
		_, err := e.svc.Repairs.Repair(ctx, "cache", true)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil || e.rt.Workload("cache-redis") != nil {
			t.Fatalf("repair: %v, container %v; want a pull that gave up", err, e.rt.Workload("cache-redis"))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the repair waits for the pull")
	}
}

// A repaired workload is created from the current revision, whose alias the proxy may not route to
// yet: an upgrade that left the workload as it was (a Service changed) kept the proxy on the old
// revision's alias. The proxy is pointed at the new container once it runs, not after its health
// check: it is the only one, and traffic went nowhere for the whole wait.
func TestRepairRoutesTheProxyOnceTheWorkloadRuns(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	must[*Result](t)(e.install("service.enabled=true"))
	must[*Result](t)(e.upgrade("service.enabled=true", "service.port=6380")) // revision 2; redis keeps r1
	cds := filepath.Join(e.home, "proxies", "cache", "cds.yaml")
	if data, _ := os.ReadFile(cds); !strings.Contains(string(data), "karga-redis-r1") {
		t.Fatalf("before the repair the proxy routes to: %s", data)
	}
	if err := e.rt.DeleteWorkload(ctx, e.rt.Name("cache-redis")); err != nil {
		t.Fatal(err)
	}
	e.rt.Health = ports.HealthStarting // the new container is not ready during the repair
	defer func(d time.Duration) { repairTimeout = d }(repairTimeout)
	repairTimeout = time.Second
	routed := make(chan bool, 1)
	done := make(chan struct{})
	go func() {
		defer close(routed)
		for {
			if data, _ := os.ReadFile(cds); strings.Contains(string(data), "karga-redis-r2") {
				routed <- true
				return
			}
			select {
			case <-done:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()
	_, _ = e.svc.Repairs.Repair(ctx, "cache", true)
	close(done)
	if !<-routed {
		data, _ := os.ReadFile(cds)
		t.Fatalf("the proxy did not route to the new container while it got ready: %s", data)
	}
}
