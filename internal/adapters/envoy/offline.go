package envoy

import (
	"context"
	"time"

	"github.com/hasankaradmir/karga-server/internal/ports"
)

// Offline is Proxies without a running Envoy, for tests: it writes the configuration files like
// Proxies and reports every proxy ready, drained and live at once.
type Offline struct{}

// Write writes an Envoy's configuration.
func (Offline) Write(ctx context.Context, dir string, cfg ports.ProxyConfig) error {
	return Write(ctx, dir, cfg)
}

// WaitReady returns at once.
func (Offline) WaitReady(context.Context, string, map[string]string, time.Duration) error { return nil }

// WaitDrained returns at once.
func (Offline) WaitDrained(context.Context, string, []string, time.Duration) (bool, error) {
	return true, nil
}

// WriteInstance writes an instance's bootstrap like Proxies.
func (Offline) WriteInstance(dir, instance, node string, mode int) error {
	return WriteInstance(dir, instance, node, mode)
}

// ValidationBootstrap is Proxies'.
func (Offline) ValidationBootstrap(cfg ports.ProxyConfig) ([]byte, error) {
	return ValidationBootstrap(cfg)
}

// ValidateCommand is Proxies'.
func (Offline) ValidateCommand(path string) []string { return Proxies{}.ValidateCommand(path) }

// Command is Proxies'.
func (Offline) Command(instance string) []string { return CommandFor(instance) }

// Drain returns at once.
func (Offline) Drain(context.Context, string, bool, time.Duration) (bool, error) { return true, nil }

// Container is Proxies'.
func (Offline) Container() ports.ProxyContainer { return Proxies{}.Container() }

// Endpoints reads the configuration Write wrote.
func (Offline) Endpoints(dir string) (map[string]string, error) { return Endpoints(dir) }

// Live reports every proxy live.
func (Offline) Live(context.Context, string) (bool, error) { return true, nil }

// Version is a fixed version.
func (Offline) Version(context.Context, string) (string, error) { return "fake", nil }

var _ ports.ProxyControl = Offline{}
