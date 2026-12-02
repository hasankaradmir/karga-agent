// Rendering the listeners: tcp, http and https, their routes, limits and redirects.

package envoy

import (
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	accesslogv3 "github.com/envoyproxy/go-control-plane/envoy/config/accesslog/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	listenerv3 "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	streamv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/access_loggers/stream/v3"
	bufferv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/buffer/v3"
	localratelimitv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/local_ratelimit/v3"
	routerv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/router/v3"
	tlsinspectorv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/listener/tls_inspector/v3"
	hcmv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	tcpv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/tcp_proxy/v3"
	tlsv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/tls/v3"
	matcherv3 "github.com/envoyproxy/go-control-plane/envoy/type/matcher/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func filterListener(name, address string, port int, filter string, cfg validated) (*listenerv3.Listener, error) {
	tc, err := pack(cfg)
	if err != nil {
		return nil, err
	}
	return &listenerv3.Listener{
		Name:    name,
		Address: socketAddress(address, port),
		// A gateway replacing another binds the same ports while both run (D38).
		EnableReusePort: wrapperspb.Bool(true),
		FilterChains: []*listenerv3.FilterChain{{Filters: []*listenerv3.Filter{{
			Name: filter, ConfigType: &listenerv3.Filter_TypedConfig{TypedConfig: tc},
		}}}},
	}, nil
}

// Listeners renders lds.yaml. Output is sorted so equal configs give equal files.
func Listeners(c Config) ([]byte, error) {
	items, err := listenerItems(c)
	if err != nil {
		return nil, err
	}
	return resources(items)
}

func listenerItems(c Config) ([]validated, error) {
	var items []validated
	var logs []*accesslogv3.AccessLog
	if c.AccessLog {
		stdout, err := pack(&streamv3.StdoutAccessLog{})
		if err != nil {
			return nil, err
		}
		logs = []*accesslogv3.AccessLog{{Name: "envoy.access_loggers.stdout", ConfigType: &accesslogv3.AccessLog_TypedConfig{TypedConfig: stdout}}}
	}
	tcp := slices.Clone(c.TCP)
	slices.SortFunc(tcp, func(a, b TCPListener) int {
		return strings.Compare(tcpName(a.Address, a.Port), tcpName(b.Address, b.Port))
	})
	for _, l := range tcp {
		name := tcpName(l.Address, l.Port)
		tp := &tcpv3.TcpProxy{
			StatPrefix:         name,
			ClusterSpecifier:   &tcpv3.TcpProxy_Cluster{Cluster: l.Cluster},
			MaxConnectAttempts: wrapperspb.UInt32(3),
			AccessLog:          logs,
		}
		if l.IdleTimeout > 0 {
			tp.IdleTimeout = durationpb.New(l.IdleTimeout)
		}
		lis, err := filterListener(name, l.Address, l.Port, "envoy.filters.network.tcp_proxy", tp)
		if err != nil {
			return nil, err
		}
		items = append(items, lis)
	}
	httpls := slices.Clone(c.HTTP)
	slices.SortFunc(httpls, func(a, b HTTPListener) int {
		return strings.Compare(httpName(a.Address, a.Port), httpName(b.Address, b.Port))
	})
	for _, l := range httpls {
		lis, err := httpListener(l, logs)
		if err != nil {
			return nil, err
		}
		items = append(items, lis)
	}
	return items, nil
}

// httpFilters are the listener's limits (a body limit, a rate limit) followed by the router.
func httpFilters(name string, lim HTTPLimits) ([]*hcmv3.HttpFilter, error) {
	var items []struct {
		name string
		cfg  validated
	}
	add := func(n string, c validated) {
		items = append(items, struct {
			name string
			cfg  validated
		}{n, c})
	}
	if lim.MaxBodyBytes > 0 {
		add("envoy.filters.http.buffer", &bufferv3.Buffer{MaxRequestBytes: wrapperspb.UInt32(lim.MaxBodyBytes)})
	}
	if lim.RateRequests > 0 {
		all := &corev3.RuntimeFractionalPercent{DefaultValue: &typev3.FractionalPercent{Numerator: 100, Denominator: typev3.FractionalPercent_HUNDRED}}
		add("envoy.filters.http.local_ratelimit", &localratelimitv3.LocalRateLimit{
			StatPrefix: name,
			TokenBucket: &typev3.TokenBucket{MaxTokens: lim.RateRequests, TokensPerFill: wrapperspb.UInt32(lim.RateRequests),
				FillInterval: durationpb.New(lim.RatePer)},
			FilterEnabled: all, FilterEnforced: all,
		})
	}
	add("envoy.filters.http.router", &routerv3.Router{})
	var out []*hcmv3.HttpFilter
	for _, it := range items {
		tc, err := pack(it.cfg)
		if err != nil {
			return nil, err
		}
		out = append(out, &hcmv3.HttpFilter{Name: it.name, ConfigType: &hcmv3.HttpFilter_TypedConfig{TypedConfig: tc}})
	}
	return out, nil
}

