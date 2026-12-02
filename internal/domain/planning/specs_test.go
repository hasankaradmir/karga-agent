package planning

import (
	"testing"

	"github.com/hasankaradmir/karga-sdk/resource"
)

// The digests of a known set of resources stay what they were: a change in how they are computed
// would apply every release again.
func TestSpecsDigests(t *testing.T) {
	res := func(kind resource.Kind, name string, spec resource.Spec) resource.Resource {
		return resource.Resource{APIVersion: "karga.io/v1", Kind: kind, Metadata: resource.Metadata{Name: name}, Spec: spec}
	}
	rs := []resource.Resource{
		res(resource.KindService, "web", &resource.ServiceSpec{Workload: "app", Ports: []resource.ServicePort{{Name: "http", Port: 80}},
			Expose: []resource.Exposure{{Port: "http", Listener: "https", Host: "a.example", TLS: &resource.ExposureTLS{Secret: "cert"}}}}),
		res(resource.KindWorkload, "app", &resource.WorkloadSpec{Image: "nginx:1",
			Mounts:          []resource.Mount{{Config: "conf", MountPath: "/etc/app"}, {Volume: "data", MountPath: "/data"}},
			EnvironmentFrom: []resource.EnvFrom{{Name: "PASSWORD", Secret: "pw", Key: "password"}}}),
		res(resource.KindConfig, "conf", &resource.ConfigSpec{Files: map[string]string{"app.conf": "a=1"}}),
		res(resource.KindSecret, "pw", &resource.SecretSpec{Values: map[string]string{"password": "s3cret"}}),
		res(resource.KindSecret, "cert", &resource.SecretSpec{Values: map[string]string{"tls.crt": "C", "tls.key": "K"}}),
		res(resource.KindVolume, "data", &resource.VolumeSpec{}),
	}
	got, err := Specs(rs, func(data []byte) string { return "d:" + string(data) })
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"Secret/cert":  "sha256:894ed5a74a02a5264829cf1eafdc2ad4ad88ee7f613d4c21bc91ea753c66aea6",
		"Volume/data":  "sha256:18264afcdb8f1ade7c85f8888dad65b0088fe35d52d107e4111168f5fc54908c",
		"Service/web":  "sha256:2abdcb0b9e221fc7bdac5851119a8ade23c891f6c437853f44fcc161d6c80744",
		"Workload/app": "sha256:d394869df94be346ed6396cb2543c9461d2e29db8977dfbb288eadc85195e476",
		"Config/conf":  "sha256:8f1411ce2422ca9f7b2fa45efa6c3861ce6e56f872d884af57a54709301d8bb4",
		"Secret/pw":    "sha256:7982148f9444d7e80a5258218821e7bc532e0f4c32a51d1e6968a96afbedd6ac",
	}
	if len(got) != len(want) {
		t.Fatalf("%d specs", len(got))
	}
	for k, a := range got {
		if w := want[string(k.Kind)+"/"+k.Name]; a.Digest != w {
			t.Errorf("%s/%s: %s, want %s", k.Kind, k.Name, a.Digest, w)
		}
	}
}
