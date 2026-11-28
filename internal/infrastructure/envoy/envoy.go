// Package envoy writes the file-based configuration of karga's Envoy proxies and reads their admin
// API (ADR-0009, ADR-0010). Switching a cluster's endpoint in cds.yaml moves new connections to
// another container while existing ones finish on the old one.
package envoy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"time"

	"github.com/hasankaradmir/karga-sdk/resource"

	"go.yaml.in/yaml/v3"

	"github.com/hasankaradmir/karga-server/internal/fsutil"
	"github.com/hasankaradmir/karga-server/internal/ports"
)

// MountPath is where the proxy directory is mounted inside the Envoy container.
const MountPath = "/etc/karga-proxy"

// DefaultImage is the Envoy image validated in the spikes (1.36.13, distroless: 149MB instead of
// 241MB), pinned by digest so every host runs the same bits. Envoy updates ship with karga
// releases; KARGA_PROXY_IMAGE overrides it.
const DefaultImage = "envoyproxy/envoy:distroless-v1.36.13@sha256:bf82460da76ebdbcec9671ea3d4751d442edcc0632488e9087a1df9dfe0c324e"

// Image returns the proxy image to use.
func Image() string {
	if v := os.Getenv("KARGA_PROXY_IMAGE"); v != "" {
		return v
	}
	return DefaultImage
}

// CommandFor runs the Envoy of one instance (see WriteInstance) on its mounted bootstrap file with
// one worker thread (ADR-0010: low resources). It starts with a flag, so both the distroless
// entrypoint (envoy) and the debian one accept it.
func CommandFor(instance string) []string {
	// No hot restart: karga replaces an Envoy by starting another, and two gateways in the host
	// network would claim the same hot-restart socket. Access log lines are flushed every second
	// (Envoy's default is 10s: karga logs --gateway showed a request up to 10s late).
	return []string{"-c", path.Join(MountPath, instance, bootstrapFile), "--concurrency", "1", "--log-level", "warn", "--disable-hot-restart",
		"--file-flush-interval-msec", "1000"}
}

const (
	// Envoy reads YAML by the file extension.
	bootstrapFile = "envoy.yaml"
	listenersFile = "lds.yaml"
	clustersFile  = "cds.yaml"
	adminSocket   = "admin.sock"
)

// Overload limits of every karga Envoy.
const (
	MaxHeapBytes       = 100 << 20
	MaxConnections     = 4096
	heapMonitor        = "envoy.resource_monitors.fixed_heap"
	connectionsMonitor = "envoy.resource_monitors.global_downstream_max_connections"
)

// The configuration model is the application's (ports): Envoy renders it.
type (
	Cluster      = ports.ProxyCluster
	TCPListener  = ports.ProxyTCPListener
	HTTPListener = ports.ProxyHTTPListener
	Cert         = ports.ProxyCert
	HTTPRoute    = ports.ProxyRoute
	HTTPLimits   = ports.ProxyHTTPLimits
	Config       = ports.ProxyConfig
)

// Proxies implements ports.ProxyControl with Envoy (ADR-0009, ADR-0010).
type Proxies struct{}

var _ ports.ProxyControl = Proxies{}

// Container implements ports.ProxyControl.
func (Proxies) Container() ports.ProxyContainer {
	return ports.ProxyContainer{Image: Image(), MountPath: MountPath,
		MemoryBytes: Memory, MilliCPU: MilliCPU, Pids: Pids,
		Source: fmt.Sprintf("mem=%d,cpu=%dm,pids=%d,log=%sx%d %s", Memory, MilliCPU, Pids, resource.DefaultLogMaxSize, resource.DefaultLogMaxFiles, Image())}
}

// Limits of karga's Envoys: one worker uses about 15MB; the rest is headroom for connections.
const (
	Memory   = 128 << 20
	MilliCPU = 500
	Pids     = 256
)

// Write implements ports.ProxyControl.
func (Proxies) Write(ctx context.Context, dir string, cfg Config) error { return Write(ctx, dir, cfg) }

// WriteInstance implements ports.ProxyControl.
func (Proxies) WriteInstance(dir, instance, node string, socketMode int) error {
	return WriteInstance(dir, instance, node, socketMode)
}

