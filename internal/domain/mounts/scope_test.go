package mounts

import (
	"slices"
	"testing"

	"github.com/hasankaradmir/karga-sdk/resource"
)

func TestWithDependents(t *testing.T) {
	wl := func(name string, deps ...string) resource.Resource {
		return resource.Resource{Kind: resource.KindWorkload, Metadata: resource.Metadata{Name: name}, Spec: &resource.WorkloadSpec{Image: "i", DependsOn: deps}}
	}
	svc := func(name, workload string) resource.Resource {
		return resource.Resource{Kind: resource.KindService, Metadata: resource.Metadata{Name: name}, Spec: &resource.ServiceSpec{Workload: workload}}
	}
	rs := []resource.Resource{
		wl("worker", "app"), wl("app", "db"), wl("db"), wl("web"), wl("cache"),
		svc("db", "db"), svc("app", "app"), svc("cache", "cache"),
	}
	got, err := WithDependents(rs, []string{"db"})
	if err != nil || !slices.Equal(got, []string{"db", "app", "worker"}) {
		t.Fatalf("dependents of db: %v %v", got, err)
	}
	if got, _ := WithDependents(rs, []string{"web"}); !slices.Equal(got, []string{"web"}) {
		t.Fatalf("nothing depends on web: %v", got)
	}
	if got, _ := WithDependents(append(rs, wl("lonely", "nosuch")), []string{"db", "cache"}); !slices.Equal(got, []string{"cache", "db", "app", "worker"}) {
		t.Fatalf("two at once, a dependency on no Service: %v", got)
	}
	cycle := []resource.Resource{wl("a", "b"), wl("b", "a"), svc("a", "a"), svc("b", "b")}
	if _, err := WithDependents(cycle, []string{"a"}); err == nil {
		t.Fatal("a cycle: no error")
	}
}
