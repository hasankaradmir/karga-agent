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
func (s *secretFiles) digestJSON(v any) (string, []byte, error) {
	js, err := json.Marshal(v)
	if err != nil {
		return "", nil, err
	}
	return s.env.Digest(js), js, nil
}

// RegisterSecrets gives the log redactor the Secret values of every revision of every release kept
// on disk, as Materialize wrote them. karga-agent calls it when it starts, so values are masked before
// any release is applied again. A revision without secret files (none, or pruned) is skipped.
func (s *Service) RegisterSecrets(ctx context.Context) { s.secrets.registerSecrets(ctx) }

func (s *secretFiles) registerSecrets(ctx context.Context) {
	rels, err := s.journal.Store.ListReleases(ctx)
	if err != nil {
		s.journal.Log.Warn("register secrets: list releases", "error", err)
		return
	}
	for _, rel := range rels {
		// Every revision on disk, not only the current one: a failed upgrade's values may be in its
		// errors and logs too.
		values, err := s.releaseFiles.SecretValues(rel.Name)
		if err != nil {
			s.journal.Log.Warn("register secrets: read", "release", rel.Name, "error", err)
		}
		for _, b := range values {
			s.redact(string(b))
		}
	}
}

// encodeManifest stores resources as a JSON array with secret values replaced by digests.
func (s *secretFiles) encodeManifest(rs []resource.Resource) (json.RawMessage, string, error) {
	redacted := make([]resource.Resource, len(rs))
	for i, r := range rs {
		redacted[i] = planning.Redacted(r, s.env.Digest)
	}
	d, js, err := s.digestJSON(redacted)
	return js, d, err
}

// RestoreSecrets fills secret values from the files materialized for that revision.
func (s *secretFiles) RestoreSecrets(rel string, revision int, rs []resource.Resource) error {
	for i, r := range rs {
		sec, ok := r.Spec.(*resource.SecretSpec)
		if !ok {
			continue
		}
		values := map[string]string{}
		for k := range sec.Values {
			b, err := s.releaseFiles.SecretValue(rel, revision, r.Metadata.Name, k)
			if err != nil {
				return fmt.Errorf("revision %d: secret %q is no longer available (it may have been pruned): %w", revision, r.Metadata.Name, err)
			}
			values[k] = string(b)
		}
		rs[i].Spec = &resource.SecretSpec{Values: values}
	}
	return nil
}