// ValidationBootstrap implements ports.ProxyControl.
func (Proxies) ValidationBootstrap(cfg Config) ([]byte, error) { return ValidationBootstrap(cfg) }

// ValidateCommand implements ports.ProxyControl: Envoy checks the bootstrap at path and exits.
func (Proxies) ValidateCommand(path string) []string {
	return []string{"-c", path, "--mode", "validate", "--log-level", "warn", "--disable-hot-restart"}
}

// Command implements ports.ProxyControl.
func (Proxies) Command(instance string) []string { return CommandFor(instance) }

// Drain implements ports.ProxyControl.
func (Proxies) Drain(ctx context.Context, dir string, graceful bool, timeout time.Duration) (bool, error) {
	return newAdmin(dir).Drain(ctx, graceful, timeout)
}

// Endpoints implements ports.ProxyControl.
func (Proxies) Endpoints(dir string) (map[string]string, error) { return Endpoints(dir) }

// WaitReady implements ports.ProxyControl.
func (Proxies) WaitReady(ctx context.Context, dir string, want map[string]string, timeout time.Duration) error {
	return newAdmin(dir).WaitReady(ctx, want, timeout)
}

// WaitDrained implements ports.ProxyControl.
func (Proxies) WaitDrained(ctx context.Context, dir string, clusters []string, timeout time.Duration) (bool, error) {
	return newAdmin(dir).WaitDrained(ctx, clusters, timeout)
}

// Live implements ports.ProxyControl.
func (Proxies) Live(ctx context.Context, dir string) (bool, error) { return newAdmin(dir).Live(ctx) }

// Version implements ports.ProxyControl.
func (Proxies) Version(ctx context.Context, dir string) (string, error) {
	return newAdmin(dir).Version(ctx)
}

// bootstrap is the static part: an admin API on a unix socket and file-based LDS/CDS. socketMode is
// the admin socket's permission; the proxy directory (0700) is what keeps other users out.
func bootstrap(node string, socketMode int, instance string) ([]byte, error) {
	source := func(file string) map[string]any {
		return map[string]any{
			"resource_api_version": "V3",
			"path_config_source": map[string]any{
				"path":              MountPath + "/" + file,
				"watched_directory": map[string]any{"path": MountPath},
			},
		}
	}
	trigger := func(monitor string, at float64) map[string]any {
		return map[string]any{"name": monitor, "threshold": map[string]any{"value": at}}
	}
	return toYAML(map[string]any{
		// Within the container's 128Mi: shed load before the kernel kills Envoy, and cap
		// connections so a flood cannot exhaust it.
		"overload_manager": map[string]any{
			"refresh_interval": "0.25s",
			"resource_monitors": []any{
				map[string]any{"name": heapMonitor, "typed_config": map[string]any{
					"@type":               "type.googleapis.com/envoy.extensions.resource_monitors.fixed_heap.v3.FixedHeapConfig",
					"max_heap_size_bytes": MaxHeapBytes,
				}},
				map[string]any{"name": connectionsMonitor, "typed_config": map[string]any{
					"@type":                             "type.googleapis.com/envoy.extensions.resource_monitors.downstream_connections.v3.DownstreamConnectionsConfig",
					"max_active_downstream_connections": MaxConnections,
				}},
			},
			"actions": []any{
				map[string]any{"name": "envoy.overload_actions.shrink_heap", "triggers": []any{trigger(heapMonitor, 0.90)}},
				map[string]any{"name": "envoy.overload_actions.stop_accepting_requests", "triggers": []any{trigger(heapMonitor, 0.98)}},
			},
		},
		"node":  map[string]any{"id": node, "cluster": "karga"},
		"admin": map[string]any{"address": map[string]any{"pipe": map[string]any{"path": path.Join(MountPath, instance, adminSocket), "mode": socketMode}}},
		"dynamic_resources": map[string]any{
			"lds_config": source(listenersFile),
			"cds_config": source(clustersFile),
		},
	})
}

func tcpName(address string, port int) string  { return fmt.Sprintf("tcp_%s_%d", address, port) }
func httpName(address string, port int) string { return fmt.Sprintf("http_%s_%d", address, port) }

