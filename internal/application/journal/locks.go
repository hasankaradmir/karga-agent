package journal

import (
	"context"
	"fmt"
	"sync"

	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// Locks serialize the operations of each release inside this process: a user's command waits
// for a reconciliation in progress instead of failing; a reconciliation skips a busy release.
//
// Lock order: a release's lock first, then the gateway's (LockGateway, taken by its syncs and
// exposes). Gateway settings changes take only the gateway's; nothing that holds the gateway's
// lock may wait for a release's, or it deadlocks against a running deploy: lock refuses it.
type Locks struct {
	mu   sync.Mutex
	busy map[string]*releaseLock // releases someone holds or waits for
}

// Lock takes release rel for one operation, from reading its state to recording the outcome, so
// what an operation plans cannot go stale before it runs. It waits until rel is free or the wait's
// context (WithWait; ctx otherwise) ends. Call the returned function to let go.
func (o *Locks) Lock(ctx context.Context, rel string) (func(), error) {
	if GatewayLock(ctx) != "" {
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

// TryLock is lock without waiting: it fails with ErrLocked when rel is busy.
func (o *Locks) TryLock(rel string) (func(), error) {
	l := o.ref(rel)
	select {
	case l.ch <- struct{}{}:
		return o.unlock(rel, l), nil
	default:
		o.unref(rel)
		return nil, fmt.Errorf("%w: a command is working on %s", ErrLocked, rel)
	}
}

func (o *Locks) unlock(rel string, l *releaseLock) func() {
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

func (o *Locks) ref(rel string) *releaseLock {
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

func (o *Locks) unref(rel string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if l := o.busy[rel]; l != nil {
		if l.refs--; l.refs == 0 {
			delete(o.busy, rel)
		}
	}
}

// gatewayLockKey marks a context whose caller holds the gateway lock of the gateway it names.
type gatewayLockKey struct{}

// WithGatewayLock is ctx of a caller that holds the gateway lock of gateway (LockGateway): a
// release lock taken with it fails rather than wait (the lock order).
func WithGatewayLock(ctx context.Context, gateway string) context.Context {
	return context.WithValue(ctx, gatewayLockKey{}, gateway)
}

// GatewayLock is the gateway whose lock ctx's caller holds ("": none).
func GatewayLock(ctx context.Context) string {
	held, _ := ctx.Value(gatewayLockKey{}).(string)
	return held
}

// LockGateway serializes gateway updates of releases deployed at once (release locks are per release),
// in this process and against another (ports.GatewayFiles.Lock). It waits until the gateway is free
// or ctx ends. The returned context carries the lock: a call made with it under the lock (an
// Expose's undo, a Sync) does not take it again, as it would wait for itself for ever.
func LockGateway(ctx context.Context, files ports.GatewayFiles) (context.Context, func(), error) {
	if GatewayLock(ctx) == files.Dir() {
		return ctx, func() {}, nil
	}
	unlock, err := files.Lock(ctx)
	if err != nil {
		return nil, nil, err
	}
	return WithGatewayLock(ctx, files.Dir()), unlock, nil
}
