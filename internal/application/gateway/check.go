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
	held := claimsOf(targets, rel)
	var errs []error
	tested := map[string]bool{}
	for _, r := range rs {
		s, ok := r.Spec.(*resource.ServiceSpec)
		if !ok {
			continue
		}
		for _, e := range s.Expose {
			where := fmt.Sprintf("%s %q: expose %s on listener %s", resource.KindService, r.Metadata.Name, e.Port, e.Listener)
			l, ok := gatewaydomain.ListenerOf(settings, e.Listener)
			if !ok {
				errs = append(errs, fmt.Errorf("%s: no such gateway listener; the host's administrator adds it to the gateway document ('karga gateway edit': listeners: - {name: %s, port: <port>, protocol: tcp|http|https})", where, e.Listener))
				continue
			}
			if err := gatewaydomain.ProtocolError(where, l, e); err != nil {
				errs = append(errs, err)
				continue
			}
			errs = append(errs, held.Conflicts(where, l, e, rel)...)
			if !held.InUse(l.Name) && !tested[l.Name] {
				tested[l.Name] = true
				e, w := g.portFree(where, settings, l)
				errs, warnings = append(errs, e...), append(warnings, w...)
			}
		}
	}
	return warnings, errors.Join(errs...)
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
