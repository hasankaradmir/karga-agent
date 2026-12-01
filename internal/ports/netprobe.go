package ports

import (
	"context"
	"time"
)

// NetProbe checks the network from the machine karga runs on, outside the container runtime: probes
// a workload and test-binds ports.
type NetProbe interface {
	// Probe runs one tcp or http check: a connection to Addr, or a GET of Path on it that answers
	// 2xx or 3xx, within Timeout.
	Probe(ctx context.Context, p Probe) error
	// PortTaken test-binds a host port: taken when another process holds it. err says the port could
	// not be tested (binding it needs privileges).
	PortTaken(protocol, ip string, port int) (taken bool, err error)
}

// Probe is one health check of a workload.
type Probe struct {
	Type    string // tcp or http
	Addr    string // host:port
	Path    string // http only
	Timeout time.Duration
}