func hcm(name string, filters []*hcmv3.HttpFilter, idle time.Duration, hosts []*routev3.VirtualHost, logs []*accesslogv3.AccessLog) *hcmv3.HttpConnectionManager {
	if idle == 0 {
		idle = StreamIdleTimeout
	}
	return &hcmv3.HttpConnectionManager{
		StatPrefix: name,
		AccessLog:  logs,
		// The gateway sees the real client address and passes it on in x-forwarded-for, which
		// the route configuration sets to that address alone: what a client sent there is dropped
		// (SI-06), so a backend reading its first address gets the client's, not a forged one.
		UseRemoteAddress:          wrapperspb.Bool(true),
		RequestHeadersTimeout:     durationpb.New(RequestHeadersTimeout),
		CommonHttpProtocolOptions: &corev3.HttpProtocolOptions{IdleTimeout: durationpb.New(ConnectionIdleTimeout)},
		// Routes of different releases differ by path prefix: /a/../b or //b must not reach b's
		// routes in another form than a plain /b would.
		NormalizePath: wrapperspb.Bool(true),
		MergeSlashes:  true,
		// WebSocket (and other HTTP/1.1 upgrades) pass through to the backend.
		UpgradeConfigs: []*hcmv3.HttpConnectionManager_UpgradeConfig{{UpgradeType: "websocket"}},
		// Requests take as long as they need unless the listener sets a timeout; a stream that sends
		// nothing for this long is closed.
		StreamIdleTimeout: durationpb.New(idle),
		HttpFilters:       filters,
		RouteSpecifier: &hcmv3.HttpConnectionManager_RouteConfig{RouteConfig: &routev3.RouteConfiguration{
			Name: name, VirtualHosts: hosts,
			RequestHeadersToAdd: []*corev3.HeaderValueOption{{
				Header:       &corev3.HeaderValue{Key: "x-forwarded-for", Value: "%DOWNSTREAM_REMOTE_ADDRESS_WITHOUT_PORT%"},
				AppendAction: corev3.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
			}},
		}},
	}
}

// httpListener renders a plain listener (one filter chain) or a TLS one (a chain per host,
// selected by SNI, each with its certificate and its routes).
func httpListener(l HTTPListener, logs []*accesslogv3.AccessLog) (*listenerv3.Listener, error) {
	name := httpName(l.Address, l.Port)
	filters, err := httpFilters(name, l.Limits)
	if err != nil {
		return nil, err
	}
	if len(l.Certs) == 0 {
		hosts := virtualHosts(l.Routes, l.Limits.Timeout)
		for _, h := range slices.Sorted(maps.Keys(l.Redirects)) {
			hosts = append(hosts, redirectHost(h, l.Redirects[h]))
		}
		lis, err := filterListener(name, l.Address, l.Port, "envoy.filters.network.http_connection_manager", hcm(name, filters, l.Limits.IdleTimeout, hosts, logs))
		if lis != nil {
			lis.PerConnectionBufferLimitBytes = wrapperspb.UInt32(ConnectionBufferBytes)
		}
		return lis, err
	}
	inspector, err := pack(&tlsinspectorv3.TlsInspector{})
	if err != nil {
		return nil, err
	}
	lis := &listenerv3.Listener{
		Name:                          name,
		Address:                       socketAddress(l.Address, l.Port),
		EnableReusePort:               wrapperspb.Bool(true),
		PerConnectionBufferLimitBytes: wrapperspb.UInt32(ConnectionBufferBytes),
		ListenerFilters: []*listenerv3.ListenerFilter{{
			Name: "envoy.filters.listener.tls_inspector", ConfigType: &listenerv3.ListenerFilter_TypedConfig{TypedConfig: inspector},
		}},
	}
	for _, host := range slices.Sorted(maps.Keys(l.Certs)) {
		chain, err := tlsChain(name, host, l, filters, logs)
		if err != nil {
			return nil, err
		}
		lis.FilterChains = append(lis.FilterChains, chain)
	}
	return lis, nil
}

// tlsChain is the filter chain of https listener l for host: its certificate, then its routes.
func tlsChain(name, host string, l HTTPListener, filters []*hcmv3.HttpFilter, logs []*accesslogv3.AccessLog) (*listenerv3.FilterChain, error) {
	var routes []HTTPRoute
	for _, r := range l.Routes {
		if r.Host == host {
			routes = append(routes, r)
		}
	}
	cert := l.Certs[host]
	tlsCtx, err := pack(&tlsv3.DownstreamTlsContext{CommonTlsContext: &tlsv3.CommonTlsContext{
		TlsParams: &tlsv3.TlsParameters{TlsMinimumProtocolVersion: tlsv3.TlsParameters_TLSv1_2},
		TlsCertificates: []*tlsv3.TlsCertificate{{
			CertificateChain: &corev3.DataSource{Specifier: &corev3.DataSource_Filename{Filename: cert.Chain}},
			PrivateKey:       &corev3.DataSource{Specifier: &corev3.DataSource_Filename{Filename: cert.Key}},
		}},
	}})
	if err != nil {
		return nil, err
	}
	manager, err := pack(hcm(name, filters, l.Limits.IdleTimeout, virtualHosts(routes, l.Limits.Timeout), logs))
	if err != nil {
		return nil, err
	}
	return &listenerv3.FilterChain{
		FilterChainMatch: &listenerv3.FilterChainMatch{ServerNames: []string{host}},
		TransportSocket: &corev3.TransportSocket{
			Name: "envoy.transport_sockets.tls", ConfigType: &corev3.TransportSocket_TypedConfig{TypedConfig: tlsCtx},
		},
		Filters: []*listenerv3.Filter{{
			Name: "envoy.filters.network.http_connection_manager", ConfigType: &listenerv3.Filter_TypedConfig{TypedConfig: manager},
		}},
	}, nil
}

