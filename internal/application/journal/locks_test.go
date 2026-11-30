package journal

import (
	"context"
	"errors"
	"testing"
	"time"
)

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
