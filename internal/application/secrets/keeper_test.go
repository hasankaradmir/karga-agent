package secrets

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/adapters/filestore"
	"github.com/hasankaradmir/karga-agent/internal/adapters/homefs"
	"github.com/hasankaradmir/karga-agent/internal/domain/materials"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
)

// A keyed digest depends on the key; without one it is plain sha256 (tests only).
func TestDigest(t *testing.T) {
	keyed := New(Config{Key: []byte("0123456789abcdef")}).Digest([]byte("pw"))
	if !strings.HasPrefix(keyed, "hmac-sha256:") || keyed == New(Config{Key: []byte("another-key-16b!")}).Digest([]byte("pw")) {
		t.Fatalf("keyed digest: %s", keyed)
	}
	if plain := New(Config{}).Digest([]byte("pw")); !strings.HasPrefix(plain, "sha256:") {
		t.Fatalf("unkeyed digest: %s", plain)
	}
}

// What is stored of a manifest holds digests, not secret values.
func TestEncodeManifestHidesSecretValues(t *testing.T) {
	keeper := New(Config{Key: []byte("0123456789abcdef")})
	encoded, digest, err := keeper.EncodeManifest([]resource.Resource{secret("db", "hunter2")})
	if err != nil || strings.Contains(string(encoded), "hunter2") || !strings.HasPrefix(digest, "hmac-sha256:") {
		t.Fatalf("manifest %s, digest %s: %v", encoded, digest, err)
	}
}

// The Secret values a revision wrote come back from its files; every one of them, also those of
// releases on disk at start, reaches the redactor.
func TestRestoreAndRegister(t *testing.T) {
	home := t.TempDir()
	files := homefs.Files(home).Releases
	if _, err := files.Materialize("app", 1, materials.DirsOf([]resource.Resource{secret("db", "hunter2")})); err != nil {
		t.Fatal(err)
	}
	store, err := filestore.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.SaveRelease(context.Background(), release.Release{Name: "app", Status: release.StatusDeployed, CurrentRevision: 1}); err != nil {
		t.Fatal(err)
	}
	var redacted []string
	keeper := New(Config{Store: store, ReleaseFiles: files, Redact: func(v string) { redacted = append(redacted, v) }})

	stored := []resource.Resource{secret("db", "<digest>")}
	if err := keeper.RestoreSecrets("app", 1, stored); err != nil || stored[0].Spec.(*resource.SecretSpec).Values["password"] != "hunter2" {
		t.Fatalf("restored %+v: %v", stored[0].Spec, err)
	}
	if err := keeper.RestoreSecrets("app", 2, stored); err == nil || !strings.Contains(err.Error(), "no longer available") {
		t.Fatalf("pruned revision: %v", err)
	}
	keeper.RegisterStored(context.Background())
	keeper.Register([]resource.Resource{secret("cache", "s3cret")})
	if !slices.Contains(redacted, "hunter2") || !slices.Contains(redacted, "s3cret") {
		t.Fatalf("redacted: %q", redacted)
	}
}

func secret(name, password string) resource.Resource {
	return resource.Resource{Kind: resource.KindSecret, Metadata: resource.Metadata{Name: name},
		Spec: &resource.SecretSpec{Values: map[string]string{"password": password}}}
}
