package envoy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type address struct {
	SocketAddress struct {
		Address   string `json:"address" yaml:"address"`
		PortValue int    `json:"port_value" yaml:"port_value"`
	} `json:"socket_address" yaml:"socket_address"`
}

func (a address) String() string {
	return net.JoinHostPort(a.SocketAddress.Address, strconv.Itoa(a.SocketAddress.PortValue))
}

// Live reports whether Envoy's admin API answers and the server is live.
func (a *Admin) Live(ctx context.Context) (bool, error) {
	body, err := a.get(ctx, "/ready")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(body)) == "LIVE", nil
}

// Version returns the running Envoy's version, e.g. "1.36.13".
func (a *Admin) Version(ctx context.Context) (string, error) {
	body, err := a.get(ctx, "/server_info")
	if err != nil {
		return "", err
	}
	var info struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(body, &info); err != nil {
		return "", err
	}
	// "<commit>/<version>/<status>/<build>/<ssl>"
	if parts := strings.Split(info.Version, "/"); len(parts) > 1 {
		return parts[1], nil
	}
	return info.Version, nil
}

// Admin reads a proxy's admin API through the unix socket in its directory.
type Admin struct {
	sock   string
	client *http.Client
}

// adminTransport is shared by every Admin and keeps no connections: a long-running server would
// otherwise gather an idle pool for every proxy it ever talked to. It dials the socket the request's
// context names (every proxy has the same host name, so a kept connection could reach another one).
var adminTransport = &http.Transport{
	DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", ctx.Value(adminSocketKey{}).(string))
	},
	DisableKeepAlives: true,
}

type adminSocketKey struct{}

// newAdmin returns a client for the proxy whose directory is dir.
func newAdmin(dir string) *Admin {
	return &Admin{sock: filepath.Join(dir, adminSocket), client: &http.Client{Timeout: 2 * time.Second, Transport: adminTransport}}
}

func (a *Admin) get(ctx context.Context, path string) ([]byte, error) {
	return a.do(ctx, http.MethodGet, path)
}

func (a *Admin) do(ctx context.Context, method, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(context.WithValue(ctx, adminSocketKey{}, a.sock), method, "http://envoy"+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(resp.Body); err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("envoy admin %s: %s", path, resp.Status)
	}
	return buf.Bytes(), nil
}

type hostStatus struct {
	Hostname     string            `json:"hostname"`
	Address      address           `json:"address"`
	HealthStatus map[string]any    `json:"health_status"`
	Stats        []json.RawMessage `json:"stats"`
}

func (h hostStatus) healthy() bool {
	if h.HealthStatus["eds_health_status"] != "HEALTHY" {
		return false
	}
	for k, v := range h.HealthStatus {
		if strings.HasPrefix(k, "failed_") && v == true {
			return false
		}
	}
	return true
}

// cxActive reads the cx_active gauge; Envoy omits the value when it is 0.
func (h hostStatus) cxActive() int {
	for _, raw := range h.Stats {
		var s struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		}
		if json.Unmarshal(raw, &s) == nil && s.Name == "cx_active" {
			n, _ := strconv.Atoi(s.Value)
			return n
		}
	}
	return 0
}

func (a *Admin) hosts(ctx context.Context) (map[string][]hostStatus, error) {
	body, err := a.get(ctx, "/clusters?format=json")
	if err != nil {
		return nil, err
	}
	var d struct {
		ClusterStatuses []struct {
			Name         string       `json:"name"`
			HostStatuses []hostStatus `json:"host_statuses"`
		} `json:"cluster_statuses"`
	}
	if err := json.Unmarshal(body, &d); err != nil {
		return nil, err
	}
	out := map[string][]hostStatus{}
	for _, c := range d.ClusterStatuses {
		out[c.Name] = c.HostStatuses
	}
	return out, nil
}

// Ready reports whether every cluster in want routes to a healthy host matching its value (the DNS
// name of a DNS cluster, or "ip:port" of a static one) and is used by an active listener, so a
// listener change written with it has been applied too.
func (a *Admin) Ready(ctx context.Context, want map[string]string) (bool, error) {
	why, err := a.notReady(ctx, want)
	return why == "" && err == nil, err
}

// notReady says why want is not served yet ("" when it is).
func (a *Admin) notReady(ctx context.Context, want map[string]string) (string, error) {
	hosts, err := a.hosts(ctx)
	if err != nil {
		return "", err
	}
	used, rejected, err := a.listenerClusters(ctx)
	if err != nil {
		return "", err
	}
	if len(rejected) > 0 {
		// Envoy keeps serving what it had: the configuration written is not the one in force.
		return "rejected " + strings.Join(rejected, "; "), nil
	}
	for _, cluster := range slices.Sorted(maps.Keys(want)) {
		endpoint := want[cluster]
		hs, known := hosts[cluster]
		switch {
		case !known:
			return fmt.Sprintf("cluster %s is not loaded", cluster), nil
		case !used[cluster]:
			return fmt.Sprintf("no active listener uses cluster %s", cluster), nil
		}
		i := slices.IndexFunc(hs, func(h hostStatus) bool { return h.Hostname == endpoint || h.Address.String() == endpoint })
		switch {
		case i < 0:
			var have []string
			for _, h := range hs {
				have = append(have, h.Address.String())
			}
			return fmt.Sprintf("cluster %s routes to %v, not %s", cluster, have, endpoint), nil
		case !hs[i].healthy():
			return fmt.Sprintf("cluster %s: %s is not healthy (%v)", cluster, endpoint, hs[i].HealthStatus), nil
		}
	}
	return "", nil
}

