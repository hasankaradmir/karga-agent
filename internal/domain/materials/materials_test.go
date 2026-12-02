package materials

import (
	"reflect"
	"testing"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
)

func TestDirsOf(t *testing.T) {
	res := func(kind resource.Kind, name string, spec resource.Spec) resource.Resource {
		return resource.Resource{Kind: kind, Metadata: resource.Metadata{Name: name}, Spec: spec}
	}
	rs := []resource.Resource{
		res(resource.KindWorkload, "app", &resource.WorkloadSpec{Image: "x"}),
		res(resource.KindSecret, "pw", &resource.SecretSpec{Values: map[string]string{"password": "s"}}),
		res(resource.KindConfig, "conf", &resource.ConfigSpec{Files: map[string]string{"a.conf": "1"}}),
		res(resource.KindConfig, "empty", &resource.ConfigSpec{}),
		res(resource.KindVolume, "data", &resource.VolumeSpec{}),
	}
	want := []Dir{
		{Key: planning.Key{Kind: resource.KindSecret, Name: "pw"}, Sub: Secrets, Name: "pw", Files: map[string]string{"password": "s"}},
		{Key: planning.Key{Kind: resource.KindConfig, Name: "conf"}, Sub: Configs, Name: "conf", Files: map[string]string{"a.conf": "1"}},
		{Key: planning.Key{Kind: resource.KindConfig, Name: "empty"}, Sub: Configs, Name: "empty"},
	}
	if got := DirsOf(rs); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
	if DirsOf(nil) != nil {
		t.Error("no resources: no directories")
	}
}
