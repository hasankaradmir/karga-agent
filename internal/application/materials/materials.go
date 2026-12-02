// Package materials writes a revision's Config and Secret files for its containers to mount, reads
// the values workloads take from them, and writes them again for an older revision.
package materials

import (
	"fmt"
	"maps"

	"github.com/hasankaradmir/karga-sdk/resource"

	materialsdomain "github.com/hasankaradmir/karga-agent/internal/domain/materials"
	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// Registrar learns the Secret values of resources before they are written or logged (the log
// redactor; secrets.Keeper).
type Registrar interface {
	Register(resources []resource.Resource)
}

// Materializer writes and reads the Config and Secret files of releases.
type Materializer struct {
	files     ports.ReleaseFiles
	registrar Registrar
}

// New returns the materializer writing to files, giving every Secret value to registrar first.
func New(files ports.ReleaseFiles, registrar Registrar) *Materializer {
	return &Materializer{files: files, registrar: registrar}
}

// Materialize writes rs's Configs and Secrets for revision of rel and returns the directory of
// each, after giving every secret value to the registrar.
func (m *Materializer) Materialize(rel string, revision int, rs []resource.Resource) (map[planning.Key]string, error) {
	m.registrar.Register(rs)
	return m.files.Materialize(rel, revision, materialsdomain.DirsOf(rs))
}

// Restore writes the files of revision of rel again (its containers mount them): its Secret values
// first, from what restoreSecrets keeps, then every file. It returns where they are.
func (m *Materializer) Restore(rel string, revision int, rs []resource.Resource,
	restoreSecrets func(rel string, revision int, rs []resource.Resource) error) (map[planning.Key]string, error) {
	if err := restoreSecrets(rel, revision, rs); err != nil {
		return nil, err
	}
	return m.Materialize(rel, revision, rs)
}

// SecretEnv is s's environment with the values environmentFrom takes from Secrets. The values come
// from the Secret's materialized files (paths, from Materialize): the stored manifest holds only
// the reference, and Materialize has registered them. On an error it returns what it has.
func (m *Materializer) SecretEnv(s *resource.WorkloadSpec, paths map[planning.Key]string) (map[string]string, error) {
	env := maps.Clone(s.Environment)
	if env == nil {
		env = map[string]string{}
	}
	for _, ef := range s.EnvironmentFrom {
		dir, ok := paths[planning.Key{Kind: resource.KindSecret, Name: ef.Secret}]
		if !ok {
			return env, fmt.Errorf("environmentFrom %s: Secret %q was not materialized", ef.Name, ef.Secret)
		}
		v, err := m.files.ReadMounted(dir, ef.Key)
		if err != nil {
			return env, fmt.Errorf("environmentFrom %s: %w", ef.Name, err)
		}
		env[ef.Name] = string(v)
	}
	return env, nil
}
