// Package secrets is everything karga does with secret material: keyed digests of values and
// manifests (so the state holds no secret), the Secret values a revision wrote to disk and their
// restore, the log redactor's knowledge of them, the masking of what operations record, and the
// writeOnly values stored masked. One place to review for what karga keeps and shows (ADR-0016).
package secrets

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// Keeper keeps a state home's secret material. It is made once by New and does not change after.
type Keeper struct {
	key          []byte
	store        ports.StateStore
	releaseFiles ports.ReleaseFiles
	redact       func(string)
	log          *slog.Logger
}

// Config is what a Keeper is made of.
type Config struct {
	// Key keys the digests: without it a weak secret could be guessed offline from the state. It
	// comes from $KARGA_HOME/state.key (nil: plain sha256, for tests).
	Key []byte
	// Store lists the releases whose Secret values RegisterStored reads (nil: none).
	Store ports.StateStore
	// ReleaseFiles holds the Secret values each revision wrote (nil: none).
	ReleaseFiles ports.ReleaseFiles
	// Redact gives a secret value to the log redactor (nil: none).
	Redact func(string)
	// Log receives what RegisterStored could not read (nil: nothing).
	Log *slog.Logger
}

// New returns the Keeper of c.
func New(c Config) *Keeper {
	if c.Redact == nil {
		c.Redact = func(string) {}
	}
	if c.Log == nil {
		c.Log = slog.New(slog.DiscardHandler)
	}
	return &Keeper{key: c.Key, store: c.Store, releaseFiles: c.ReleaseFiles, redact: c.Redact, log: c.Log}
}

// Digest is "hmac-sha256:<hex>" of data under key, or "sha256:<hex>" without one.
func Digest(key, data []byte) string {
	if len(key) > 0 {
		mac := hmac.New(sha256.New, key)
		mac.Write(data)
		return "hmac-sha256:" + hex.EncodeToString(mac.Sum(nil))
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Digest is the keyed digest of data.
func (k *Keeper) Digest(data []byte) string { return Digest(k.key, data) }

// DigestJSON is the keyed digest of v's JSON, and the JSON: values and manifests may hold secret
// material.
func (k *Keeper) DigestJSON(v any) (string, []byte, error) {
	encoded, err := json.Marshal(v)
	if err != nil {
		return "", nil, err
	}
	return k.Digest(encoded), encoded, nil
}

// EncodeManifest is resources as stored: a JSON array with secret values replaced by digests, and
// its digest.
func (k *Keeper) EncodeManifest(resources []resource.Resource) (json.RawMessage, string, error) {
	redacted := make([]resource.Resource, len(resources))
	for i, r := range resources {
		redacted[i] = planning.Redacted(r, k.Digest)
	}
	digest, encoded, err := k.DigestJSON(redacted)
	return encoded, digest, err
}

// RestoreSecrets fills the Secret values of resources, as stored, from the files revision of
// releaseName wrote.
func (k *Keeper) RestoreSecrets(releaseName string, revision int, resources []resource.Resource) error {
	for i, r := range resources {
		secret, ok := r.Spec.(*resource.SecretSpec)
		if !ok {
			continue
		}
		values := map[string]string{}
		for key := range secret.Values {
			value, err := k.releaseFiles.SecretValue(releaseName, revision, r.Metadata.Name, key)
			if err != nil {
				return fmt.Errorf("revision %d: secret %q is no longer available (it may have been pruned): %w", revision, r.Metadata.Name, err)
			}
			values[key] = string(value)
		}
		resources[i].Spec = &resource.SecretSpec{Values: values}
	}
	return nil
}

// Register gives the log redactor every Secret value of resources, before anything is written or
// logged.
func (k *Keeper) Register(resources []resource.Resource) {
	for _, r := range resources {
		if secret, ok := r.Spec.(*resource.SecretSpec); ok {
			for _, value := range secret.Values {
				k.redact(value)
			}
		}
	}
}

// RegisterStored gives the log redactor the Secret values of every revision of every release kept
// on disk. karga-agent calls it when it starts, so values are masked before any release is applied
// again. A revision without secret files (none, or pruned) is skipped.
func (k *Keeper) RegisterStored(ctx context.Context) {
	if k.store == nil || k.releaseFiles == nil {
		return
	}
	stored, err := k.store.ListReleases(ctx)
	if err != nil {
		k.log.Warn("register secrets: list releases", "error", err)
		return
	}
	for _, current := range stored {
		// Every revision on disk, not only the current one: a failed upgrade's values may be in its
		// errors and logs too.
		values, err := k.releaseFiles.SecretValues(current.Name)
		if err != nil {
			k.log.Warn("register secrets: read", "release", current.Name, "error", err)
		}
		for _, value := range values {
			k.redact(string(value))
		}
	}
}
