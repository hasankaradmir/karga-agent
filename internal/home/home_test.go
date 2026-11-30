package home

import "testing"

// The layout is what karga-server's state on disk is: a rename here is a migration.
func TestLayout(t *testing.T) {
	h := Layout("/h")
	for got, want := range map[string]string{
		h.State(): "/h/state", h.StateKey(): "/h/state.key", h.ServerLock(): "/h/server.lock",
		h.Tmp(): "/h/tmp", h.Restores(): "/h/restores", h.RestorePoints("r"): "/h/restore-points/r",
		h.Releases(): "/h/releases", h.Release("r"): "/h/releases/r", h.Revision("r", 3): "/h/releases/r/3",
		h.Proxies("r"): "/h/proxies/r", h.Gateway(): "/h/gateway", h.GatewayLock(): "/h/gateway.lock",
		h.GatewaySettings(): "/h/gateway-settings", h.Edge(): "/h/edge.yaml",
	} {
		if got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}
}
