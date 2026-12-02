package deployment

import (
	"slices"
	"strings"
	"testing"

	"github.com/hasankaradmir/karga-agent/internal/application/secrets"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/adapters/homefs"
	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
)

// A variable from a Secret reaches the container but not the stored spec, and a new value changes
// the workload's digest so the container is recreated.
func TestEnvironmentFromSecret(t *testing.T) {
	var redacted []string
	env := NewEnv(testPlatform, EnvConfig{Files: homefs.Files(t.TempDir()), Secrets: secrets.New(secrets.Config{Redact: func(v string) { redacted = append(redacted, v) }})})
	w := resource.Resource{Kind: resource.KindWorkload, Metadata: resource.Metadata{Name: "app"}, Spec: &resource.WorkloadSpec{
		Image: "busybox:1.37", Environment: map[string]string{"MODE": "prod"},
		EnvironmentFrom: []resource.EnvFrom{{Name: "DB_PASSWORD", Secret: "db", Key: "password"}},
	}}
	specs := func(password string) (map[planning.Key]string, string, string) {
		t.Helper()
		rs := []resource.Resource{secretRes("db", map[string]string{"password": password}), w}
		paths, err := env.Materials().Materialize("web", 1, rs)
		if err != nil {
			t.Fatal(err)
		}
		applied, err := planning.Specs(rs, testEnv.Digest)
		if err != nil {
			t.Fatal(err)
		}
		a := applied[planning.Key{Kind: resource.KindWorkload, Name: "app"}]
		return paths, a.Digest, string(a.Spec)
	}
	paths, d1, spec := specs("s3cret")
	if !slices.Contains(redacted, "s3cret") {
		t.Fatalf("Materialize did not give the secret to the redactor: %v", redacted)
	}
	if strings.Contains(spec, "s3cret") || !strings.Contains(spec, "DB_PASSWORD") {
		t.Fatalf("stored spec: %s", spec)
	}
	wr, err := env.workloadRequest("web", "app", "web-app", w.Spec.(*resource.WorkloadSpec), nil, paths)
	if err != nil {
		t.Fatal(err)
	}
	if wr.Env["DB_PASSWORD"] != "s3cret" || wr.Env["MODE"] != "prod" {
		t.Fatalf("env: %v", wr.Env)
	}
	if w.Spec.(*resource.WorkloadSpec).Environment["DB_PASSWORD"] != "" {
		t.Fatal("the spec's environment was changed")
	}
	if _, d2, _ := specs("other"); d2 == d1 {
		t.Fatal("a new secret value did not change the workload's digest")
	}
}

func cfgRes(name string, files map[string]string) resource.Resource {
	return resource.Resource{Kind: resource.KindConfig, Metadata: resource.Metadata{Name: name}, Spec: &resource.ConfigSpec{Files: files}}
}

func secretRes(name string, values map[string]string) resource.Resource {
	return resource.Resource{Kind: resource.KindSecret, Metadata: resource.Metadata{Name: name}, Spec: &resource.SecretSpec{Values: values}}
}
