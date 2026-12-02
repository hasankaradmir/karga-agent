package netprobe

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hasankaradmir/karga-agent/internal/ports"
)

func TestProbe(t *testing.T) {
	ctx := context.Background()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	if err := (Prober{}).Probe(ctx, ports.Probe{Type: "tcp", Addr: addr, Timeout: time.Second}); err != nil {
		t.Fatalf("tcp to a listener: %v", err)
	}
	_ = l.Close()
	if err := (Prober{}).Probe(ctx, ports.Probe{Type: "tcp", Addr: addr, Timeout: time.Second}); err == nil {
		t.Fatal("tcp to a closed port succeeded")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
		case "/moved": // a redirect is an answer: it is not followed
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	for path, ok := range map[string]bool{"/ok": true, "/moved": true, "/broken": false} {
		err := (Prober{}).Probe(ctx, ports.Probe{Type: "http", Addr: host, Path: path, Timeout: time.Second})
		if (err == nil) != ok {
			t.Errorf("GET %s: %v", path, err)
		}
	}
}

func TestPortTaken(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	if taken, err := (Prober{}).PortTaken("tcp", "127.0.0.1", port); err != nil || !taken {
		t.Fatalf("bound port %d: taken %v, %v", port, taken, err)
	}
	_ = l.Close()
	if taken, err := (Prober{}).PortTaken("tcp", "127.0.0.1", port); err != nil || taken {
		t.Fatalf("free port %d: taken %v, %v", port, taken, err)
	}
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	udp, _ := strconv.Atoi(strings.TrimPrefix(c.LocalAddr().String(), "127.0.0.1:"))
	if taken, err := (Prober{}).PortTaken("udp", "127.0.0.1", udp); err != nil || !taken {
		t.Fatalf("bound udp port %d: taken %v, %v", udp, taken, err)
	}
}
