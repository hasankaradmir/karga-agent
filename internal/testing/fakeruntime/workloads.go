package fakeruntime

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	pathpkg "path"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// CreateWorkload implements ports.Runtime.
func (r *Runtime) CreateWorkload(_ context.Context, req ports.WorkloadRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.call("CreateWorkload", req.Name); err != nil {
		return err
	}
	if err := req.Validate(); err != nil {
		return err
	}
	if _, ok := r.Workloads[req.Name]; ok {
		return fmt.Errorf("workload %s: %w", req.Name, ports.ErrConflict)
	}
	req.Labels = ports.WithHome(r.Home, req.Labels)
	if !r.Images[req.Image] {
		return fmt.Errorf("image %s: %w", req.Image, ports.ErrImageNotFound)
	}
	for _, n := range req.Networks {
		if _, ok := r.Networks[n]; !ok {
			return fmt.Errorf("network %s: %w", n, ports.ErrNotFound)
		}
	}
	w := &Workload{Request: req, State: ports.StateCreated, Aliases: map[string][]string{}}
	for _, n := range req.Networks {
		w.Aliases[n] = slices.Clone(req.Aliases)
	}
	for _, path := range r.ImageVolumes[req.Image] {
		if !slices.ContainsFunc(req.Mounts, func(m ports.Mount) bool { return m.Target == path }) {
			r.anonymous++
			name := fmt.Sprintf("anon-%d", r.anonymous)
			r.Volumes[name] = ports.VolumeRequest{Name: name}
			w.Request.Mounts = append(slices.Clone(w.Request.Mounts), ports.Mount{Type: ports.MountVolume, Source: name, Target: path})
		}
	}
	r.Workloads[req.Name] = w
	return nil
}

// StartWorkload implements ports.Runtime.
func (r *Runtime) StartWorkload(ctx context.Context, name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.call("StartWorkload", name); err != nil {
		return err
	}
	if r.hangStarts {
		return r.hang(ctx, name)
	}
	w, ok := r.Workloads[name]
	if !ok {
		return fmt.Errorf("workload %s: %w", name, ports.ErrNotFound)
	}
	if err := r.portInUse(name, w); err != nil {
		return err
	}
	if isValidate(w.Request.Command) {
		r.finishValidate(name, w)
		return nil
	}
	w.State = ports.StateRunning
	return nil
}

// hang waits, with r.mu let go, until ctx ends (SetHangStarts); r.mu is held again when it returns.
func (r *Runtime) hang(ctx context.Context, name string) error {
	r.mu.Unlock()
	<-ctx.Done()
	r.mu.Lock()
	return fmt.Errorf("start %s: %w", name, ctx.Err())
}

// portInUse refuses starting w when another running workload publishes one of its host ports.
func (r *Runtime) portInUse(name string, w *Workload) error {
	for _, p := range w.Request.Ports {
		if p.HostPort == 0 {
			continue
		}
		for otherName, o := range r.Workloads {
			if otherName == name || o.State != ports.StateRunning {
				continue
			}
			if slices.ContainsFunc(o.Request.Ports, func(op ports.PortBinding) bool { return op.HostPort == p.HostPort && op.Protocol == p.Protocol }) {
				return fmt.Errorf("port %d/%s: %w", p.HostPort, p.Protocol, ports.ErrPortInUse)
			}
		}
	}
	return nil
}

// isValidate reports whether cmd is Envoy's configuration check.
func isValidate(cmd []string) bool {
	return slices.Contains(cmd, "--mode") && slices.Contains(cmd, "validate")
}

// finishValidate runs Envoy's configuration check to its end at once, with ValidateExit and
// ValidateOutput.
func (r *Runtime) finishValidate(name string, w *Workload) {
	w.State, w.ExitCode = ports.StateExited, r.ValidateExit
	if r.Output == nil {
		r.Output = map[string]string{}
	}
	r.Output[name] = r.ValidateOutput
}

