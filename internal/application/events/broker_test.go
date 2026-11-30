package events

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/hasankaradmir/karga-server/internal/adapters/filestore"
	"github.com/hasankaradmir/karga-server/internal/domain/release"
	"github.com/hasankaradmir/karga-server/internal/ports"
)

type fixture struct {
	t     *testing.T
	b     *Broker
	store ports.StateStore
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	fs, err := filestore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fs.Close() })
	b := &Broker{}
	return &fixture{t: t, b: b, store: Publishing(fs, b)}
}

func (f *fixture) begin(rel string) release.Operation {
	f.t.Helper()
	op := release.Operation{Release: rel, Type: "install", Revision: 1, StartedAt: time.Now()}
	id, err := f.store.BeginOperation(context.Background(), op, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	op.ID, op.Status = id, release.OperationRunning
	return op
}

func (f *fixture) finish(op release.Operation) {
	f.t.Helper()
	if err := op.Succeed(); err != nil {
		f.t.Fatal(err)
	}
	if err := f.store.FinishOperation(context.Background(), op); err != nil {
		f.t.Fatal(err)
	}
}

// watch runs Watch until stop, collecting "id status" in the order sent.
func (f *fixture) watch(rel string) (got func() []string, stop func()) {
	var mu sync.Mutex
	var seen []string
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- f.b.Watch(ctx, rel, 0, f.store.ListOperations, func(op release.Operation) error {
			mu.Lock()
			defer mu.Unlock()
			seen = append(seen, key(op))
			return nil
		})
	}()
	waitFor(f.t, func() bool { return f.b.Watchers() == 1 })
	return func() []string {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(seen)
		}, func() {
			cancel()
			if err := <-done; err != nil {
				f.t.Fatal(err)
			}
		}
}

func key(op release.Operation) string {
	return op.Release + "#" + strconv.FormatInt(op.ID, 10) + " " + string(op.Status)
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for range 5000 {
		if ok() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("timed out")
}

// A watcher gets what was there, then each operation once as it begins and once as it ends, at once.
func TestWatchSendsEachOperationAsRecorded(t *testing.T) {
	f := newFixture(t)
	f.finish(f.begin("a"))
	running := f.begin("b")
	got, stop := f.watch("")
	c := f.begin("a")
	f.finish(running)
	f.finish(c)
	want := []string{"a#1 succeeded", "b#2 running", "a#3 running", "b#2 succeeded", "a#3 succeeded"}
	waitFor(t, func() bool { return len(got()) == len(want) })
	stop()
	if !slices.Equal(got(), want) {
		t.Fatalf("got %v, want %v", got(), want)
	}
	if n := f.b.Watchers(); n != 0 {
		t.Fatalf("%d watchers left", n)
	}
}

// Operations recorded while the first read runs come once each, whichever way they arrive.
func TestWatchFirstReadRace(t *testing.T) {
	f := newFixture(t)
	for range 10 {
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 5 {
				f.finish(f.begin("r"))
			}
		}()
		got, stop := f.watch("r")
		wg.Wait()
		ops, err := f.store.ListOperations(context.Background(), "r", 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		last := key(ops[0])
		waitFor(t, func() bool { g := got(); return len(g) > 0 && g[len(g)-1] == last })
		stop()
		seen := map[string]int{}
		for _, k := range got() {
			if seen[k]++; seen[k] > 1 {
				t.Fatalf("%s sent twice: %v", k, got())
			}
		}
	}
}

// A watcher of one release sees only its operations.
func TestWatchOneRelease(t *testing.T) {
	f := newFixture(t)
	got, stop := f.watch("a")
	f.finish(f.begin("b"))
	a := f.begin("a")
	waitFor(t, func() bool { return len(got()) == 1 })
	stop()
	if g := got(); g[0] != key(a) {
		t.Fatalf("got %v", g)
	}
}

// A watcher that does not keep up never holds up Publish (nor the operations that publish); it
// reads what it missed from the state, so it still gets every operation.
func TestSlowWatcherCatchesUpFromTheState(t *testing.T) {
	defer func(n int) { buffer = n }(buffer)
	buffer = 8
	f := newFixture(t)
	stuck := make(chan struct{})
	var mu sync.Mutex
	sent := map[int64]bool{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = f.b.Watch(ctx, "", 0, f.store.ListOperations, func(op release.Operation) error {
			if op.ID == 1 {
				<-stuck
			}
			mu.Lock()
			sent[op.ID] = true
			mu.Unlock()
			return nil
		})
	}()
	waitFor(t, func() bool { return f.b.Watchers() == 1 })
	n := buffer + 20 // more than fit in its buffer
	start := time.Now()
	for i := range n {
		f.begin("r" + strconv.Itoa(i))
	}
	if d := time.Since(start); d > 30*time.Second {
		t.Fatalf("recording waited for the watcher: %s", d)
	}
	close(stuck)
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(sent) == n })
}

// An operation a new one aborts (--force on an interrupted one) is published, aborted, before it.
func TestAbortedByBeginIsPublished(t *testing.T) {
	f := newFixture(t)
	old := f.begin("r")
	got, stop := f.watch("r")
	op := release.Operation{Release: "r", Type: "upgrade", Revision: 2, StartedAt: time.Now()}
	if _, err := f.store.BeginOperation(context.Background(), op, func(running *release.Operation) error {
		return running.Abort("")
	}); err != nil {
		t.Fatal(err)
	}
	want := []string{key(old), "r#1 aborted", "r#2 running"}
	waitFor(t, func() bool { return len(got()) == len(want) })
	stop()
	if !slices.Equal(got(), want) {
		t.Fatalf("got %v, want %v", got(), want)
	}
}

type failingFinish struct{ ports.StateStore }

func (failingFinish) FinishOperation(context.Context, release.Operation) error {
	return errors.New("no space left on device")
}

// An end the state could not record is not published: it is published when it is recorded.
func TestUnrecordedEndIsNotPublished(t *testing.T) {
	fs, err := filestore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fs.Close() }()
	b := &Broker{}
	s := b.subscribe("")
	defer b.unsubscribe(s)
	store := Publishing(failingFinish{fs}, b)
	if err := store.FinishOperation(context.Background(), release.Operation{ID: 1, Release: "r", Status: release.OperationSucceeded}); err == nil {
		t.Fatal("no error")
	}
	select {
	case op := <-s.ch:
		t.Fatalf("published: %+v", op)
	default:
	}
}