// redirectHost answers every plain request for host with a redirect to HTTPS.
func redirectHost(host string, port int) *routev3.VirtualHost {
	redirect := &routev3.RedirectAction{SchemeRewriteSpecifier: &routev3.RedirectAction_HttpsRedirect{HttpsRedirect: true}}
	if port != 443 {
		redirect.PortRedirect = uint32(port)
	}
	return &routev3.VirtualHost{
		Name: host + "-https", Domains: []string{host, host + ":*"},
		Routes: []*routev3.Route{{
			Match:  &routev3.RouteMatch{PathSpecifier: &routev3.RouteMatch_Prefix{Prefix: "/"}},
			Action: &routev3.Route_Redirect{Redirect: redirect},
		}},
	}
}

// virtualHosts groups routes by host. Within a host exact paths match first, then prefixes, the
// longest first ("/" last).
func virtualHosts(routes []HTTPRoute, timeout time.Duration) []*routev3.VirtualHost {
	byHost := map[string][]HTTPRoute{}
	for _, r := range routes {
		byHost[r.Host] = append(byHost[r.Host], r)
	}
	var out []*routev3.VirtualHost
	for _, h := range slices.Sorted(maps.Keys(byHost)) {
		rs := byHost[h]
		slices.SortFunc(rs, routeOrder)
		vh := &routev3.VirtualHost{Name: h, Domains: []string{h, h + ":*"}}
		for _, r := range rs {
			vh.Routes = append(vh.Routes, httpRoute(r, timeout))
		}
		out = append(out, vh)
	}
	return out
}

// routeOrder orders a host's routes as Envoy tries them: exact paths first, then longer prefixes.
func routeOrder(a, b HTTPRoute) int {
	ap, bp := matchPath(a), matchPath(b)
	switch {
	case a.Exact != b.Exact:
		if a.Exact {
			return -1
		}
		return 1
	case len(ap) != len(bp):
		return len(bp) - len(ap)
	}
	return strings.Compare(a.Path, b.Path)
}

// httpRoute is route r to its cluster, rewritten to its to when it has one.
func httpRoute(r HTTPRoute, timeout time.Duration) *routev3.Route {
	action := &routev3.RouteAction{
		ClusterSpecifier: &routev3.RouteAction_Cluster{Cluster: r.Cluster},
		// Only connect failures are retried: the request has not reached a backend yet.
		RetryPolicy: &routev3.RetryPolicy{RetryOn: "connect-failure", NumRetries: wrapperspb.UInt32(2)},
		// No overall deadline unless the listener sets one (Envoy's default is 15s):
		// uploads, reports, server-sent events and long polls run until done; the idle
		// timeout ends idle ones.
		Timeout: durationpb.New(timeout),
	}
	route := &routev3.Route{Match: pathMatch(r), Action: &routev3.Route_Route{Route: action}}
	if prefix := strings.TrimSuffix(matchPath(r), "/"); !r.Exact && r.To != "" {
		// prefix_rewrite would turn /x/y into //y with a by-segment match.
		action.RegexRewrite = &matcherv3.RegexMatchAndSubstitute{
			Pattern:      &matcherv3.RegexMatcher{Regex: "^" + regexp.QuoteMeta(prefix) + "/?(.*)"},
			Substitution: strings.TrimSuffix(r.To, "/") + "/\\1",
		}
		if prefix != "" {
			route.RequestHeadersToAdd = []*corev3.HeaderValueOption{{
				Header:       &corev3.HeaderValue{Key: "x-forwarded-prefix", Value: prefix},
				AppendAction: corev3.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
			}}
		}
	}
	return route
}

// matchPath is a route's path as matched: a prefix without its trailing "/" ("/" stays).
func matchPath(r HTTPRoute) string {
	if r.Exact || r.Path == "/" {
		return r.Path
	}
	return strings.TrimSuffix(r.Path, "/")
}

// pathMatch matches the path only (exact), everything ("/"), or the path and below it by segment.
func pathMatch(r HTTPRoute) *routev3.RouteMatch {
	p := matchPath(r)
	switch {
	case r.Exact:
		return &routev3.RouteMatch{PathSpecifier: &routev3.RouteMatch_Path{Path: p}}
	case p == "/":
		return &routev3.RouteMatch{PathSpecifier: &routev3.RouteMatch_Prefix{Prefix: "/"}}
	}
	return &routev3.RouteMatch{PathSpecifier: &routev3.RouteMatch_PathSeparatedPrefix{PathSeparatedPrefix: p}}
}
