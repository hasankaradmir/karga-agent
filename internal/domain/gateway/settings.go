// Package gateway is the gateway's model (ADR-0011): the administrator's settings (where it
// listens, its listeners and their limits) as a document, how they are validated, what a change to
// them is and which addresses a change opens to other machines.
package gateway

import (
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/domain/fault"
)

// Limits bound the requests of an HTTP listener; zero values mean no limit (IdleTimeout: the
// proxy's default). They convert to the proxy port's limits, field for field.
type Limits struct {
	// Timeout bounds a whole request; IdleTimeout a request that sends nothing either way.
	Timeout, IdleTimeout time.Duration
	// MaxBodyBytes refuses larger request bodies.
	MaxBodyBytes uint32
	// RateRequests requests are allowed every RatePer.
	RateRequests uint32
	RatePer      time.Duration
}

// ListenerOf returns the listener of s called name.
func ListenerOf(s Settings, name string) (Listener, bool) {
	i := slices.IndexFunc(s.Listeners, func(l Listener) bool { return l.Name == name })
	if i < 0 {
		return Listener{}, false
	}
	return s.Listeners[i], true
}

// Validate checks the administrator's settings.
func Validate(s Settings) error {
	var errs []error
	for _, ip := range s.Listen {
		if net.ParseIP(ip) == nil {
			errs = append(errs, fmt.Errorf("listen: %q is not an IP address", ip))
		}
	}
	names, portsUsed := map[string]bool{}, map[int]string{}
	for _, l := range s.Listeners {
		errs = append(errs, listenerErrs(l, names, portsUsed)...)
	}
	if len(errs) > 0 {
		return fmt.Errorf("%w: %w", fault.ErrInvalid, errors.Join(errs...))
	}
	return nil
}

// listenerErrs checks listener l: its name and port, unique among the listeners seen so far (names,
// portsUsed, which it adds to), its protocol and its limits.
func listenerErrs(l Listener, names map[string]bool, portsUsed map[int]string) []error {
	var errs []error
	switch {
	case !resource.IsDNSLabel(l.Name):
		errs = append(errs, fmt.Errorf("listener %q: the name must be a DNS label", l.Name))
	case names[l.Name]:
		errs = append(errs, fmt.Errorf("listener %q is defined twice", l.Name))
	}
	names[l.Name] = true
	if l.Port < 1 || l.Port > 65535 {
		errs = append(errs, fmt.Errorf("listener %q: port %d out of range 1-65535", l.Name, l.Port))
	} else if other, dup := portsUsed[l.Port]; dup {
		errs = append(errs, fmt.Errorf("listener %q: port %d is used by listener %q", l.Name, l.Port, other))
	}
	portsUsed[l.Port] = l.Name
	if l.Protocol != ProtocolTCP && l.Protocol != ProtocolHTTP && l.Protocol != ProtocolHTTPS {
		errs = append(errs, fmt.Errorf("listener %q: protocol %q must be tcp, http or https", l.Name, l.Protocol))
	}
	if _, err := l.Limits(); err != nil {
		errs = append(errs, fmt.Errorf("listener %q: %w", l.Name, err))
	}
	return errs
}

// DefaultListeners are the listeners a new host starts with.
func DefaultListeners() []Listener {
	return []Listener{{Name: "http", Port: 80, Protocol: ProtocolHTTP, ListenerOptions: ListenerOptions{RedirectHTTPS: true}},
		{Name: "https", Port: 443, Protocol: ProtocolHTTPS}}
}

// Listener is a port the gateway serves on every listen address. A tcp listener belongs to one
// service; http and https listeners are shared by host and path.
type Listener struct {
	Name            string `yaml:"name"`
	Port            int    `yaml:"port"`
	Protocol        string `yaml:"protocol"`
	ListenerOptions `yaml:",inline"`
}

// ListenerOptions are the administrator's limits of a listener, as written (api.ListenerOptions).
type ListenerOptions struct {
	Timeout       string `yaml:"timeout,omitempty"`
	IdleTimeout   string `yaml:"idleTimeout,omitempty"`
	MaxBody       string `yaml:"maxBody,omitempty"`
	RateLimit     string `yaml:"rateLimit,omitempty"`
	ProxyProtocol string `yaml:"proxyProtocol,omitempty"`
	RedirectHTTPS bool   `yaml:"redirectHTTPS,omitempty"`
}

