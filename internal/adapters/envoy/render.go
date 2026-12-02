package envoy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"

	bootstrapv3 "github.com/envoyproxy/go-control-plane/envoy/config/bootstrap/v3"
	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	listenerv3 "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	discoveryv3 "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

// Listeners and clusters are built as Envoy's own protobuf types and validated with the
// constraints Envoy itself enforces, so a mistake fails here with a clear message instead of
// Envoy silently rejecting the file.

// validated is a generated message with protoc-gen-validate rules.
type validated interface {
	proto.Message
	ValidateAll() error
}

// pack validates m and wraps it for a typed_config field.
func pack(m validated) (*anypb.Any, error) {
	if err := m.ValidateAll(); err != nil {
		return nil, fmt.Errorf("envoy config: %w", err)
	}
	return anypb.New(m)
}

func socketAddress(host string, port int) *corev3.Address {
	return &corev3.Address{Address: &corev3.Address_SocketAddress{SocketAddress: &corev3.SocketAddress{
		Address: host, PortSpecifier: &corev3.SocketAddress_PortValue{PortValue: uint32(port)},
	}}}
}

// StreamIdleTimeout closes an HTTP stream (a request, a WebSocket) that sends nothing either way.
const StreamIdleTimeout = 5 * time.Minute

// Limits against slow or idle clients (SI-05), after Envoy's edge proxy guidance: a client must send
// its request headers within RequestHeadersTimeout, a connection without requests is closed after
// ConnectionIdleTimeout, and a connection buffers at most ConnectionBufferBytes (a listener's body
// limit buffers more for its requests).
const (
	RequestHeadersTimeout = 10 * time.Second
	ConnectionIdleTimeout = time.Hour
	ConnectionBufferBytes = 32 << 10
)

// ValidationBootstrap is a bootstrap with cfg's listeners and clusters as static resources, for
// `envoy --mode validate`, which checks static configuration only (not file-based LDS/CDS). It
// does not bind anything: an address or port that cannot be bound passes.
func ValidationBootstrap(c Config) ([]byte, error) {
	ls, err := listenerItems(c)
	if err != nil {
		return nil, err
	}
	cs, err := clusterItems(c)
	if err != nil {
		return nil, err
	}
	static := &bootstrapv3.Bootstrap_StaticResources{}
	for _, l := range ls {
		static.Listeners = append(static.Listeners, l.(*listenerv3.Listener))
	}
	for _, cl := range cs {
		static.Clusters = append(static.Clusters, cl.(*clusterv3.Cluster))
	}
	b := &bootstrapv3.Bootstrap{Node: &corev3.Node{Id: "validate", Cluster: "karga"}, StaticResources: static}
	if err := b.ValidateAll(); err != nil {
		return nil, fmt.Errorf("envoy config: %w", err)
	}
	raw, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(b)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	return toYAML(numbers(doc))
}

// resources validates items and writes them as a discovery response, the file format of
// path_config_source. protojson output is normalized (it varies whitespace on purpose) so equal
// configs give equal files.
func resources(items []validated) ([]byte, error) {
	resp := &discoveryv3.DiscoveryResponse{}
	for _, it := range items {
		if err := it.ValidateAll(); err != nil {
			return nil, fmt.Errorf("envoy config: %w", err)
		}
		a, err := anypb.New(it)
		if err != nil {
			return nil, err
		}
		resp.Resources = append(resp.Resources, a)
	}
	raw, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(resp)
	if err != nil {
		return nil, err
	}
	if len(resp.Resources) == 0 {
		raw = []byte(`{"resources":[]}`)
	}
	// Envoy's own JSON mapping, stored as YAML.
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	return toYAML(numbers(doc))
}

// numbers turns JSON numbers into ints or floats, so YAML writes them as numbers.
func numbers(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, c := range t {
			t[k] = numbers(c)
		}
	case []any:
		for i, c := range t {
			t[i] = numbers(c)
		}
	case json.Number:
		if i, err := t.Int64(); err == nil {
			return i
		}
		f, _ := t.Float64()
		return f
	}
	return v
}
