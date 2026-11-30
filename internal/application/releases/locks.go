package releases

import (
	"context"
	"fmt"
	"sync"

	"github.com/hasankaradmir/karga-server/internal/application/gateway"
)

// opLocks serialize the operations of each release inside this process: a user's command waits
// for a reconciliation in progress instead of failing; a reconciliation skips a busy release.
//
// Lock order: a release's lock first, then the gateway's (gateway.Lock, taken by its syncs and
// exposes). Gateway settings changes take only the gateway's; nothing that holds the gateway's
// lock may wait for a release's, or it deadlocks against a running deploy: lock refuses it.
type opLocks struct {
	mu   sync.Mutex
	busy map[string]*releaseLock // releases someone holds or waits for
}

// lock takes release rel for one operation, from reading its state to recording the outcome, so
// what an operation plans cannot go stale before it runs. It waits until rel is free or the wait's
// context (WithWait; ctx otherwise) ends. Call the returned function to let go.
func (o *opLocks) lock(ctx context.Context, rel string) (func(), error) {
	if gateway.Held(ctx) {
		// The lock order is the release's, then the gateway's: waiting here could deadlock.
		return nil, fmt.Errorf("release %s: its lock taken under the gateway lock (a release's lock comes first)", rel)
	}
	l := o.ref(rel)
	wait := waitContext(ctx)
	select {
	case l.ch <- struct{}{}:
		return o.unlock(rel, l), nil
	case <-wait.Done():
		o.unref(rel)
		return nil, fmt.Errorf("waiting for the operation running on %s: %w", rel, wait.Err())
	}
}

type waitKey struct{}

// WithWait bounds by wait what an operation on ctx waits for before it changes anything (a busy
// release's lock), without canceling the operation: a command whose client went away stops
// waiting, one that started goes on (ADR-0015).
func WithWait(ctx, wait context.Context) context.Context {
	return context.WithValue(ctx, waitKey{}, wait)
}

func waitContext(ctx context.Context) context.Context {
	if w, ok := ctx.Value(waitKey{}).(context.Context); ok {
		return w
	}
	return ctx
}

// tryLock is lock without waiting: it fails with ErrLocked when rel is busy.
func (o *opLocks) tryLock(rel string) (func(), error) {
	l := o.ref(rel)
	select {
	case l.ch <- struct{}{}:
		return o.unlock(rel, l), nil
	default:
		o.unref(rel)
		return nil, fmt.Errorf("%w: a command is working on %s", ErrLocked, rel)
	}
}

func (o *opLocks) unlock(rel string, l *releaseLock) func() {
	return func() {
		<-l.ch
		o.unref(rel)
	}
}

// releaseLock is held while its channel (capacity 1) is full; refs counts who holds or waits for
// it, so a release nobody uses has no entry.
type releaseLock struct {
	ch   chan struct{}
	refs int
}

func (o *opLocks) ref(rel string) *releaseLock {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.busy == nil {
		o.busy = map[string]*releaseLock{}
	}
	l := o.busy[rel]
	if l == nil {
		l = &releaseLock{ch: make(chan struct{}, 1)}
		o.busy[rel] = l
	}
	l.refs++
	return l
}

func (o *opLocks) unref(rel string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if l := o.busy[rel]; l != nil {
		if l.refs--; l.refs == 0 {
			delete(o.busy, rel)
		}
	}
}
