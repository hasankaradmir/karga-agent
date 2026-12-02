package docker

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/hasankaradmir/karga-agent/internal/ports"
)

var restartModes = map[string]container.RestartPolicyMode{
	"always":         container.RestartPolicyAlways,
	"on-failure":     container.RestartPolicyOnFailure,
	"unless-stopped": container.RestartPolicyUnlessStopped,
	"never":          container.RestartPolicyDisabled,
	"":               container.RestartPolicyDisabled,
}

// CreateWorkload implements ports.Runtime.
func (r *Runtime) CreateWorkload(ctx context.Context, req ports.WorkloadRequest) error {
	ctx, cancel := bounded(ctx, callTimeout)
	defer cancel()
	if err := req.Validate(); err != nil {
		return err
	}
	req.Labels = ports.WithHome(r.home, req.Labels)
	opts, err := createOptions(req)
	if err != nil {
		return err
	}
	if _, err := r.c.ContainerCreate(ctx, opts); err != nil {
		return wrap(err, "create workload "+req.Name)
	}
	for _, n := range req.Networks[min(1, len(req.Networks)):] {
		if _, err := r.c.NetworkConnect(ctx, n, client.NetworkConnectOptions{
			Container: req.Name, EndpointConfig: &network.EndpointSettings{Aliases: req.Aliases},
		}); err != nil {
			// Do not leave a half-configured container behind.
			_ = r.DeleteWorkload(ctx, req.Name)
			return wrap(err, fmt.Sprintf("connect workload %s to network %s", req.Name, n))
		}
	}
	return nil
}

// createOptions is what Docker is asked to create for req: the container, its host settings and
// its first network (the others are connected after). req is valid (Validate).
func createOptions(req ports.WorkloadRequest) (client.ContainerCreateOptions, error) {
	mode, ok := restartModes[req.RestartPolicy]
	if !ok {
		return client.ContainerCreateOptions{}, fmt.Errorf("create workload %s: unknown restart policy %q", req.Name, req.RestartPolicy)
	}
	cfg := containerConfig(req)
	host := hostConfig(req, mode)
	if err := bindPorts(req, cfg, host); err != nil {
		return client.ContainerCreateOptions{}, err
	}
	return client.ContainerCreateOptions{Name: req.Name, Config: cfg, HostConfig: host, NetworkingConfig: networking(req, host)}, nil
}

// containerConfig is the container's own settings: image, command, environment, labels, user,
// stop timeout and health check.
func containerConfig(req ports.WorkloadRequest) *container.Config {
	cfg := &container.Config{
		Image:        req.Image,
		Cmd:          append(append([]string{}, req.Command...), req.Args...),
		Env:          envList(req.Env),
		Labels:       req.Labels,
		User:         req.User,
		ExposedPorts: network.PortSet{},
	}
	if req.StopTimeout > 0 {
		secs := int(req.StopTimeout.Seconds())
		cfg.StopTimeout = &secs
	}
	if hc := req.HealthCheck; hc != nil {
		cfg.Healthcheck = &container.HealthConfig{
			Test: append([]string{"CMD"}, hc.Command...), Interval: hc.Interval, Timeout: hc.Timeout, Retries: hc.Retries,
			StartPeriod: hc.StartPeriod,
		}
	}
	return cfg
}

// hostConfig is what the host gives the container: restart policy mode, resources, capabilities,
// mounts, logging and hardening.
func hostConfig(req ports.WorkloadRequest, mode container.RestartPolicyMode) *container.HostConfig {
	host := &container.HostConfig{
		PortBindings:  network.PortMap{},
		RestartPolicy: container.RestartPolicy{Name: mode},
		Resources:     container.Resources{Memory: req.MemoryBytes, NanoCPUs: req.MilliCPU * 1_000_000},
		Sysctls:       req.Sysctls,
		CapAdd:        req.CapAdd,
		CapDrop:       req.CapDrop,
		// Explicit even though these are Docker defaults.
		Privileged: false,
		Mounts:     mounts(req.Mounts),
	}
	if req.MemoryBytes > 0 {
		host.MemorySwap = req.MemoryBytes // no swap beyond the memory limit
	}
	if req.PidsLimit > 0 {
		host.PidsLimit = &req.PidsLimit
	}
	if req.LogMaxSize != "" {
		// json-file regardless of the daemon default: it is what rotation and `karga logs` rely on.
		host.LogConfig = container.LogConfig{Type: "json-file", Config: map[string]string{
			"max-size": req.LogMaxSize, "max-file": strconv.Itoa(max(1, req.LogMaxFiles)),
		}}
	}
	if req.NoNewPrivileges {
		host.SecurityOpt = []string{"no-new-privileges"}
	}
	host.ReadonlyRootfs, host.Tmpfs = req.ReadOnlyRootfs, req.Tmpfs
	return host
}

