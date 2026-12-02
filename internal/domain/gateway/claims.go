package gateway

import (
	"fmt"
	"strings"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/domain/fault"
)

// Claim is a route a release holds on the gateway.
type Claim struct {
	Release, Service, Listener string
	// Host is empty on a tcp listener. Route is the route's host and path key
	// (resource.Exposure.RouteKey); TLSSecret the secret its certificate comes from, if any.
	Host, Route, TLSSecret string
}

type owner struct{ release, service string }

// Claims is what the releases other than one hold on the gateway: a tcp listener goes to one
// service, a host and path on a listener to one release, a host's certificate to one secret.
type Claims struct {
	tcp    map[string]owner  // listener -> owner
	routes map[string]owner  // listener host+path -> owner
	certs  map[string]string // https host -> release/secret
	inUse  map[string]bool   // listeners the gateway serves already (that release's too)
}

// ClaimsOf is what the releases other than rel hold of held.
func ClaimsOf(held []Claim, rel string) Claims {
	c := Claims{tcp: map[string]owner{}, routes: map[string]owner{}, certs: map[string]string{}, inUse: map[string]bool{}}
	for _, h := range held {
		c.inUse[h.Listener] = true
		if h.Release == rel {
			continue
		}
		o := owner{h.Release, h.Service}
		if h.Host == "" {
			c.tcp[h.Listener] = o
		} else {
			c.routes[h.Listener+" "+h.Route] = o
		}
		if h.TLSSecret != "" {
			c.certs[h.Host] = h.Release + "/" + h.TLSSecret
		}
	}
	return c
}

// InUse reports whether the gateway serves listener already, for any release.
func (c Claims) InUse(listener string) bool { return c.inUse[listener] }

// Conflicts are the claims of other releases exposure e of release rel on listener l collides with.
func (c Claims) Conflicts(where string, l Listener, e resource.Exposure, rel string) []error {
	var errs []error
	if o, taken := c.tcp[l.Name]; taken {
		errs = append(errs, fmt.Errorf("%s: the listener is used by %s/%s: %w", where, o.release, o.service, fault.ErrPortInUse))
	}
	if o, taken := c.routes[l.Name+" "+e.RouteKey()]; taken && e.Host != "" {
		errs = append(errs, fmt.Errorf("%s: %s%s is already routed to %s/%s: %w", where, e.Host, e.Path, o.release, o.service, fault.ErrPortInUse))
	}
	if e.TLS != nil && c.certs[e.Host] != "" && c.certs[e.Host] != rel+"/"+e.TLS.Secret {
		errs = append(errs, fmt.Errorf("%s: %s already serves HTTPS for %s with another certificate: %w", where, strings.SplitN(c.certs[e.Host], "/", 2)[0], e.Host, fault.ErrPortInUse))
	}
	return errs
}

// ProtocolError refuses an exposure listener l's protocol cannot serve.
func ProtocolError(where string, l Listener, e resource.Exposure) error {
	switch {
	case l.Protocol == ProtocolTCP && e.Host != "":
		return fmt.Errorf("%s: %s is a tcp listener and takes no host, path or tls", where, l.Name)
	case l.Protocol != ProtocolTCP && e.Host == "":
		return fmt.Errorf("%s: %s is an %s listener and needs a host", where, l.Name, l.Protocol)
	case l.Protocol == ProtocolHTTPS && e.TLS == nil:
		return fmt.Errorf("%s: %s is an https listener and needs tls.secret", where, l.Name)
	case l.Protocol == ProtocolHTTP && e.TLS != nil:
		return fmt.Errorf("%s: %s is a plain http listener; use an https listener for tls", where, l.Name)
	}
	return nil
}
