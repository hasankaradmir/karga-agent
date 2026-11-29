package docker

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/hasankaradmir/karga-server/internal/ports"
)

// A daemon that takes the connection but never answers reads as unavailable once a call's deadline
// passes, so a resume waits for it; the caller's own deadline keeps its error.
func TestDaemonThatDoesNotAnswer(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	c, err := client.New(client.WithHost("tcp://"+strings.TrimPrefix(srv.URL, "http://")), client.WithAPIVersion("1.47"))
	if err != nil {
		t.Fatal(err)
	}
	r := &Runtime{c: c}
	t.Cleanup(func() { _ = r.Close() })

	old := callTimeout
	callTimeout = 50 * time.Millisecond
	t.Cleanup(func() { callTimeout = old })

	err = r.DeleteNetwork(context.Background(), "n")
	if !errors.Is(err, ports.ErrUnavailable) || !strings.Contains(err.Error(), "did not answer in time") {
		t.Fatalf("daemon deadline: %v", err)
	}

	callTimeout = time.Minute
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err = r.DeleteNetwork(ctx, "n")
	if errors.Is(err, ports.ErrUnavailable) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("caller deadline: %v", err)
	}
}

// An unavailable error of the daemon itself (errdefs) keeps the ports sentinel.
func TestWrapUnavailable(t *testing.T) {
	err := wrap(unavailableErr{}, "list workloads")
	if !errors.Is(err, ports.ErrUnavailable) {
		t.Fatalf("not ErrUnavailable: %v", err)
	}
}

type unavailableErr struct{}

func (unavailableErr) Error() string { return "daemon shutting down" }
func (unavailableErr) Unavailable()  {}

// A pull whose registry stops sending ends after pullStall without a message, long before its
// overall deadline.
func TestPullThatStalls(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/images/create") {
			http.NotFound(w, r) // the inspect: not present
			return
		}
		_, _ = w.Write([]byte(`{"status":"Pulling from library/x"}` + "\n"))
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	c, err := client.New(client.WithHost("tcp://"+strings.TrimPrefix(srv.URL, "http://")), client.WithAPIVersion("1.47"))
	if err != nil {
		t.Fatal(err)
	}
	r := &Runtime{c: c}
	t.Cleanup(func() { _ = r.Close() })
	old := pullStall
	pullStall = 100 * time.Millisecond
	t.Cleanup(func() { pullStall = old })
	start := time.Now()
	err = r.EnsureImage(context.Background(), "x:1", "if-not-present", nil)
	if err == nil || !strings.Contains(err.Error(), "no progress for 100ms") || time.Since(start) > 5*time.Second {
		t.Fatalf("stalled pull: %v after %s", err, time.Since(start))
	}
}
