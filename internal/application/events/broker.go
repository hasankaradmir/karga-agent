// Package events hands the operations the state records to the clients watching them (karga events
// -f) as they are recorded, instead of each client reading the state over and over.
package events

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hasankaradmir/karga-agent/internal/domain/release"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// buffer is how many operations a watcher may be behind before it reads what it missed from the
// state instead.
var buffer = 256

// maxResync bounds what a watcher that fell behind reads from the state at once.
const maxResync = 10000

// Broker hands each operation the state records to the watchers of its release. Publish never
// waits for a watcher.
type Broker struct {
	mu   sync.Mutex
	subs map[*sub]struct{}
}

type sub struct {
	rel string // "": every release
	ch  chan release.Operation
	// behind is set when an operation did not fit in ch; wake then tells the watcher.
	behind atomic.Bool
	wake   chan struct{}
}

func (b *Broker) subscribe(rel string) *sub {
	s := &sub{rel: rel, ch: make(chan release.Operation, buffer), wake: make(chan struct{}, 1)}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.subs == nil {
		b.subs = map[*sub]struct{}{}
	}
	b.subs[s] = struct{}{}
	return s
}

func (b *Broker) unsubscribe(s *sub) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.subs, s)
}

// Watchers is how many watchers there are.
func (b *Broker) Watchers() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.subs)
}

// Publish hands op, as recorded, to the watchers of its release. One whose buffer is full is marked
// behind: it reads what it missed from the state.
func (b *Broker) Publish(op release.Operation) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for s := range b.subs {
		if s.rel != "" && s.rel != op.Release {
			continue
		}
		select {
		case s.ch <- op:
		default:
			s.behind.Store(true)
			select {
			case s.wake <- struct{}{}:
			default:
			}
		}
	}
}

// List reads operations of a release (every release for ""), newest first: those after afterID, at
// most limit (0: the state's default).
type List func(ctx context.Context, rel string, afterID int64, limit int) ([]release.Operation, error)

// Watch sends the newest limit operations of rel from list, oldest first, then each one recorded
// after as Publish gets it: once when it begins and once more when it ends. A watcher that fell
// behind reads what it missed from list. It ends when ctx does (nil), or send or list fails.
func (b *Broker) Watch(ctx context.Context, rel string, limit int, list List, send func(release.Operation) error) error {
	s := b.subscribe(rel) // before the first read: what is recorded meanwhile is in s.ch too
	defer b.unsubscribe(s)
	w := watcher{running: map[int64]bool{}, send: send}
	ops, err := list(ctx, rel, 0, limit)
	if err != nil {
		return err
	}
	slices.Reverse(ops)
	if err := w.emit(ops...); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case op := <-s.ch:
			if err := w.emit(op); err != nil {
				return err
			}
		case <-s.wake:
		}
		if !s.behind.Swap(false) {
			continue
		}
		if err := w.resync(ctx, rel, list); err != nil || ctx.Err() != nil {
			return err
		}
	}
}

// resync sends what a subscriber that fell behind missed, read again with list; a read failed
// because ctx ended is no error.
func (w *watcher) resync(ctx context.Context, rel string, list List) error {
	more, err := list(ctx, rel, w.after(), maxResync)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	slices.Reverse(more)
	return w.emit(more...)
}

// watcher is what a watch has sent: each operation once when it begins (or as it was first read)
// and once more when it ends, whatever order and how many times it comes from list and Publish.
type watcher struct {
	last    int64          // the newest operation sent
	running map[int64]bool // those sent running
	send    func(release.Operation) error
}

func (w *watcher) emit(ops ...release.Operation) error {
	for _, op := range ops {
		ended := w.running[op.ID] && op.Status != release.OperationRunning
		if op.ID <= w.last && !ended {
			continue // sent already
		}
		if op.Status == release.OperationRunning {
			w.running[op.ID] = true
		} else {
			delete(w.running, op.ID)
		}
		w.last = max(w.last, op.ID)
		if err := w.send(op); err != nil {
			return err
		}
	}
	return nil
}

// after is where a read of what was missed starts: the oldest operation still running, or the
// newest sent.
func (w *watcher) after() int64 {
	after := w.last
	for id := range w.running {
		after = min(after, id-1)
	}
	return after
}

// Publishing returns store, which also hands b each operation it records (begun, ended, or aborted
// by a new one) once it is recorded, in the form it is stored. Operations are not recorded inside
// InTx (BeginOperation cannot, FinishOperation is not), so its transactions are left as they are.
func Publishing(store ports.StateStore, b *Broker) ports.StateStore {
	return &publishing{StateStore: store, b: b}
}

type publishing struct {
	ports.StateStore
	b  *Broker
	mu sync.Mutex // operations begin one at a time, so they are published in the order of their ids
}

func (p *publishing) BeginOperation(ctx context.Context, op release.Operation, onRunning func(*release.Operation) error) (int64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var aborted *release.Operation
	wrapped := onRunning
	if onRunning != nil {
		wrapped = func(running *release.Operation) error {
			aborted = running // the store finishes and records it once onRunning returns
			return onRunning(running)
		}
	}
	id, err := p.StateStore.BeginOperation(ctx, op, wrapped)
	if id == 0 {
		return id, err // nothing recorded
	}
	if aborted != nil && aborted.Status != release.OperationRunning {
		p.b.Publish(*aborted)
	}
	op.ID, op.Status = id, release.OperationRunning
	p.b.Publish(op)
	return id, err
}

func (p *publishing) FinishOperation(ctx context.Context, op release.Operation) error {
	if op.FinishedAt.IsZero() {
		op.FinishedAt = time.Now() // what the store records, and the watchers see
	}
	err := p.StateStore.FinishOperation(ctx, op)
	if err == nil {
		p.b.Publish(op)
	}
	return err
}
