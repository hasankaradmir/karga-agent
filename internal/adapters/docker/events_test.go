package docker

import (
	"maps"
	"net/netip"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"

	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// Container events become RuntimeEvents: only the actions the reconciler acts on, of containers of
// this KARGA_HOME (or unmarked).
func TestEventOf(t *testing.T) {
	r := &Runtime{home: "/h"}
	msg := func(action, home string) events.Message {
		attrs := map[string]string{"name": "app-1", ports.LabelRelease: "app"}
		if home != "" {
			attrs[ports.LabelHome] = home
		}
		return events.Message{Action: events.Action(action), Actor: events.Actor{Attributes: attrs}}
	}
	for _, c := range []struct {
		action, home string
		want         string // the event's action; "" for none
	}{
		{"die", "", "die"}, {"oom", "/h", "oom"}, {"destroy", "", "destroy"}, {"stop", "", "stop"}, {"start", "", "start"},
		{"health_status: unhealthy", "", "unhealthy"}, {"health_status: healthy", "", ""}, {"create", "", ""}, {"die", "/other", ""},
	} {
		e, ok := r.eventOf(msg(c.action, c.home))
		if got := map[bool]string{true: e.Action}[ok]; got != c.want {
			t.Errorf("%s (home %q): %q, want %q", c.action, c.home, got, c.want)
		}
		if ok && (e.Release != "app" || e.Container != "app-1") {
			t.Errorf("%s: %+v", c.action, e)
		}
	}
}

// GetWorkload reads what Docker's inspect reports through pure helpers.
func TestInspectHelpers(t *testing.T) {
	st := ports.WorkloadStatus{Health: ports.HealthNone}
	applyState(&st, &container.State{Status: "running", ExitCode: 3, OOMKilled: true, Health: &container.Health{Status: "healthy"}})
	if st.State != "running" || st.ExitCode != 3 || !st.OOMKilled || st.Health != "healthy" {
		t.Errorf("state: %+v", st)
	}
	st = ports.WorkloadStatus{Health: ports.HealthNone}
	applyState(&st, &container.State{Status: "exited", Health: &container.Health{}})
	if st.Health != ports.HealthNone {
		t.Errorf("no health status: %q", st.Health)
	}
	if ips := networkIPs(&container.NetworkSettings{Networks: map[string]*network.EndpointSettings{"a": nil, "b": {}}}); ips != nil {
		t.Errorf("no address: %v", ips)
	}
	ips := networkIPs(&container.NetworkSettings{Networks: map[string]*network.EndpointSettings{"a": {IPAddress: netip.MustParseAddr("10.0.0.2")}, "b": {}}})
	if !maps.Equal(ips, map[string]string{"a": "10.0.0.2"}) {
		t.Errorf("ips: %v", ips)
	}
	pids := int64(64)
	l := limitsOf(&container.HostConfig{Resources: container.Resources{Memory: 5, MemorySwap: 5, NanoCPUs: 7, PidsLimit: &pids},
		LogConfig: container.LogConfig{Config: map[string]string{"max-size": "10m", "max-file": "3"}}, SecurityOpt: []string{"no-new-privileges:true"}, ReadonlyRootfs: true})
	if l != (ports.Limits{MemoryBytes: 5, MemorySwapBytes: 5, NanoCPUs: 7, Pids: 64, LogMaxSize: "10m", LogMaxFiles: 3, NoNewPrivileges: true, ReadOnlyRootfs: true}) {
		t.Errorf("limits: %+v", l)
	}
	anon := strings.Repeat("ab", 32)
	got := anonymousVolumes([]container.MountPoint{{Type: mount.TypeVolume, Name: anon, Destination: "/data", RW: true},
		{Type: mount.TypeVolume, Name: "named", Destination: "/n"}, {Type: mount.TypeBind, Name: anon, Destination: "/b"}})
	if len(got) != 1 || got[0] != (ports.Mount{Type: ports.MountVolume, Source: anon, Target: "/data"}) {
		t.Errorf("anonymous volumes: %+v", got)
	}
}
