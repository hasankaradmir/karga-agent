// Package socketapi is karga-server's driving adapter: it serves the API (karga-sdk/api) on the unix
// socket with the release service, maps the wire's requests and answers, gives the service's errors
// their kinds and names each request's actor (the client's user) and agent (its User-Agent).
package socketapi

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"

	"github.com/hasankaradmir/karga-sdk/api"
	apiserver "github.com/hasankaradmir/karga-sdk/api/server"

	"github.com/hasankaradmir/karga-server/internal/application/gatewaysettings"
	"github.com/hasankaradmir/karga-server/internal/application/journal"
	"github.com/hasankaradmir/karga-server/internal/application/releases"
	"github.com/hasankaradmir/karga-server/internal/application/volumes"
	"github.com/hasankaradmir/karga-server/internal/ports"
	"github.com/hasankaradmir/karga-server/internal/version"
)

// unknownPeer is the actor of a request whose user the kernel did not report.
const unknownPeer = "unknown"

// Options are how the API is served.
type Options struct {
	// TempDir holds uploaded volume backups while they are used.
	TempDir string
	// Mask masks the secret values the service registered in what errors say (nil: none).
	Mask func(string) string
}

// NewHTTPServer returns the HTTP server of the API on svc. Log streams, exec sessions and event
// watches end when streams does; operations do not.
func NewHTTPServer(svc *releases.Service, streams context.Context, o Options) *http.Server {
	if o.Mask == nil {
		o.Mask = func(v string) string { return v }
	}
	h := apiserver.New(NewBackend(svc, streams), version.Current().Version, apiserver.Options{TempDir: o.TempDir, Classify: classify, Redact: o.Mask})
	// The client is named in the operations log (its User-Agent).
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(journal.WithAgent(r.Context(), r.UserAgent())))
	})
	return &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second,
		// Operations record the user of the client process.
		ConnContext: func(ctx context.Context, c net.Conn) context.Context { return journal.WithActor(ctx, peerUser(c)) }}
}

// classify gives karga-server's errors their kind, with its reason, for the client; anything else
// is internal.
func classify(err error) error {
	conflict := func(r api.Reason) error { return api.WithReason(api.ErrConflict, r) }
	switch {
	case errors.Is(err, ports.ErrNotFound), errors.Is(err, ports.ErrImageNotFound):
		return api.ErrNotFound
	case errors.Is(err, gatewaysettings.ErrNeedsConfirmation):
		return api.WithReason(api.ErrInvalid, api.ReasonNeedsConfirmation)
	case errors.Is(err, ports.ErrInvalid):
		return api.ErrInvalid
	case errors.Is(err, releases.ErrLocked):
		return conflict(api.ReasonLocked)
	case errors.Is(err, releases.ErrInterrupted):
		return conflict(api.ReasonInterrupted)
	case errors.Is(err, releases.ErrExists):
		return conflict(api.ReasonExists)
	case errors.Is(err, ports.ErrPortInUse):
		return conflict(api.ReasonPortInUse)
	case errors.Is(err, ports.ErrConflict):
		return api.ErrConflict
	case errors.Is(err, volumes.ErrNotReady):
		return api.ErrNotReady
	case errors.Is(err, ports.ErrUnavailable):
		return api.ErrUnavailable
	case errors.Is(err, ports.ErrPermission):
		return api.ErrPermission
	}
	return nil
}