// mounts are Docker's mounts of ms; nil when there are none.
func mounts(ms []ports.Mount) []mount.Mount {
	var out []mount.Mount
	for _, m := range ms {
		t := mount.TypeVolume
		if m.Type == ports.MountBind {
			t = mount.TypeBind
		}
		out = append(out, mount.Mount{Type: t, Source: m.Source, Target: m.Target, ReadOnly: m.ReadOnly})
	}
	return out
}

// bindPorts exposes req's ports in cfg and publishes those with a host port in host.
func bindPorts(req ports.WorkloadRequest, cfg *container.Config, host *container.HostConfig) error {
	for _, p := range req.Ports {
		port, ok := network.PortFrom(uint16(p.ContainerPort), network.IPProtocol(p.Protocol))
		if !ok {
			return fmt.Errorf("create workload %s: invalid port %d/%s", req.Name, p.ContainerPort, p.Protocol)
		}
		cfg.ExposedPorts[port] = struct{}{}
		if p.HostPort == 0 {
			continue
		}
		ip, err := netip.ParseAddr(p.HostIP)
		if err != nil {
			return fmt.Errorf("create workload %s: host IP %q: %w", req.Name, p.HostIP, err)
		}
		host.PortBindings[port] = append(host.PortBindings[port], network.PortBinding{HostIP: ip, HostPort: strconv.Itoa(p.HostPort)})
	}
	return nil
}

// networking puts the container in the host's network namespace, or on its first network with its
// aliases (the others are connected after).
func networking(req ports.WorkloadRequest, host *container.HostConfig) *network.NetworkingConfig {
	if req.HostNetwork {
		host.NetworkMode = network.NetworkHost
		return nil
	}
	if len(req.Networks) == 0 {
		return nil
	}
	host.NetworkMode = container.NetworkMode(req.Networks[0])
	return &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{
		req.Networks[0]: {Aliases: req.Aliases},
	}}
}

func envList(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

// StartWorkload implements ports.Runtime.
func (r *Runtime) StartWorkload(ctx context.Context, name string) error {
	ctx, cancel := bounded(ctx, callTimeout)
	defer cancel()
	_, err := r.c.ContainerStart(ctx, name, client.ContainerStartOptions{})
	err = wrap(err, "start workload "+name)
	if errors.Is(err, ports.ErrPortInUse) {
		return fmt.Errorf("%w (another process or container uses a published host port)", err)
	}
	return err
}

// StopWorkload implements ports.Runtime.
func (r *Runtime) StopWorkload(ctx context.Context, name string, timeout time.Duration) error {
	ctx, cancel := bounded(ctx, timeout+callTimeout)
	defer cancel()
	var opts client.ContainerStopOptions
	if timeout > 0 {
		secs := int(timeout.Seconds())
		opts.Timeout = &secs
	}
	_, err := r.c.ContainerStop(ctx, name, opts)
	return wrap(err, "stop workload "+name)
}

// DeleteWorkload implements ports.Runtime.
func (r *Runtime) DeleteWorkload(ctx context.Context, name string) error {
	ctx, cancel := bounded(ctx, callTimeout)
	defer cancel()
	// Anonymous volumes stay too: a recreate moves them to the new container.
	_, err := r.c.ContainerRemove(ctx, name, client.ContainerRemoveOptions{Force: true})
	return ignoreNotFound(wrap(err, "delete workload "+name))
}

// GetWorkload implements ports.Runtime.
func (r *Runtime) GetWorkload(ctx context.Context, name string) (ports.WorkloadStatus, error) {
	ctx, cancel := bounded(ctx, callTimeout)
	defer cancel()
	res, err := r.c.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		return ports.WorkloadStatus{}, wrap(err, "inspect workload "+name)
	}
	st := ports.WorkloadStatus{Name: name, Health: ports.HealthNone, RestartCount: res.Container.RestartCount}
	if s := res.Container.State; s != nil {
		applyState(&st, s)
	}
	if ns := res.Container.NetworkSettings; ns != nil {
		st.IPs = networkIPs(ns)
	}
	if h := res.Container.HostConfig; h != nil {
		st.Limits = limitsOf(h)
	}
	if res.Container.Config != nil {
		st.Labels = res.Container.Config.Labels
	}
	st.AnonymousVolumes = anonymousVolumes(res.Container.Mounts)
	return st, nil
}

