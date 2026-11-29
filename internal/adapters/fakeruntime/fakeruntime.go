// Package fakeruntime is an in-memory ports.Runtime for unit tests.
package fakeruntime

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/hasankaradmir/karga-server/internal/ports"
)

// Runtime is safe for concurrent use. Set Fail["<Op>:<name>"] to make an operation fail.
//
// A workload's container name ends with its digest (proxyops.WorkloadName): Calls record it
// without that suffix and Fail matches it with or without, so tests do not depend on digests.
// Containers returns the real names.
type Runtime struct {
	mu        sync.Mutex
	Images    map[string]bool
	Networks  map[string]ports.NetworkRequest
	Volumes   map[string]ports.VolumeRequest
	Workloads map[string]*Workload
	// ValidateExit and ValidateOutput are the exit code and log of an Envoy run with --mode validate.
	ValidateExit   int
	ValidateOutput string
	// Fail injects errors, e.g. Fail["StartWorkload:web-redis"] = errors.New("boom").
	Fail map[string]error
	// Calls records every operation as "<Op>:<name>" in order, container names without their digest
	// suffix; Raw records them with it.
	Calls []string
	Raw   []string
	// Health is the health a started workload with a healthcheck reports (default healthy).
	Health string
	// Capabilities overrides the reported capabilities when non-nil.
	Capabilities []string
	// Output is what Logs returns for a workload.
	Output map[string]string
	// Files holds file contents by workload and absolute path, for ExportPath and ImportPath; files
	// below a volume mount are in VolumeFiles, by volume and path in it, so they outlive containers.
	Files       map[string]map[string][]byte
	VolumeFiles map[string]map[string][]byte
	// ExecFunc answers Exec (default: no output, exit code 0).
	ExecFunc func(name string, opts ports.ExecOptions) int
	// ImageVolumes are the VOLUME paths of an image: a container gets an anonymous volume (named
	// "anon-<n>" in Volumes) for each one no mount covers.
	ImageVolumes map[string][]string
	anonymous    int
	// Home is the KARGA_HOME it labels what it creates with and lists (as docker.Runtime.WithHome).
	Home string
	// hangPulls makes a pull wait until its context ends (SetHangPulls).
	hangPulls bool
	// hangStarts makes a start wait until its context ends (SetHangStarts).
	hangStarts bool
	// IPs are the network addresses GetWorkload reports for a workload (network -> address).
	IPs map[string]map[string]string
	// EventsC, if set, is what Events streams; tests send to it.
	EventsC chan ports.RuntimeEvent
}

// Workload is a fake container. Aliases maps each attached network to the workload's DNS aliases.
type Workload struct {
	Request ports.WorkloadRequest
	State   string
	Aliases map[string][]string
	// OOMKilled and Restarts are reported by GetWorkload; tests set them.
	OOMKilled bool
	Restarts  int
	ExitCode  int
}

// New returns an empty runtime. Images listed in pulled are present locally.
func New(pulled ...string) *Runtime {
	r := &Runtime{
		Images:    map[string]bool{},
		Networks:  map[string]ports.NetworkRequest{},
		Volumes:   map[string]ports.VolumeRequest{},
		Workloads: map[string]*Workload{},
		Fail:      map[string]error{},
	}
	for _, i := range pulled {
		r.Images[i] = true
	}
	return r
}

func (r *Runtime) call(op, name string) error {
	key := op + ":" + unhashed(op, name)
	r.Calls = append(r.Calls, key)
	r.Raw = append(r.Raw, op+":"+name)
	if err, ok := r.Fail[op+":"+name]; ok {
		return err
	}
	return r.Fail[key]
}

// containerOps are the operations that name a container.
var containerOps = map[string]bool{"CreateWorkload": true, "StartWorkload": true, "StopWorkload": true,
	"DeleteWorkload": true, "GetWorkload": true, "Exec": true, "ExportPath": true, "ImportPath": true}

// workloadHash is the suffix proxyops.WorkloadName adds.
var workloadHash = regexp.MustCompile(`-[0-9a-f]{8}$`)

// unhashed drops the digest suffix from the container name of a container operation.
// shortcut: a workload named like "<x>-cafe1234" loses its last part too; no test names one so.
func unhashed(op, name string) string {
	if !containerOps[op] {
		return name
	}
	return workloadHash.ReplaceAllString(name, "")
}

// Name returns the container name of base ("<release>-<workload>", without the digest suffix),
// or base when no container matches.
func (r *Runtime) Name(base string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.Workloads[base]; ok {
		return base
	}
	for _, n := range slices.Sorted(maps.Keys(r.Workloads)) {
		if unhashed("GetWorkload", n) == base {
			return n
		}
	}
	return base
}

// Lookup returns the workload whose container is base (see Name).
func (r *Runtime) Lookup(base string) (*Workload, bool) {
	n := r.Name(base)
	r.mu.Lock()
	defer r.mu.Unlock()
	w, ok := r.Workloads[n]
	return w, ok
}