// listenerClusters returns the clusters the active listeners route to, and the listeners whose
// last update Envoy rejected (a port it cannot bind), with why.
func (a *Admin) listenerClusters(ctx context.Context) (map[string]bool, []string, error) {
	body, err := a.get(ctx, "/config_dump?resource=dynamic_listeners")
	if err != nil {
		return nil, nil, err
	}
	return parseListenerClusters(body)
}

// parseListenerClusters reads a dynamic listeners config dump: the clusters the active listeners
// route to, and the listeners Envoy rejected, with why.
func parseListenerClusters(body []byte) (map[string]bool, []string, error) {
	var doc struct {
		Configs []struct {
			Name        string `json:"name"`
			ActiveState any    `json:"active_state"` // warming listeners are not serving yet
			ErrorState  *struct {
				Details string `json:"details"`
			} `json:"error_state"`
		} `json:"configs"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, nil, err
	}
	var rejected []string
	out := map[string]bool{}
	for _, c := range doc.Configs {
		if c.ErrorState != nil {
			rejected = append(rejected, "listener "+c.Name+": "+c.ErrorState.Details)
		}
		collectClusters(out, c.ActiveState)
	}
	return out, rejected, nil
}

// collectClusters adds to out every "cluster" string anywhere in v, a decoded JSON value.
func collectClusters(out map[string]bool, v any) {
	switch v := v.(type) {
	case map[string]any:
		for k, c := range v {
			if s, ok := c.(string); ok && k == "cluster" {
				out[s] = true
			}
			collectClusters(out, c)
		}
	case []any:
		for _, c := range v {
			collectClusters(out, c)
		}
	}
}

// OldConnections counts connections still open to hosts no longer in the clusters: each cluster's
// upstream_cx_active (all connections ever opened under that name) minus those of its current hosts.
func (a *Admin) OldConnections(ctx context.Context, clusters []string) (int, error) {
	hosts, err := a.hosts(ctx)
	if err != nil {
		return 0, err
	}
	total := 0
	for _, name := range clusters {
		body, err := a.get(ctx, "/stats?filter=^cluster\\."+regexp.QuoteMeta(name)+"\\.upstream_cx_active$")
		if err != nil {
			return 0, err
		}
		_, v, _ := strings.Cut(strings.TrimSpace(string(body)), ": ")
		all, _ := strconv.Atoi(v)
		current := 0
		for _, h := range hosts[name] {
			current += h.cxActive()
		}
		total += max(0, all-current)
	}
	return total, nil
}

// Drain stops the Envoy taking new work, then waits until no client connection is left, or
// timeout; it reports whether every connection finished. Graceful drains keep the listeners open
// while HTTP responses ask clients to close (HTTP/2 gets GOAWAY); otherwise the listeners close
// at once. An Envoy that is gone counts as drained.
func (a *Admin) Drain(ctx context.Context, graceful bool, timeout time.Duration) (bool, error) {
	path := "/drain_listeners"
	if graceful {
		path += "?graceful"
	}
	if _, err := a.do(ctx, http.MethodPost, path); err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
			return true, nil
		}
		return false, err
	}
	deadline := time.Now().Add(timeout)
	for {
		n, err := a.clientConnections(ctx)
		if err != nil || n == 0 {
			return err == nil, err
		}
		if time.Now().After(deadline) {
			return false, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// clientConnections counts the client connections the Envoy holds (its admin API's aside), on
// listeners still open or already closed.
func (a *Admin) clientConnections(ctx context.Context) (int, error) {
	body, err := a.get(ctx, "/stats?filter=^server\\.total_connections$")
	if err != nil {
		return 0, err
	}
	_, v, _ := strings.Cut(strings.TrimSpace(string(body)), ": ")
	return strconv.Atoi(v)
}

// WaitReady polls Ready until it is true or timeout passes.
func (a *Admin) WaitReady(ctx context.Context, want map[string]string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	why := ""
	for time.Now().Before(deadline) {
		w, err := a.notReady(ctx, want)
		if w == "" && err == nil {
			return nil
		}
		lastErr, why = err, w
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	if lastErr != nil {
		return fmt.Errorf("proxy does not route to %s after %s: %w", describe(want), timeout, lastErr)
	}
	return fmt.Errorf("proxy does not route to a healthy %s after %s: %s", describe(want), timeout, why)
}

// WaitDrained polls OldConnections until it is 0 or timeout passes; it reports whether it drained.
func (a *Admin) WaitDrained(ctx context.Context, clusters []string, timeout time.Duration) (bool, error) {
	deadline := time.Now().Add(timeout)
	for {
		n, err := a.OldConnections(ctx, clusters)
		if err != nil {
			return false, err
		}
		if n == 0 {
			return true, nil
		}
		if time.Now().After(deadline) {
			return false, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func describe(want map[string]string) string {
	var parts []string
	for _, c := range slices.Sorted(maps.Keys(want)) {
		parts = append(parts, want[c])
	}
	return strings.Join(slices.Compact(parts), ", ")
}
