// Package netprobe implements ports.NetProbe with the network stack of the machine karga runs on.
package netprobe

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"syscall"

	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// Prober probes workloads and test-binds ports with the machine's network stack.
type Prober struct{}

var _ ports.NetProbe = Prober{}

// Probe implements ports.NetProbe.
func (Prober) Probe(ctx context.Context, p ports.Probe) error {
	if p.Type == "tcp" {
		c, err := (&net.Dialer{Timeout: p.Timeout}).DialContext(ctx, "tcp", p.Addr)
		if err != nil {
			return err
		}
		return c.Close()
	}
	ctx, cancel := context.WithTimeout(ctx, p.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+p.Addr+p.Path, nil)
	if err != nil {
		return err
	}
	resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return fmt.Errorf("GET %s: %s", p.Path, resp.Status)
	}
	return nil
}

// PortTaken implements ports.NetProbe. karga-agent runs without privileges: binding a port below
// 1024 fails with EACCES, and the port is then reported as not tested (Docker binds the gateway's
// ports as root).
func (Prober) PortTaken(protocol, ip string, port int) (taken bool, err error) {
	addr := net.JoinHostPort(ip, strconv.Itoa(port))
	if protocol == "udp" {
		var c net.PacketConn
		if c, err = net.ListenPacket("udp", addr); err == nil {
			_ = c.Close()
		}
	} else {
		var l net.Listener
		if l, err = net.Listen("tcp", addr); err == nil {
			_ = l.Close()
		}
	}
	switch {
	case errors.Is(err, syscall.EADDRINUSE):
		return true, nil
	case errors.Is(err, syscall.EACCES):
		return false, err
	}
	return false, nil
}
