// Package edge runs the edge network (D42): the network the gateway reaches the release proxies
// on, and the pair of addresses each release's proxies get on it.
package edge

import (
	"context"
	"errors"
	"fmt"
	"net/netip"

	"go.yaml.in/yaml/v3"

	"github.com/hasankaradmir/karga-agent/internal/application/journal"
	"github.com/hasankaradmir/karga-agent/internal/domain/addressing"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// The gateway reaches the release proxies on the edge network (D42): one bridge every proxy joins
// at a fixed address, with traffic between its containers off (releases stay apart) and no way
// out (internal); the machine, so the gateway in its network namespace, reaches every address on it.
const (
	Network = "karga-edge"
	// LabelIP on a release proxy container is its address on the edge network.
	LabelIP = "io.karga.edge-ip"
)

// Runtime is what the edge network needs of a container runtime.
type Runtime interface {
	CreateNetwork(ctx context.Context, req ports.NetworkRequest) error
	ListLabeled(ctx context.Context, key string) ([]ports.Object, error)
}

// Ensure creates the edge network with subnet unless it exists. A network made with another
// subnet shows when a proxy is connected at an address outside it.
func Ensure(ctx context.Context, rt Runtime, subnet string) error {
	err := rt.CreateNetwork(ctx, ports.NetworkRequest{
		Name: Network, Driver: "bridge", Internal: true, Subnet: subnet,
		Labels: map[string]string{ports.LabelManaged: "true", ports.LabelComponent: "edge"}, Isolated: true,
	})
	if errors.Is(err, ports.ErrConflict) {
		return nil
	}
	return err
}

// edgeState is $KARGA_HOME/edge.yaml: each release's pair of addresses, and where the next pair
// is looked for.
type edgeState struct {
	Next     uint32              `yaml:"next"`
	Releases map[string][]string `yaml:"releases,omitempty"`
}

func readEdge(files ports.GatewayFiles) (edgeState, error) {
	var s edgeState
	data, err := files.ReadEdge()
	if err != nil || data == nil {
		return s, err
	}
	if err := yaml.Unmarshal(data, &s); err != nil {
		return s, fmt.Errorf("edge addresses: %w", err)
	}
	return s, nil
}

func writeEdge(files ports.GatewayFiles, s edgeState) error {
	data, err := yaml.Marshal(s)
	if err != nil {
		return err
	}
	return files.WriteEdge(data)
}

// IP returns the edge address for a new proxy of release rel: of the release's pair, the one
// avoid (the address of the proxy it replaces, if any) does not hold. A release gets its pair the
// first time: the next two free addresses after the last pair given, so an address left by a
// release is not given again for long.
func IP(ctx context.Context, rt Runtime, files ports.GatewayFiles, subnet, rel, avoid string) (string, error) {
	ctx, unlock, err := journal.LockGateway(ctx, files)
	if err != nil {
		return "", err
	}
	defer unlock()
	s, err := readEdge(files)
	if err != nil {
		return "", err
	}
	pair := s.Releases[rel]
	if len(pair) != 2 {
		if pair, err = allocatePair(ctx, rt, &s, subnet); err != nil {
			return "", err
		}
		if s.Releases == nil {
			s.Releases = map[string][]string{}
		}
		s.Releases[rel] = pair
		if err := writeEdge(files, s); err != nil {
			return "", err
		}
	}
	if pair[0] == avoid {
		return pair[1], nil
	}
	return pair[0], nil
}

// Release forgets the pair of a release that has no proxy any more.
func Release(ctx context.Context, files ports.GatewayFiles, rel string) error {
	_, unlock, err := journal.LockGateway(ctx, files)
	if err != nil {
		return err
	}
	defer unlock()
	s, err := readEdge(files)
	if err != nil || s.Releases[rel] == nil {
		return err
	}
	delete(s.Releases, rel)
	return writeEdge(files, s)
}

// allocatePair takes the next two free addresses of subnet from s.Next on (addressing.PickPair):
// free of the pairs given and of the addresses proxies hold.
func allocatePair(ctx context.Context, rt Runtime, s *edgeState, subnet string) ([]string, error) {
	if _, err := netip.ParsePrefix(subnet); err != nil { // before listing the proxies, as ever
		return nil, err
	}
	used := map[string]bool{}
	for _, p := range s.Releases {
		for _, ip := range p {
			used[ip] = true
		}
	}
	objs, err := rt.ListLabeled(ctx, LabelIP)
	if err != nil {
		return nil, err
	}
	for _, o := range objs {
		used[o.Labels[LabelIP]] = true
	}
	pair, next, err := addressing.PickPair(subnet, used, s.Next)
	if err != nil {
		return nil, err
	}
	s.Next = next
	return pair, nil
}
