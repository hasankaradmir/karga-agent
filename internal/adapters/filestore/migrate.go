package filestore

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/hasankaradmir/karga-agent/internal/domain/release"
)

// migrations bring a state of format n-1 to n, at Open under the home's lock. Each one is idempotent:
// one stopped half way runs again at the next start, and the version is written only after it.
var migrations = map[int]func(*Store) error{
	2: operationsPerFile,
}

// migrate brings s from format from to formatVersion.
func (s *Store) migrate(from int) error {
	for v := from + 1; v <= formatVersion; v++ {
		if err := migrations[v](s); err != nil {
			return fmt.Errorf("convert the state to format %d: %w", v, err)
		}
		if err := s.write("version.yaml", struct {
			Version int `yaml:"version"`
		}{v}); err != nil {
			return err
		}
	}
	return nil
}

// operationsPerFile (format 2) splits operations/<release>.yaml, every operation of a release as
// one YAML document, into a file per operation and a marker for the running one. A release's old
// file goes only once all its operations are written.
func operationsPerFile(s *Store) error {
	names, err := s.list("operations")
	if err != nil {
		return err
	}
	for _, n := range names {
		rel, ok := strings.CutSuffix(n, ".yaml")
		if !ok || checkRelease(rel) != nil {
			continue
		}
		if err := s.migrateRelease(n, rel); err != nil {
			return err
		}
	}
	return nil
}

// migrateRelease writes each operation of release rel's old file (operations/file) to a file of its
// own, marks the running one, and then removes the old file.
func (s *Store) migrateRelease(file, rel string) error {
	ops, err := s.oldOperations(file)
	if err != nil {
		return err
	}
	for _, op := range ops {
		if op.Status == release.OperationRunning {
			if err := s.markRunning(rel, op.ID); err != nil {
				return err
			}
		}
		if err := s.writeOp(op); err != nil {
			return err
		}
	}
	return s.commit("operations/"+file, nil)
}

// markRunning records operation id as release rel's running one.
func (s *Store) markRunning(rel string, id int64) error {
	data, err := encode(runningFile{ID: id})
	if err != nil {
		return err
	}
	return s.commit(runningPath(rel), data)
}

// oldOperations reads a format 1 operations file.
func (s *Store) oldOperations(name string) ([]release.Operation, error) {
	data, err := s.read("operations/" + name)
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var out []release.Operation
	for {
		var f operationFile
		if err := dec.Decode(&f); errors.Is(err, io.EOF) {
			return out, nil
		} else if err != nil {
			return nil, fmt.Errorf("%s: %w", s.path("operations/"+name), err)
		}
		out = append(out, f.operation())
	}
}

// keepDeletedFor is how long the operations of a release that is gone stay (its audit record).
const keepDeletedFor = 90 * 24 * time.Hour

// pruneGone removes the operations of releases that are gone and whose newest operation ended
// before keepDeletedFor; a release installed again in the meantime keeps them.
func (s *Store) pruneGone(now time.Time) error {
	rels, err := s.dirs("operations")
	if err != nil {
		return err
	}
	var errs []error
	for _, rel := range rels {
		if checkRelease(rel) != nil {
			continue
		}
		if _, err := s.read(releaseDir(rel) + "/release.yaml"); err == nil {
			continue
		}
		ids, err := s.ids(rel)
		if err != nil || len(ids) == 0 {
			continue
		}
		newest, err := s.readOp(rel, ids[len(ids)-1])
		if err != nil || newest.Status == release.OperationRunning || now.Sub(newest.FinishedAt) < keepDeletedFor {
			continue
		}
		errs = append(errs, s.remove(opDir(rel), true))
	}
	return errors.Join(errs...)
}