// MaxBodyLimit bounds maxBody: Envoy holds a limited body in memory, within its 100MiB heap.
const MaxBodyLimit = 16 << 20

// Limits parses the options. Those of http and https only are refused on tcp, and the other way.
func (l Listener) Limits() (Limits, error) {
	var lim Limits
	var errs []error
	add := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}
	var err error
	lim.Timeout, err = parseDuration("timeout", l.Timeout)
	add(err)
	lim.IdleTimeout, err = parseDuration("idleTimeout", l.IdleTimeout)
	add(err)
	if l.MaxBody != "" {
		lim.MaxBodyBytes, err = parseMaxBody(l.MaxBody)
		add(err)
	}
	if l.RateLimit != "" {
		lim.RateRequests, lim.RatePer, err = parseRateLimit(l.RateLimit)
		add(err)
	}
	if l.ProxyProtocol != "" && l.ProxyProtocol != "v1" && l.ProxyProtocol != "v2" {
		add(fmt.Errorf("proxyProtocol: %q must be v1 or v2", l.ProxyProtocol))
	}
	if only := l.misplaced(); len(only) > 0 {
		add(fmt.Errorf("%s cannot be set on a %s listener", strings.Join(only, ", "), l.Protocol))
	}
	return lim, errors.Join(errs...)
}

// parseDuration parses option field's value v (empty: 0). It returns what it parsed with the error.
func parseDuration(field, v string) (time.Duration, error) {
	if v == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		return d, fmt.Errorf("%s: %q is not a duration such as 30s", field, v)
	}
	return d, nil
}

// parseMaxBody parses maxBody v: a size from 1 byte to MaxBodyLimit.
func parseMaxBody(v string) (uint32, error) {
	n, err := resource.ParseMemory(v)
	switch {
	case err != nil:
		return 0, fmt.Errorf("maxBody: %w", err)
	case n < 1 || n > MaxBodyLimit:
		return 0, fmt.Errorf("maxBody: %s must be between 1 and 16Mi", v)
	}
	return uint32(n), nil
}

// parseRateLimit parses rateLimit v, requests per second or minute ("100/s"). It returns what it
// parsed with the error.
func parseRateLimit(v string) (requests uint32, per time.Duration, err error) {
	num, unit, _ := strings.Cut(v, "/")
	n, perr := strconv.ParseUint(num, 10, 32)
	per = map[string]time.Duration{"s": time.Second, "m": time.Minute}[unit]
	if perr != nil || n == 0 || per == 0 {
		err = fmt.Errorf("rateLimit: %q must be requests per second or minute, such as 100/s", v)
	}
	return uint32(n), per, err
}

// misplaced are the options set that l's protocol does not take, sorted.
func (l Listener) misplaced() []string {
	var only []string
	if l.Protocol == ProtocolTCP {
		for f, v := range map[string]string{"timeout": l.Timeout, "maxBody": l.MaxBody, "rateLimit": l.RateLimit} {
			if v != "" {
				only = append(only, f)
			}
		}
	} else if l.ProxyProtocol != "" {
		only = append(only, "proxyProtocol")
	}
	if l.RedirectHTTPS && l.Protocol != ProtocolHTTP {
		only = append(only, "redirectHTTPS")
	}
	slices.Sort(only)
	return only
}

// Settings are the host administrator's gateway, stored in $KARGA_HOME/gateway.yaml: where it
// listens, on which listeners, and whether it logs access. Packages cannot change them.
type Settings struct {
	// Listen are the host addresses every listener binds (default 127.0.0.1).
	Listen    []string   `yaml:"listen,omitempty"`
	Listeners []Listener `yaml:"listeners"`
	AccessLog bool       `yaml:"accessLog"`
}

// DefaultListen is where the gateway listens until the administrator sets addresses: nothing is
// Reachable from other machines until the administrator says so.
const DefaultListen = "127.0.0.1"

// Listener protocols.
const (
	ProtocolTCP   = "tcp"
	ProtocolHTTP  = "http"
	ProtocolHTTPS = "https"
)
