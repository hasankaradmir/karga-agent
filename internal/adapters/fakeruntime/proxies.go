package fakeruntime

import (
	"context"
	"time"

	"github.com/hasankaradmir/karga-server/internal/infrastructure/envoy"
	"github.com/hasankaradmir/karga-server/internal/ports"
)

// Proxies writes karga's Envoy configuration files like the real thing and reports every proxy
// ready and drained at once.
type Proxies struct{}

// Write writes an Envoy's configuration.
func (Proxies) Write(ctx context.Context, dir string, cfg ports.ProxyConfig) error {
	return envoy.Write(ctx, dir, cfg)
}

// WaitReady returns at once.
func (Proxies) WaitReady(context.Context, string, map[string]string, time.Duration) error { return nil }

// WaitDrained returns at once.
func (Proxies) WaitDrained(context.Context, string, []string, time.Duration) (bool, error) {
	return true, nil
}

// WriteInstance writes an instance's bootstrap like the real thing.
func (Proxies) WriteInstance(dir, instance, node string, mode int) error {
	return envoy.WriteInstance(dir, instance, node, mode)
}

// ValidationBootstrap is Envoy's.
func (Proxies) ValidationBootstrap(cfg ports.ProxyConfig) ([]byte, error) {
	return envoy.ValidationBootstrap(cfg)
}

// ValidateCommand is Envoy's.
func (Proxies) ValidateCommand(path string) []string { return envoy.Proxies{}.ValidateCommand(path) }

// Command is Envoy's.
func (Proxies) Command(instance string) []string { return envoy.CommandFor(instance) }

// Drain returns at once.
func (Proxies) Drain(context.Context, string, bool, time.Duration) (bool, error) { return true, nil }

// Container is Envoy's.
func (Proxies) Container() ports.ProxyContainer { return envoy.Proxies{}.Container() }

// Endpoints reads the configuration Write wrote.
func (Proxies) Endpoints(dir string) (map[string]string, error) { return envoy.Endpoints(dir) }

// Live reports every proxy live.
func (Proxies) Live(context.Context, string) (bool, error) { return true, nil }

// Version is a fixed version.
func (Proxies) Version(context.Context, string) (string, error) { return "fake", nil }

var _ ports.ProxyControl = Proxies{}