// writeAtomic replaces dir/name with a rename, which is the change Envoy's directory watch picks
// up. An unchanged file is left alone so Envoy does not reload for nothing.
func writeAtomic(dir, name string, data []byte) error {
	if old, err := os.ReadFile(filepath.Join(dir, name)); err == nil && bytes.Equal(old, data) {
		return nil
	}
	return fsutil.WriteFile(filepath.Join(dir, name), data, 0o600)
}

// Write creates the proxy directory (0700) and writes its clusters and listeners, which every
// instance of it serves (WriteInstance). Clusters go first so a new listener never points at a
// cluster Envoy does not know yet.
func Write(ctx context.Context, dir string, cfg Config) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	cds, err := Clusters(cfg)
	if err != nil {
		return err
	}
	lds, err := Listeners(cfg)
	if err != nil {
		return err
	}
	if err := writeAtomic(dir, clustersFile, cds); err != nil {
		return err
	}
	if old, err := os.ReadFile(filepath.Join(dir, listenersFile)); err == nil && bytes.Equal(old, lds) {
		return nil
	}
	// A running Envoy rejects a listener whose route names a cluster that is still warming, and
	// does not retry until the file changes again: wait until it knows every cluster.
	waitClusters(ctx, dir, cfg.Clusters, clusterWait)
	return writeAtomic(dir, listenersFile, lds)
}

// WriteInstance writes the bootstrap of one Envoy of dir into dir/instance: two Envoys share
// the directory's listeners and clusters, each with its own admin socket there (a proxy started
// next to the one it replaces).
func WriteInstance(dir, instance, node string, socketMode int) error {
	sub := filepath.Join(dir, instance)
	if err := os.MkdirAll(sub, 0o700); err != nil {
		return err
	}
	boot, err := bootstrap(node, socketMode, instance)
	if err != nil {
		return err
	}
	return writeAtomic(sub, bootstrapFile, boot)
}

// clusterWait bounds how long Write waits for a running Envoy to take new clusters.
var clusterWait = 15 * time.Second

// waitClusters waits until every running Envoy of dir (each instance's) knows clusters, at most
// timeout, and no longer than ctx: a request that ended does not hold the write.
func waitClusters(ctx context.Context, dir string, clusters []Cluster, timeout time.Duration) {
	socks, _ := filepath.Glob(filepath.Join(dir, "*", adminSocket))
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for _, s := range socks {
		if _, err := os.Stat(s); err != nil {
			continue // not running yet: at startup Envoy loads clusters before listeners
		}
		waitKnown(ctx, newAdmin(filepath.Dir(s)), clusters)
	}
}

func waitKnown(ctx context.Context, a *Admin, clusters []Cluster) {
	for {
		hosts, err := a.hosts(ctx)
		if err == nil && !slices.ContainsFunc(clusters, func(c Cluster) bool { _, ok := hosts[c.Name]; return !ok }) {
			return
		}
		select {
		case <-ctx.Done():
			return // write anyway; WaitReady reports what Envoy then logs
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Endpoints returns each cluster's endpoint as written in dir ("host:port"), empty without config.
func Endpoints(dir string) (map[string]string, error) {
	data, err := os.ReadFile(filepath.Join(dir, clustersFile))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	var cfg struct {
		Resources []struct {
			Name           string `yaml:"name"`
			LoadAssignment struct {
				Endpoints []struct {
					LbEndpoints []struct {
						Endpoint struct {
							Address address `yaml:"address"`
						} `yaml:"endpoint"`
					} `yaml:"lb_endpoints"`
				} `yaml:"endpoints"`
			} `yaml:"load_assignment"`
		} `yaml:"resources"`
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, clustersFile), err)
	}
	out := map[string]string{}
	for _, r := range cfg.Resources {
		for _, e := range r.LoadAssignment.Endpoints {
			for _, lb := range e.LbEndpoints {
				out[r.Name] = lb.Endpoint.Address.String()
			}
		}
	}
	return out, nil
}

// toYAML writes v as YAML with sorted keys: equal configurations give equal files.
func toYAML(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