// applyState sets st's state, exit code, OOM kill and health from Docker's state s.
func applyState(st *ports.WorkloadStatus, s *container.State) {
	st.State = string(s.Status)
	st.ExitCode = s.ExitCode
	st.OOMKilled = s.OOMKilled
	if s.Health != nil && s.Health.Status != "" {
		st.Health = string(s.Health.Status)
	}
}

// networkIPs are a container's addresses by network; nil when it has none.
func networkIPs(ns *container.NetworkSettings) map[string]string {
	var ips map[string]string
	for n, ep := range ns.Networks {
		if ep == nil || !ep.IPAddress.IsValid() {
			continue
		}
		if ips == nil {
			ips = map[string]string{}
		}
		ips[n] = ep.IPAddress.String()
	}
	return ips
}

// limitsOf are the limits Docker applies to a container, as its host config says.
func limitsOf(h *container.HostConfig) ports.Limits {
	l := ports.Limits{MemoryBytes: h.Memory, MemorySwapBytes: h.MemorySwap, NanoCPUs: h.NanoCPUs}
	if h.PidsLimit != nil {
		l.Pids = *h.PidsLimit
	}
	l.LogMaxSize = h.LogConfig.Config["max-size"]
	l.NoNewPrivileges = slices.ContainsFunc(h.SecurityOpt, func(o string) bool { return strings.HasPrefix(o, "no-new-privileges") })
	l.ReadOnlyRootfs = h.ReadonlyRootfs
	l.LogMaxFiles, _ = strconv.Atoi(h.LogConfig.Config["max-file"])
	return l
}

// anonymousVolumes are the volumes Docker made for a container (VOLUME paths no mount covers).
func anonymousVolumes(ms []container.MountPoint) []ports.Mount {
	var out []ports.Mount
	for _, m := range ms {
		if m.Type == mount.TypeVolume && anonymous(m.Name) {
			out = append(out, ports.Mount{Type: ports.MountVolume, Source: m.Name, Target: m.Destination, ReadOnly: !m.RW})
		}
	}
	return out
}

// anonymous reports whether a volume name is one Docker generated: 64 hex digits.
func anonymous(name string) bool {
	if len(name) != 64 {
		return false
	}
	_, err := hex.DecodeString(name)
	return err == nil
}

// Logs implements ports.Runtime.
func (r *Runtime) Logs(ctx context.Context, name string, tail int, follow bool, w io.Writer) error {
	t := "all"
	if tail >= 0 {
		t = strconv.Itoa(tail)
	}
	rc, err := r.c.ContainerLogs(ctx, name, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Tail: t, Follow: follow})
	if err != nil {
		return wrap(err, "logs of "+name)
	}
	defer func() { _ = rc.Close() }()
	// Containers without a TTY multiplex stdout and stderr.
	if _, err := stdcopy.StdCopy(w, w, rc); err != nil && ctx.Err() == nil {
		return fmt.Errorf("logs of %s: %w", name, err)
	}
	return nil
}

