package gateway

import (
	"context"
	"errors"
	"fmt"

	"github.com/hasankaradmir/karga-sdk/resource"

	gatewaydomain "github.com/hasankaradmir/karga-agent/internal/domain/gateway"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// Check refuses exposures of release rel that the gateway cannot serve: an unknown listener, a
// listener of another protocol, or a tcp listener, host and path or certificate another release
// already holds. It binds a listener nobody uses yet once, to see that no other process holds it.
// What it cannot check, but does not stop a deployment, it returns as warnings.
func (g *Gateway) Check(ctx context.Context, rel string, rs []resource.Resource) (warnings []string, err error) {
	settings, err := ReadSettings(g.files.Settings)
	if err != nil {
		return nil, err
	}
	targets, err := g.findTargets(ctx)
	if err != nil {
		return nil, err
	}
	c := exposureCheck{g: g, settings: settings, held: claimsOf(targets, rel), rel: rel, tested: map[string]bool{}}
	for _, r := range rs {
		s, ok := r.Spec.(*resource.ServiceSpec)
		if !ok {
			continue
		}
		for _, e := range s.Expose {
			c.check(r.Metadata.Name, e)
		}
	}
	return c.warnings, errors.Join(c.errs...)
}

// exposureCheck is one Check: what it holds against, and what it found so far.
type exposureCheck struct {
	g        *Gateway
	settings gatewaydomain.Settings
	held     gatewaydomain.Claims
	rel      string
	tested   map[string]bool // listeners whose port was bound once
	errs     []error
	warnings []string
}

// check checks exposure e of Service service: a listener that exists and fits it, claims of other
// releases, and, for a listener nobody uses yet, its port free on this machine.
func (c *exposureCheck) check(service string, e resource.Exposure) {
	where := fmt.Sprintf("%s %q: expose %s on listener %s", resource.KindService, service, e.Port, e.Listener)
	l, ok := gatewaydomain.ListenerOf(c.settings, e.Listener)
	if !ok {
		c.errs = append(c.errs, fmt.Errorf("%s: no such gateway listener; the host's administrator adds it to the gateway document ('karga gateway edit': listeners: - {name: %s, port: <port>, protocol: tcp|http|https})", where, e.Listener))
		return
	}
	if err := gatewaydomain.ProtocolError(where, l, e); err != nil {
		c.errs = append(c.errs, err)
		return
	}
	c.errs = append(c.errs, c.held.Conflicts(where, l, e, c.rel)...)
	if !c.held.InUse(l.Name) && !c.tested[l.Name] {
		c.tested[l.Name] = true
		errs, warnings := c.g.portFree(where, c.settings, l)
		c.errs, c.warnings = append(c.errs, errs...), append(c.warnings, warnings...)
	}
}

// claimsOf is what the releases other than rel hold on the gateway, of targets' routes.
func claimsOf(targets []Target, rel string) gatewaydomain.Claims {
	var held []gatewaydomain.Claim
	for _, t := range targets {
		for _, r := range t.Routes {
			held = append(held, gatewaydomain.Claim{Release: t.Release, Service: r.Service, Listener: r.Listener,
				Host: r.Host, Route: r.key(), TLSSecret: r.TLSSecret})
		}
	}
	return gatewaydomain.ClaimsOf(held, rel)
}

// portFree binds listener l's port once on each address, to see that no other process holds it.
func (g *Gateway) portFree(where string, settings gatewaydomain.Settings, l gatewaydomain.Listener) (errs []error, warnings []string) {
	for _, ip := range settings.Listen {
		switch taken, err := g.platform.Probe.PortTaken("tcp", ip, l.Port); {
		case taken:
			errs = append(errs, fmt.Errorf("%s: %s:%d is taken by another process on this host: %w", where, ip, l.Port, ports.ErrPortInUse))
		case err != nil:
			warnings = append(warnings, fmt.Sprintf("%s:%d could not be checked (%v); if another process holds it, the gateway reports it when it starts",
				ip, l.Port, errors.Unwrap(err)))
		}
	}
	return errs, warnings
}
