package gateway

import (
	"context"
	"fmt"

	"go.yaml.in/yaml/v3"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-server/internal/domain/hostgateway"
	"github.com/hasankaradmir/karga-server/internal/ports"
)

// Files are the files the gateway keeps and reads: its own, its settings revisions, and the
// releases' (the certificates their Secrets hold).
type Files struct {
	Gateway  ports.GatewayFiles
	Settings ports.GatewaySettings
	Releases ports.ReleaseFiles
}

// exposeData is a release's expose file: the proxy container the gateway routes to, and the routes.
type exposeData struct {
	Proxy  string  `yaml:"proxy,omitempty"`
	Routes []Route `yaml:"routes"`
}

// readExpose reads what a release exposes; a release without the file exposes nothing.
func (g *Gateway) readExpose(rel string) (string, []Route, error) {
	data, err := g.files.Gateway.ReadExpose(rel)
	if err != nil || data == nil {
		return "", nil, err
	}
	var f exposeData
	if err := yaml.Unmarshal(data, &f); err != nil {
		return "", nil, fmt.Errorf("%s's exposures: %w", rel, err)
	}
	return f.Proxy, f.Routes, nil
}

// writeExpose stores what a release exposes, through proxy (no routes removes the file).
func (g *Gateway) writeExpose(rel, proxy string, routes []Route) error {
	if len(routes) == 0 {
		return g.files.Gateway.WriteExpose(rel, nil)
	}
	data, err := yaml.Marshal(exposeData{Proxy: proxy, Routes: routes})
	if err != nil {
		return err
	}
	return g.files.Gateway.WriteExpose(rel, data)
}

// certs reads the certificates of the targets' HTTPS routes, by the file name the gateway's
// configuration gives them.
func (g *Gateway) certs(targets []Target) (map[string][]byte, error) {
	out := map[string][]byte{}
	for _, t := range targets {
		for _, r := range t.Routes {
			if r.TLSSecret == "" {
				continue
			}
			name := certName(t.Release, r.Listener, r.Host, r.CertDir)
			for ext, key := range map[string]string{".crt": resource.TLSCertKey, ".key": resource.TLSKeyKey} {
				data, err := g.files.Releases.ReadMounted(r.CertDir, key)
				if err != nil {
					return nil, fmt.Errorf("%s/%s: certificate for %s: %w", t.Release, r.Service, r.Host, err)
				}
				out[name+ext] = data
			}
		}
	}
	return out, nil
}

// syncCerts copies the certificates of the targets' HTTPS routes into dir and, with prune, removes
// the ones no longer used.
func (g *Gateway) syncCerts(dir string, targets []Target, prune bool) error {
	certs, err := g.certs(targets)
	if err != nil {
		return err
	}
	return g.files.Gateway.SyncCerts(dir, certs, prune)
}

// readableCerts checks that t's TLS certificates can be read (syncCerts copies them).
func (g *Gateway) readableCerts(t Target) error {
	_, err := g.certs([]Target{t})
	return err
}

// Lock serializes gateway updates of releases deployed at once (release locks are per release),
// in this process and against another (ports.GatewayFiles.Lock). It waits until the gateway is free
// or ctx ends. The returned context carries the lock: a call made with it under the lock (an
// Expose's undo, a Sync) does not take it again, as it would wait for itself for ever.
func Lock(ctx context.Context, files ports.GatewayFiles) (context.Context, func(), error) {
	if held, _ := ctx.Value(heldKey{}).(string); held == files.Dir() {
		return ctx, func() {}, nil
	}
	unlock, err := files.Lock(ctx)
	if err != nil {
		return nil, nil, err
	}
	return context.WithValue(ctx, heldKey{}, files.Dir()), unlock, nil
}

// heldKey marks a context whose caller holds the gateway lock of the gateway directory it names.
type heldKey struct{}

// Held reports whether ctx's caller holds a gateway lock (Lock's context).
func Held(ctx context.Context) bool { _, ok := ctx.Value(heldKey{}).(string); return ok }

// ReadSettings returns the settings the gateway runs on.
func ReadSettings(s ports.GatewaySettings) (hostgateway.Settings, error) {
	settings, _, err := s.Settings(0)
	return settings, err
}