// StopWorkload implements ports.Runtime.
func (r *Runtime) StopWorkload(_ context.Context, name string, _ time.Duration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.call("StopWorkload", name); err != nil {
		return err
	}
	w, ok := r.Workloads[name]
	if !ok {
		return fmt.Errorf("workload %s: %w", name, ports.ErrNotFound)
	}
	w.State = ports.StateExited
	return nil
}

// DeleteWorkload implements ports.Runtime.
func (r *Runtime) DeleteWorkload(_ context.Context, name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.call("DeleteWorkload", name); err != nil {
		return err
	}
	delete(r.Workloads, name)
	return nil
}

// GetWorkload implements ports.Runtime.
func (r *Runtime) GetWorkload(ctx context.Context, name string) (ports.WorkloadStatus, error) {
	if err := ctx.Err(); err != nil { // as Docker's client: a stopped caller gets no answer
		return ports.WorkloadStatus{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.Fail["GetWorkload:"+name]; err != nil {
		return ports.WorkloadStatus{}, err
	}
	if err := r.Fail["GetWorkload:"+unhashed("GetWorkload", name)]; err != nil {
		return ports.WorkloadStatus{}, err
	}
	w, ok := r.Workloads[name]
	if !ok {
		return ports.WorkloadStatus{}, fmt.Errorf("workload %s: %w", name, ports.ErrNotFound)
	}
	health := ports.HealthNone
	if w.Request.HealthCheck != nil && w.State == ports.StateRunning {
		health = ports.HealthHealthy
		if r.Health != "" {
			health = r.Health
		}
	}
	lim := ports.Limits{MemoryBytes: w.Request.MemoryBytes, NanoCPUs: w.Request.MilliCPU * 1_000_000, Pids: w.Request.PidsLimit,
		LogMaxSize: w.Request.LogMaxSize, LogMaxFiles: w.Request.LogMaxFiles,
		NoNewPrivileges: w.Request.NoNewPrivileges, ReadOnlyRootfs: w.Request.ReadOnlyRootfs}
	if lim.MemoryBytes > 0 {
		lim.MemorySwapBytes = lim.MemoryBytes
	}
	var anon []ports.Mount
	for _, m := range w.Request.Mounts {
		if m.Type == ports.MountVolume && strings.HasPrefix(m.Source, "anon-") {
			anon = append(anon, m)
		}
	}
	return ports.WorkloadStatus{Name: name, State: w.State, Health: health, Labels: maps.Clone(w.Request.Labels), Limits: lim,
		ExitCode: w.ExitCode, OOMKilled: w.OOMKilled, RestartCount: w.Restarts, AnonymousVolumes: anon, IPs: maps.Clone(r.IPs[name])}, nil
}

// ListManaged implements ports.Runtime.
func (r *Runtime) ListManaged(_ context.Context, release string) ([]ports.Object, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []ports.Object
	add := func(kind, name string, labels map[string]string) {
		if labels[ports.LabelManaged] == "true" && labels[ports.LabelRelease] == release && ports.OfHome(r.Home, labels) {
			out = append(out, ports.Object{Kind: kind, Name: name, Labels: maps.Clone(labels)})
		}
	}
	for n, w := range r.Workloads {
		add(ports.ObjectWorkload, n, w.Request.Labels)
	}
	for n, v := range r.Networks {
		add(ports.ObjectNetwork, n, v.Labels)
	}
	for n, v := range r.Volumes {
		add(ports.ObjectVolume, n, v.Labels)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Kind+out[i].Name < out[j].Kind+out[j].Name })
	return out, nil
}

// Logs implements ports.Runtime: it writes the last tail lines of Output[name], or of Output under
// the name without its digest suffix (follow ends at once).
func (r *Runtime) Logs(ctx context.Context, name string, tail int, follow bool, w io.Writer) error {
	r.mu.Lock()
	out, ok := r.Output[name]
	if !ok {
		out = r.Output[unhashed("GetWorkload", name)]
	}
	_, exists := r.Workloads[name]
	r.mu.Unlock()
	if !exists {
		return fmt.Errorf("workload %s: %w", name, ports.ErrNotFound)
	}
	lines := strings.SplitAfter(out, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if tail >= 0 && len(lines) > tail {
		lines = lines[len(lines)-tail:]
	}
	_, err := io.WriteString(w, strings.Join(lines, ""))
	if err == nil && follow { // as Docker's: it follows until the caller stops
		<-ctx.Done()
	}
	return err
}

// Exec implements ports.Runtime.
func (r *Runtime) Exec(_ context.Context, name string, opts ports.ExecOptions) (int, error) {
	r.mu.Lock()
	err := r.call("Exec", name)
	w, ok := r.Workloads[name]
	fn := r.ExecFunc
	r.mu.Unlock()
	switch {
	case err != nil:
		return -1, err
	case !ok:
		return -1, fmt.Errorf("workload %s: %w", name, ports.ErrNotFound)
	case w.State != ports.StateRunning:
		return -1, fmt.Errorf("workload %s is not running: %w", name, ports.ErrConflict)
	case fn == nil:
		return 0, nil
	}
	return fn(name, opts), nil
}

// ExportPath implements ports.Runtime: files below path, as tar entries prefixed with its base name.
func (r *Runtime) ExportPath(_ context.Context, workload, path string, w io.Writer) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.call("ExportPath", workload); err != nil {
		return err
	}
	if _, ok := r.Workloads[workload]; !ok {
		return fmt.Errorf("workload %s: %w", workload, ports.ErrNotFound)
	}
	path = strings.TrimSuffix(path, "/")
	files := r.filesOf(workload)
	tw := tar.NewWriter(w)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		rel, ok := strings.CutPrefix(name, path+"/")
		if !ok {
			continue
		}
		data := files[name]
		if err := tw.WriteHeader(&tar.Header{Name: pathpkg.Base(path) + "/" + rel, Mode: 0o644, Size: int64(len(data))}); err != nil {
			return err
		}
		if _, err := tw.Write(data); err != nil {
			return err
		}
	}
	return tw.Close()
}

