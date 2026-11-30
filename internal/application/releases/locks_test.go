package releases

import (
	"context"
	"strings"
	"testing"

	"github.com/hasankaradmir/karga-server/internal/application/gateway"
)

// The lock order is a release's, then the gateway's: what holds the gateway's lock may not wait for
// a release's, or it deadlocks against a deploy that holds the release and waits for the gateway.
func TestReleaseLockUnderTheGatewayLockIsRefused(t *testing.T) {
	home := t.TempDir()
	var o opLocks
	unlock, err := o.lock(context.Background(), "r")
	if err != nil {
		t.Fatal(err)
	}
	lctx, gunlock, err := gateway.Lock(context.Background(), home) // release, then gateway: fine
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.lock(lctx, "other"); err == nil || !strings.Contains(err.Error(), "under the gateway lock") {
		t.Fatalf("a release lock taken under the gateway lock: %v", err)
	}
	gunlock()
	unlock()
}
