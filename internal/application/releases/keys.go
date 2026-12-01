package releases

import (
	"context"
	"encoding/json"
)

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
