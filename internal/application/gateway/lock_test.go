package gateway

import (
	"context"
	"strings"
	"testing"

	"github.com/hasankaradmir/karga-agent/internal/adapters/homefs"
	"github.com/hasankaradmir/karga-agent/internal/application/journal"
)

// The lock order is a release's, then the gateway's: what holds the gateway's lock may not wait for
// a release's, or it deadlocks against a deploy that holds the release and waits for the gateway.
func TestReleaseLockUnderTheGatewayLockIsRefused(t *testing.T) {
	home := t.TempDir()
	var o journal.Locks
	unlock, err := o.Lock(context.Background(), "r")
	if err != nil {
		t.Fatal(err)
	}
	lctx, gunlock, err := journal.LockGateway(context.Background(), homefs.Gateway{Home: home}) // release, then gateway: fine
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.Lock(lctx, "other"); err == nil || !strings.Contains(err.Error(), "under the gateway lock") {
		t.Fatalf("a release lock taken under the gateway lock: %v", err)
	}
	gunlock()
	unlock()
}
