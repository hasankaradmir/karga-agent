package socketapi

import (
	"net"
	"os/user"
	"path/filepath"
	"testing"
)

func TestPeerUser(t *testing.T) {
	a, b := net.Pipe()
	defer func() { _ = a.Close() }()
	defer func() { _ = b.Close() }()
	if got := peerUser(a); got != unknownPeer {
		t.Fatalf("pipe: got %q, want %q", got, unknownPeer)
	}

	l, err := net.Listen("unix", filepath.Join(t.TempDir(), "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	go func() {
		if c, err := net.Dial("unix", l.Addr().String()); err == nil {
			defer func() { _ = c.Close() }()
			buf := make([]byte, 1)
			_, _ = c.Read(buf)
		}
	}()
	c, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	if got := peerUser(c); got != me.Username {
		t.Fatalf("unix socket: got %q, want %q", got, me.Username)
	}
}