// Workload returns the workload whose container is base (see Name), nil if none.
func (r *Runtime) Workload(base string) *Workload {
	w, _ := r.Lookup(base)
	return w
}

// Containers returns the names of release's containers of workload (by label), sorted.
func (r *Runtime) Containers(release, workload string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for n, w := range r.Workloads {
		if l := w.Request.Labels; l[ports.LabelRelease] == release && l[ports.LabelKind] == "Workload" && l[ports.LabelName] == workload {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}

// WithGateway makes the runtime report the default capabilities plus karga's gateway, as Docker
// on Linux does. Use it with Proxies, which stands in for the Envoys' admin API.
func (r *Runtime) WithGateway() *Runtime {
	r.Capabilities = []string{
		ports.CapNetworkDriver("bridge"), ports.CapVolumeDriver("local"),
		ports.CapResourcesMemory, ports.CapResourcesCPU, ports.CapHealthcheckExec, ports.CapHostGateway,
	}
	return r
}

// Info implements ports.Runtime.
// SetHangPulls makes every pull of a missing image wait until its context ends (a registry that
// does not answer).
func (r *Runtime) SetHangPulls(hang bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hangPulls = hang
}

// SetHangStarts makes every start of a workload wait until its context ends (a daemon that does
// not answer).
func (r *Runtime) SetHangStarts(hang bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hangStarts = hang
}

// SetFail replaces Fail while the runtime is in use (Fail itself may be set before).
func (r *Runtime) SetFail(fail map[string]error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Fail = fail
}

func (r *Runtime) Info(context.Context) (ports.RuntimeInfo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.call("Info", ""); err != nil {
		return ports.RuntimeInfo{}, err
	}
	caps := r.Capabilities
	if caps == nil {
		caps = []string{
			ports.CapNetworkDriver("bridge"), ports.CapVolumeDriver("local"),
			ports.CapResourcesMemory, ports.CapResourcesCPU, ports.CapHealthcheckExec,
		}
	}
	return ports.RuntimeInfo{Name: "docker", Version: "fake", Capabilities: caps}, nil
}

// ListLabeled implements ports.Runtime.
func (r *Runtime) ListLabeled(_ context.Context, key string) ([]ports.Object, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []ports.Object
	for n, w := range r.Workloads {
		if _, ok := w.Request.Labels[key]; ok && w.Request.Labels[ports.LabelManaged] == "true" {
			out = append(out, ports.Object{Kind: ports.ObjectWorkload, Name: n, Labels: maps.Clone(w.Request.Labels)})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// PublishedPorts implements ports.Runtime.
func (r *Runtime) PublishedPorts(context.Context) ([]ports.PublishedPort, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []ports.PublishedPort
	for n, w := range r.Workloads {
		if w.State != ports.StateRunning {
			continue
		}
		for _, p := range w.Request.Ports {
			if p.HostPort != 0 {
				out = append(out, ports.PublishedPort{
					HostIP: p.HostIP, Port: p.HostPort, Protocol: p.Protocol,
					Release: w.Request.Labels[ports.LabelRelease], Workload: n,
				})
			}
		}
	}
	return out, nil
}

// ConnectNetwork implements ports.Runtime.
func (r *Runtime) ConnectNetwork(_ context.Context, workload, network string, aliases []string, ip string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.call("ConnectNetwork", workload+"@"+network+"="+strings.Join(aliases, ",")); err != nil {
		return err
	}
	w, ok := r.Workloads[workload]
	if !ok {
		return fmt.Errorf("workload %s: %w", workload, ports.ErrNotFound)
	}
	if _, ok := r.Networks[network]; !ok {
		return fmt.Errorf("network %s: %w", network, ports.ErrNotFound)
	}
	if _, attached := w.Aliases[network]; attached {
		return fmt.Errorf("workload %s already on network %s: %w", workload, network, ports.ErrConflict)
	}
	w.Aliases[network] = slices.Clone(aliases)
	if ip != "" {
		if r.IPs == nil {
			r.IPs = map[string]map[string]string{}
		}
		if r.IPs[workload] == nil {
			r.IPs[workload] = map[string]string{}
		}
		r.IPs[workload][network] = ip
	}
	return nil
}

// DisconnectNetwork implements ports.Runtime.
func (r *Runtime) DisconnectNetwork(_ context.Context, workload, network string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.call("DisconnectNetwork", workload+"@"+network); err != nil {
		return err
	}
	w, ok := r.Workloads[workload]
	if !ok {
		return fmt.Errorf("workload %s: %w", workload, ports.ErrNotFound)
	}
	delete(w.Aliases, network)
	return nil
}

// Events implements ports.Runtime: it streams EventsC (nothing when nil) until ctx is done.
func (r *Runtime) Events(ctx context.Context) (<-chan ports.RuntimeEvent, error) {
	out := make(chan ports.RuntimeEvent)
	r.mu.Lock()
	in := r.EventsC
	r.mu.Unlock()
	go func() {
		defer close(out)
		for {
			select {
			case <-ctx.Done():
				return
			case e, ok := <-in:
				if !ok {
					return
				}
				select {
				case out <- e:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out, nil
}