// ImportPath implements ports.Runtime: tar entries become files below dir.
func (r *Runtime) ImportPath(_ context.Context, workload, dir string, rd io.Reader) error {
	tr := tar.NewReader(rd)
	files := map[string][]byte{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if h.Typeflag == tar.TypeDir {
			continue
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return err
		}
		files[pathpkg.Join(dir, h.Name)] = data
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.call("ImportPath", workload); err != nil {
		return err
	}
	if _, ok := r.Workloads[workload]; !ok {
		return fmt.Errorf("workload %s: %w", workload, ports.ErrNotFound)
	}
	for abs, data := range files {
		store, key := r.fileStore(workload, abs)
		store[key] = data
	}
	return nil
}

// fileStore is where the file at abs of workload lives: its volume's files when a volume is mounted
// there, else the container's own.
func (r *Runtime) fileStore(workload, abs string) (map[string][]byte, string) {
	for _, m := range r.Workloads[workload].Request.Mounts {
		if rel, ok := strings.CutPrefix(abs, strings.TrimSuffix(m.Target, "/")+"/"); ok && m.Type == ports.MountVolume {
			if r.VolumeFiles == nil {
				r.VolumeFiles = map[string]map[string][]byte{}
			}
			if r.VolumeFiles[m.Source] == nil {
				r.VolumeFiles[m.Source] = map[string][]byte{}
			}
			return r.VolumeFiles[m.Source], rel
		}
	}
	if r.Files == nil {
		r.Files = map[string]map[string][]byte{}
	}
	if r.Files[workload] == nil {
		r.Files[workload] = map[string][]byte{}
	}
	return r.Files[workload], abs
}

// filesOf is every file workload sees, by absolute path: its own and those of its volumes.
func (r *Runtime) filesOf(workload string) map[string][]byte {
	out := maps.Clone(r.Files[workload])
	if out == nil {
		out = map[string][]byte{}
	}
	for _, m := range r.Workloads[workload].Request.Mounts {
		if m.Type != ports.MountVolume {
			continue
		}
		for rel, data := range r.VolumeFiles[m.Source] {
			out[strings.TrimSuffix(m.Target, "/")+"/"+rel] = data
		}
	}
	return out
}
