// Rendering the clusters: the services behind the release proxies, with PROXY protocol when asked.

package envoy

import (
	"slices"
	"strings"
	"time"

	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpointv3 "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	dnscommonv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/clusters/common/dns/v3"
	dnsv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/clusters/dns/v3"
	caresv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/network/dns_resolver/cares/v3"
	proxyprotocolv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/proxy_protocol/v3"
	rawbufferv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/raw_buffer/v3"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// Clusters renders cds.yaml.
func Clusters(c Config) ([]byte, error) {
	items, err := clusterItems(c)
	if err != nil {
		return nil, err
	}
	return resources(items)
}

func clusterItems(c Config) ([]validated, error) {
	cs := slices.Clone(c.Clusters)
	slices.SortFunc(cs, func(a, b Cluster) int { return strings.Compare(a.Name, b.Name) })
	var items []validated
	for _, cl := range cs {
		item := &clusterv3.Cluster{
			Name:           cl.Name,
			ConnectTimeout: durationpb.New(time.Second),
			LoadAssignment: &endpointv3.ClusterLoadAssignment{
				ClusterName: cl.Name,
				Endpoints: []*endpointv3.LocalityLbEndpoints{{LbEndpoints: []*endpointv3.LbEndpoint{{
					HostIdentifier: &endpointv3.LbEndpoint_Endpoint{Endpoint: &endpointv3.Endpoint{Address: socketAddress(cl.Host, cl.Port)}},
				}}}},
			},
			// No active health checks: karga's own probe is the only health source (D44). It sees a
			// backend ready before Envoy routes to it, and Envoy's empty connections every 500ms made
			// sshd (PerSourcePenalties) and fail2ban lock out every client behind the proxy's address.
		}
		if cl.ProxyProtocol != "" {
			ts, err := proxyProtocolSocket(cl.ProxyProtocol)
			if err != nil {
				return nil, err
			}
			item.TransportSocket = ts
		}
		if cl.DNS {
			// The DnsCluster extension replaces the deprecated type/dns_refresh_rate fields.
			dns, err := backendDNS()
			if err != nil {
				return nil, err
			}
			item.ClusterDiscoveryType = &clusterv3.Cluster_ClusterType{ClusterType: &clusterv3.Cluster_CustomClusterType{
				Name: "envoy.cluster.dns", TypedConfig: dns,
			}}
		} else {
			item.ClusterDiscoveryType = &clusterv3.Cluster_Type{Type: clusterv3.Cluster_STATIC}
		}
		items = append(items, item)
	}
	return items, nil
}

// backendDNS resolves a backend's alias every second. While a recreated backend is gone, Docker's
// DNS passes its name on to the host's resolvers; c-ares' defaults (5s, 4 tries) then held one
// lookup for as long as a slow resolver took, and the new container went unseen meanwhile: a
// lookup gives up after a second, and a failed one is tried again after a second.
func backendDNS() (*anypb.Any, error) {
	cares, err := pack(&caresv3.CaresDnsResolverConfig{
		QueryTimeoutSeconds: wrapperspb.UInt64(1),
		QueryTries:          wrapperspb.UInt32(1),
	})
	if err != nil {
		return nil, err
	}
	return pack(&dnsv3.DnsCluster{
		DnsRefreshRate:  durationpb.New(time.Second),
		DnsLookupFamily: dnscommonv3.DnsLookupFamily_V4_ONLY,
		DnsFailureRefreshRate: &dnsv3.DnsCluster_RefreshRate{
			BaseInterval: durationpb.New(time.Second),
			MaxInterval:  durationpb.New(2 * time.Second),
		},
		TypedDnsResolverConfig: &corev3.TypedExtensionConfig{Name: "envoy.network.dns_resolver.cares", TypedConfig: cares},
	})
}

// proxyProtocolSocket sends a PROXY protocol header first on each upstream connection.
func proxyProtocolSocket(version string) (*corev3.TransportSocket, error) {
	v := corev3.ProxyProtocolConfig_V1
	if version == "v2" {
		v = corev3.ProxyProtocolConfig_V2
	}
	raw, err := pack(&rawbufferv3.RawBuffer{})
	if err != nil {
		return nil, err
	}
	tc, err := pack(&proxyprotocolv3.ProxyProtocolUpstreamTransport{
		Config:                  &corev3.ProxyProtocolConfig{Version: v},
		AllowUnspecifiedAddress: true,
		TransportSocket:         &corev3.TransportSocket{Name: "envoy.transport_sockets.raw_buffer", ConfigType: &corev3.TransportSocket_TypedConfig{TypedConfig: raw}},
	})
	if err != nil {
		return nil, err
	}
	return &corev3.TransportSocket{Name: "envoy.transport_sockets.upstream_proxy_protocol", ConfigType: &corev3.TransportSocket_TypedConfig{TypedConfig: tc}}, nil
}