// Exec implements ports.Runtime.
func (r *Runtime) Exec(ctx context.Context, name string, o ports.ExecOptions) (int, error) {
	size := client.ConsoleSize{Height: o.Height, Width: o.Width}
	cr, err := r.c.ExecCreate(ctx, name, client.ExecCreateOptions{
		Cmd: o.Cmd, TTY: o.TTY, AttachStdin: o.Stdin != nil, AttachStdout: true, AttachStderr: true, ConsoleSize: size,
	})
	if err != nil {
		return -1, wrap(err, "exec in "+name)
	}
	at, err := r.c.ExecAttach(ctx, cr.ID, client.ExecAttachOptions{TTY: o.TTY, ConsoleSize: size})
	if err != nil {
		return -1, wrap(err, "attach to exec in "+name)
	}
	defer at.Close()
	if canceled, err := r.streamExec(ctx, cr.ID, at, o); canceled {
		return -1, err
	} else if err != nil {
		return -1, fmt.Errorf("exec in %s: %w", name, err)
	}
	return r.execExit(ctx, cr.ID, name)
}

// streamExec passes resizes and stdin to exec id, and its output to o's writers until it ends; when
// ctx ends first, canceled is set and err is ctx.Err().
func (r *Runtime) streamExec(ctx context.Context, id string, at client.ExecAttachResult, o ports.ExecOptions) (canceled bool, err error) {
	if o.Resize != nil {
		go func() {
			for sz := range o.Resize {
				_, _ = r.c.ExecResize(ctx, id, client.ExecResizeOptions{Width: sz[0], Height: sz[1]})
			}
		}()
	}
	if o.Stdin != nil {
		go func() {
			_, _ = io.Copy(at.Conn, o.Stdin)
			_ = at.CloseWrite()
		}()
	}
	done := make(chan error, 1)
	go func() {
		var err error
		if o.TTY {
			_, err = io.Copy(o.Stdout, at.Reader)
		} else {
			_, err = stdcopy.StdCopy(o.Stdout, o.Stderr, at.Reader)
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, io.EOF) {
			return false, err
		}
		return false, nil
	case <-ctx.Done():
		return true, ctx.Err()
	}
}

// execExit is exec id's exit code: the output ends a moment before the process is reported as exited.
func (r *Runtime) execExit(ctx context.Context, id, name string) (int, error) {
	for range 50 {
		ins, err := r.c.ExecInspect(ctx, id, client.ExecInspectOptions{})
		if err != nil {
			return -1, wrap(err, "inspect exec in "+name)
		}
		if !ins.Running {
			return ins.ExitCode, nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return -1, fmt.Errorf("exec in %s: still running after its output ended", name)
}

// ExportPath implements ports.Runtime.
func (r *Runtime) ExportPath(ctx context.Context, workload, path string, w io.Writer) error {
	res, err := r.c.CopyFromContainer(ctx, workload, client.CopyFromContainerOptions{SourcePath: path})
	if err != nil {
		return wrap(err, fmt.Sprintf("copy %s from %s", path, workload))
	}
	defer func() { _ = res.Content.Close() }()
	_, err = io.Copy(w, res.Content)
	return err
}

// ImportPath implements ports.Runtime.
func (r *Runtime) ImportPath(ctx context.Context, workload, dir string, rd io.Reader) error {
	_, err := r.c.CopyToContainer(ctx, workload, client.CopyToContainerOptions{DestinationPath: dir, Content: rd, CopyUIDGID: true})
	return wrap(err, fmt.Sprintf("copy into %s of %s", dir, workload))
}

// ConnectNetwork implements ports.Runtime.
func (r *Runtime) ConnectNetwork(ctx context.Context, workload, net string, aliases []string, ip string) error {
	ctx, cancel := bounded(ctx, callTimeout)
	defer cancel()
	ep := &network.EndpointSettings{Aliases: aliases}
	if ip != "" {
		addr, err := netip.ParseAddr(ip)
		if err != nil {
			return fmt.Errorf("connect workload %s to network %s: address %q: %w", workload, net, ip, ports.ErrInvalid)
		}
		ep.IPAMConfig = &network.EndpointIPAMConfig{IPv4Address: addr}
	}
	_, err := r.c.NetworkConnect(ctx, net, client.NetworkConnectOptions{Container: workload, EndpointConfig: ep})
	return wrap(err, fmt.Sprintf("connect workload %s to network %s", workload, net))
}
