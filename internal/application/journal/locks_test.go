package journal

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hasankaradmir/karga-server/internal/adapters/homefs"
	"github.com/hasankaradmir/karga-server/internal/application/gateway"
)

// The lock order is a release's, then the gateway's: what holds the gateway's lock may not wait for
// a release's, or it deadlocks against a deploy that holds the release and waits for the gateway.
func TestReleaseLockUnderTheGatewayLockIsRefused(t *testing.T) {
	home := t.TempDir()
	var o Locks
	unlock, err := o.Lock(context.Background(), "r")
	if err != nil {
		t.Fatal(err)
	}
	lctx, gunlock, err := gateway.Lock(context.Background(), homefs.Gateway{Home: home}) // release, then gateway: fine
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.Lock(lctx, "other"); err == nil || !strings.Contains(err.Error(), "under the gateway lock") {
		t.Fatalf("a release lock taken under the gateway lock: %v", err)
	}
	gunlock()
	unlock()
}

// A user's command waits for the release; giving up waiting does not take it.
func TestLockHonoursContext(t *testing.T) {
	var o Locks
	unlock, err := o.Lock(context.Background(), "cache")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.TryLock("cache"); !errors.Is(err, ErrLocked) {
		t.Fatalf("try: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := o.Lock(ctx, "cache"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait: %v", err)
	}
	unlock()
	again, err := o.TryLock("cache")
	if err != nil {
		t.Fatalf("after unlock: %v", err)
	}
	again()
	if n := len(o.busy); n != 0 {
		t.Fatalf("%d lock entries left for releases nobody holds", n)
	}
}
