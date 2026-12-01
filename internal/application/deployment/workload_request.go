package deployment

import (
	"fmt"
	"maps"
	"strconv"
	"time"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// workloadRequest builds the container of a workload. It publishes no port and gets no alias of its
// name: it answers to its revision's backend alias, meant for the release proxy, whether a Service
// targets it yet or not (a Service added later then needs no new container).
func (e *Env) workloadRequest(rel, name, container string, s *resource.WorkloadSpec, lbl map[string]string, paths map[planning.Key]string) (ports.WorkloadRequest, error) {
	wr := ports.WorkloadRequest{
		Name:          container,
		Labels:        lbl,
		Image:         s.Image,
		Command:       s.Command,
		Args:          s.Args,
		Env:           s.Environment,
		RestartPolicy: s.RestartPolicy,
		StopTimeout:   s.StopGrace(),
	}
	if len(s.EnvironmentFrom) > 0 {
		var err error
		if wr.Env, err = e.secretEnv(s, paths); err != nil {
			return wr, err
		}
	}
	for _, n := range s.Networks {
		wr.Networks = append(wr.Networks, release.RuntimeName(rel, n))
	}
	var err error
	if wr.Mounts, err = mountsOf(rel, s, paths); err != nil {
		return wr, err
	}
	rev, _ := strconv.Atoi(lbl[ports.LabelRevision])
	wr.Aliases = []string{planning.BackendAlias(name, rev)}
	wr.HealthCheck = execHealthCheck(s.HealthCheck)
	applySecurity(&wr, s.Security)
	applyLimits(&wr, s)
	return wr, nil
}

// secretEnv is s's environment with the values environmentFrom takes from Secrets. The values come
// from the Secret's materialized files: the stored manifest holds only the reference, and
// Materialize has registered them with the log redactor. On an error it returns what it has.
func (e *Env) secretEnv(s *resource.WorkloadSpec, paths map[planning.Key]string) (map[string]string, error) {
	env := maps.Clone(s.Environment)
	if env == nil {
		env = map[string]string{}
	}
	for _, ef := range s.EnvironmentFrom {
		dir, ok := paths[planning.Key{Kind: resource.KindSecret, Name: ef.Secret}]
		if !ok {
			return env, fmt.Errorf("environmentFrom %s: Secret %q was not materialized", ef.Name, ef.Secret)
		}
		v, err := e.files.Releases.ReadMounted(dir, ef.Key)
		if err != nil {
			return env, fmt.Errorf("environmentFrom %s: %w", ef.Name, err)
		}
		env[ef.Name] = string(v)
	}
	return env, nil
}

// mountsOf are s's mounts: volumes by their runtime name, Configs and Secrets from their
// materialized directories, read-only. On an error it returns what it has.
func mountsOf(rel string, s *resource.WorkloadSpec, paths map[planning.Key]string) ([]ports.Mount, error) {
	var out []ports.Mount
	for _, m := range s.Mounts {
		kind, target := m.Target()
		if kind == resource.KindVolume {
			out = append(out, ports.Mount{Type: ports.MountVolume, Source: release.RuntimeName(rel, target), Target: m.MountPath, ReadOnly: m.ReadOnly})
			continue
		}
		dir, ok := paths[planning.Key{Kind: kind, Name: target}]
		if !ok {
			return out, fmt.Errorf("mount %s: %s %q was not materialized", m.MountPath, kind, target)
		}
		out = append(out, ports.Mount{Type: ports.MountBind, Source: dir, Target: m.MountPath, ReadOnly: true})
	}
	return out, nil
}

// execHealthCheck is the runtime's health check of an exec check; karga runs tcp and http itself.
func execHealthCheck(hc *resource.HealthCheck) *ports.HealthCheck {
	if hc == nil || hc.Type != resource.HealthExec {
		return nil
	}
	// Durations were validated when the resource was decoded.
	interval, _ := time.ParseDuration(hc.Interval)
	timeout, _ := time.ParseDuration(hc.Timeout)
	start, _ := time.ParseDuration(hc.StartPeriod)
	return &ports.HealthCheck{Command: hc.Command, Interval: interval, Timeout: timeout, Retries: hc.Retries, StartPeriod: start}
}

// applySecurity sets wr's privileges: no new privileges unless sec turns them back on, its
// capabilities and user, and a read-only root filesystem with a /tmp.
func applySecurity(wr *ports.WorkloadRequest, sec *resource.Security) {
	wr.NoNewPrivileges = true
	if sec == nil {
		return
	}
	wr.NoNewPrivileges = sec.NoNewPrivileges == nil || *sec.NoNewPrivileges
	wr.CapDrop, wr.CapAdd, wr.User = sec.CapDrop, sec.CapAdd, sec.User
	if sec.ReadOnlyRootFilesystem {
		wr.ReadOnlyRootfs = true
		wr.Tmpfs = map[string]string{"/tmp": "rw,nosuid,nodev,size=64m"}
	}
}

// applyLimits sets wr's process, log, memory and CPU limits: s's, or karga's defaults.
func applyLimits(wr *ports.WorkloadRequest, s *resource.WorkloadSpec) {
	wr.PidsLimit = resource.DefaultPids
	wr.LogMaxSize, wr.LogMaxFiles = resource.DefaultLogMaxSize, resource.DefaultLogMaxFiles
	if l := s.Logging; l != nil && l.MaxSize != "" {
		wr.LogMaxSize, wr.LogMaxFiles = l.MaxSize, l.MaxFiles
	}
	r := s.Resources
	if r == nil {
		return
	}
	if r.Pids != nil {
		wr.PidsLimit = *r.Pids
	}
	// Decode validated both quantities; they parse.
	if r.Memory != "" {
		wr.MemoryBytes, _ = resource.ParseMemory(string(r.Memory))
	}
	if r.CPU != "" {
		wr.MilliCPU, _ = resource.ParseCPU(string(r.CPU))
	}
}
