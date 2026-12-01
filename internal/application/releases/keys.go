package releases

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/application/deployment"
	"github.com/hasankaradmir/karga-agent/internal/application/journal"
	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// secretFiles keeps secret material out of what is recorded: the keyed digests of values and
// manifests, the Secret values a revision wrote to disk, and the log redactor's knowledge of them.
type secretFiles struct {
	journal      *journal.Journal
	env          *deployment.Env
	releaseFiles ports.ReleaseFiles
	redact       func(string) // registers secret values with the log redactor
}

// digestJSON is the keyed digest of v's JSON: values and manifests may hold secret material.
func (sf *secretFiles) digestJSON(v any) (string, []byte, error) {
	js, err := json.Marshal(v)
	if err != nil {
		return "", nil, err
	}
	return sf.env.Digest(js), js, nil
}

// RegisterSecrets gives the log redactor the Secret values of every revision of every release kept
// on disk, as Materialize wrote them. karga-agent calls it when it starts, so values are masked before
// any release is applied again. A revision without secret files (none, or pruned) is skipped.
func (svc *Service) RegisterSecrets(ctx context.Context) { svc.secrets.registerSecrets(ctx) }

func (sf *secretFiles) registerSecrets(ctx context.Context) {
	stored, err := sf.journal.Store.ListReleases(ctx)
	if err != nil {
		sf.journal.Log.Warn("register secrets: list releases", "error", err)
		return
	}
	for _, current := range stored {
		// Every revision on disk, not only the current one: a failed upgrade's values may be in its
		// errors and logs too.
		values, err := sf.releaseFiles.SecretValues(current.Name)
		if err != nil {
			sf.journal.Log.Warn("register secrets: read", "release", current.Name, "error", err)
		}
		for _, b := range values {
			sf.redact(string(b))
		}
	}
}

// encodeManifest stores resources as a JSON array with secret values replaced by digests.
func (sf *secretFiles) encodeManifest(resources []resource.Resource) (json.RawMessage, string, error) {
	redacted := make([]resource.Resource, len(resources))
	for i, r := range resources {
		redacted[i] = planning.Redacted(r, sf.env.Digest)
	}
	d, js, err := sf.digestJSON(redacted)
	return js, d, err
}

// RestoreSecrets fills secret values from the files materialized for that revision.
func (sf *secretFiles) RestoreSecrets(releaseName string, revision int, resources []resource.Resource) error {
	for i, r := range resources {
		sec, ok := r.Spec.(*resource.SecretSpec)
		if !ok {
			continue
		}
		values := map[string]string{}
		for k := range sec.Values {
			b, err := sf.releaseFiles.SecretValue(releaseName, revision, r.Metadata.Name, k)
			if err != nil {
				return fmt.Errorf("revision %d: secret %q is no longer available (it may have been pruned): %w", revision, r.Metadata.Name, err)
			}
			values[k] = string(b)
		}
		resources[i].Spec = &resource.SecretSpec{Values: values}
	}
	return nil
}
