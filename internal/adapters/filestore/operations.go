package filestore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/domain/release"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

type operationFile struct {
	ID         int64          `yaml:"id"`
	Release    string         `yaml:"release"`
	Type       string         `yaml:"type"`
	Revision   int            `yaml:"revision"`
	Status     string         `yaml:"status"`
	PID        int            `yaml:"pid"`
	Hostname   string         `yaml:"hostname"`
	Actor      string         `yaml:"actor,omitempty"`
	Options    optionsFile    `yaml:"options,omitempty"`
	Steps      []release.Step `yaml:"steps"`
	Error      string         `yaml:"error,omitempty"`
	Downtime   time.Duration  `yaml:"downtime,omitempty"`
	StartedAt  time.Time      `yaml:"startedAt"`
	FinishedAt time.Time      `yaml:"finishedAt,omitempty"`
}

type optionsFile struct {
	DeleteVolumes bool              `yaml:"deleteVolumes,omitempty"`
	Strategy      resource.Strategy `yaml:"strategy,omitempty"`
	Timeout       time.Duration     `yaml:"timeout,omitempty"`
	KeepHistory   bool              `yaml:"keepHistory,omitempty"`
	HistoryMax    *int              `yaml:"historyMax,omitempty"`
	Restore       *restoreFile      `yaml:"restore,omitempty"`
	BackupVolume  string            `yaml:"backupVolume,omitempty"`
}

type restoreFile struct {
	Volume         string `yaml:"volume"`
	From           string `yaml:"from"`
	Name           string `yaml:"name,omitempty"`
	Merge          bool   `yaml:"merge,omitempty"`
	NoRestorePoint bool   `yaml:"noRestorePoint,omitempty"`
	Undo           bool   `yaml:"undo,omitempty"`
}

func optionsToFile(o release.Options) optionsFile {
	f := optionsFile{DeleteVolumes: o.DeleteVolumes, Strategy: o.Strategy, Timeout: o.Timeout, KeepHistory: o.KeepHistory, HistoryMax: o.HistoryMax, BackupVolume: o.BackupVolume}
	if r := o.Restore; r != nil {
		f.Restore = &restoreFile{Volume: r.Volume, From: r.From, Name: r.Name, Merge: r.Merge, NoRestorePoint: r.NoRestorePoint, Undo: r.Undo}
	}
	return f
}

func (f optionsFile) options() release.Options {
	o := release.Options{DeleteVolumes: f.DeleteVolumes, Strategy: f.Strategy, Timeout: f.Timeout, KeepHistory: f.KeepHistory, HistoryMax: f.HistoryMax, BackupVolume: f.BackupVolume}
	if r := f.Restore; r != nil {
		o.Restore = &release.RestoreOptions{Volume: r.Volume, From: r.From, Name: r.Name, Merge: r.Merge, NoRestorePoint: r.NoRestorePoint, Undo: r.Undo}
	}
	return o
}

func toFile(op release.Operation) operationFile {
	steps := op.Steps
	if steps == nil {
		steps = []release.Step{}
	}
	return operationFile{ID: op.ID, Release: op.Release, Type: op.Type, Revision: op.Revision, Status: string(op.Status), PID: op.PID,
		Hostname: op.Hostname, Actor: op.Actor, Options: optionsToFile(op.Options), Steps: steps, Error: op.Error, Downtime: op.Downtime, StartedAt: op.StartedAt, FinishedAt: op.FinishedAt}
}

func (f operationFile) operation() release.Operation {
	return release.Operation{ID: f.ID, Release: f.Release, Type: f.Type, Revision: f.Revision, Status: release.OperationStatus(f.Status),
		PID: f.PID, Hostname: f.Hostname, Actor: f.Actor, Options: f.Options.options(), Steps: f.Steps, Error: f.Error, Downtime: f.Downtime, StartedAt: f.StartedAt, FinishedAt: f.FinishedAt}
}

// Operations are kept one file each, with a marker naming the one running:
//
//	operations/<release>/<id>.yaml    one operation
//	operations/<release>/running.yaml the id of the running one (a hint: the operation's file decides)
//
// BeginOperation writes the marker before the operation, so an operation is never running without
// it; a marker left by a crash names a missing or finished operation and means nothing runs.
func opDir(rel string) string { return "operations/" + rel }
func opPath(rel string, id int64) string {
	return opDir(rel) + "/" + strconv.FormatInt(id, 10) + ".yaml"
}
func runningPath(rel string) string { return opDir(rel) + "/running.yaml" }

type runningFile struct {
	ID int64 `yaml:"id"`
}

func (s *Store) readOp(rel string, id int64) (release.Operation, error) {
	var f operationFile
	if err := s.readYAML(opPath(rel, id), &f); err != nil {
		return release.Operation{}, err
	}
	return f.operation(), nil
}

func (s *Store) writeOp(op release.Operation) error {
	data, err := encode(toFile(op))
	if err != nil {
		return err
	}
	return s.commit(opPath(op.Release, op.ID), data)
}

// ids returns the ids of rel's operations, ascending.
func (s *Store) ids(rel string) ([]int64, error) {
	names, err := s.list(opDir(rel))
	if err != nil {
		return nil, err
	}
	var out []int64
	for _, n := range names {
		if id, err := strconv.ParseInt(strings.TrimSuffix(n, ".yaml"), 10, 64); err == nil && strings.HasSuffix(n, ".yaml") {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out, nil
}

// running returns rel's running operation, or fs.ErrNotExist.
func (s *Store) running(rel string) (release.Operation, error) {
	var m runningFile
	if err := s.readYAML(runningPath(rel), &m); err != nil {
		return release.Operation{}, err
	}
	op, err := s.readOp(rel, m.ID)
	if errors.Is(err, fs.ErrNotExist) || err == nil && op.Status != release.OperationRunning {
		return release.Operation{}, fs.ErrNotExist
	}
	return op, err
}

// updateOperation changes the operation id of rel with fn. Only rel's files are read: another
// release's, even unreadable, does not stand in the way.
func (s *Store) updateOperation(rel string, id int64, fn func(*release.Operation)) error {
	if err := checkRelease(rel); err != nil {
		return err
	}
	if s.tx != nil {
		return errors.New("operations cannot change inside InTx")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	op, err := s.readOp(rel, id)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("operation %d of %s: %w", id, rel, ports.ErrNotFound)
	}
	if err != nil {
		return err
	}
	fn(&op)
	if err := s.writeOp(op); err != nil {
		return err
	}
	if op.Status == release.OperationRunning {
		return nil
	}
	var m runningFile
	if err := s.readYAML(runningPath(rel), &m); err == nil && m.ID == id {
		return s.commit(runningPath(rel), nil)
	}
	return nil
}

// BeginOperation implements ports.StateStore.
func (s *Store) BeginOperation(_ context.Context, op release.Operation, onRunning func(*release.Operation) error) (int64, error) {
	if err := checkRelease(op.Release); err != nil {
		return 0, err
	}
	if s.tx != nil {
		return 0, errors.New("BeginOperation cannot run inside InTx")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.settleRunning(op.Release, onRunning); err != nil {
		return 0, err
	}
	id, data, err := s.nextID()
	if err != nil {
		return 0, err
	}
	op.ID, op.Status = id, release.OperationRunning
	// The counter goes first (a crash only skips an id), then the marker (a crash leaves it naming
	// nothing), then the operation.
	if err := s.commit("next-operation.yaml", data); err != nil {
		return 0, err
	}
	if data, err = encode(runningFile{ID: op.ID}); err != nil {
		return 0, err
	}
	if err := s.commit(runningPath(op.Release), data); err != nil {
		return 0, err
	}
	if err := s.writeOp(op); err != nil {
		return 0, err
	}
	return op.ID, s.prune(op.Release)
}

// settleRunning ends the operation still marked running on release rel through onRunning; without
// onRunning one is an error, and so is one onRunning leaves running.
func (s *Store) settleRunning(rel string, onRunning func(*release.Operation) error) error {
	running, err := s.running(rel)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case onRunning == nil:
		return fmt.Errorf("release %s has a running %s operation (id %d)", rel, running.Type, running.ID)
	}
	if err := onRunning(&running); err != nil {
		return err
	}
	if running.Status == release.OperationRunning {
		return fmt.Errorf("release %s: operation %d left running", rel, running.ID)
	}
	running.FinishedAt = time.Now()
	return s.writeOp(running)
}

// nextID is the id the next operation gets, and the counter to commit for the one after it.
func (s *Store) nextID() (int64, []byte, error) {
	var next struct {
		ID int64 `yaml:"id"`
	}
	if err := s.readYAML("next-operation.yaml", &next); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, nil, err
	}
	if next.ID == 0 {
		next.ID = 1
	}
	id := next.ID
	next.ID++
	data, err := encode(next)
	return id, data, err
}

// prune removes rel's oldest operations beyond keepOperations.
func (s *Store) prune(rel string) error {
	ids, err := s.ids(rel)
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids[:max(0, len(ids)-keepOperations)] {
		errs = append(errs, s.commit(opPath(rel, id), nil))
	}
	return errors.Join(errs...)
}

// FinishOperation implements ports.StateStore.
func (s *Store) FinishOperation(_ context.Context, op release.Operation) error {
	if op.FinishedAt.IsZero() {
		op.FinishedAt = time.Now()
	}
	return s.updateOperation(op.Release, op.ID, func(o *release.Operation) {
		o.Status, o.Steps, o.Error, o.Revision, o.Downtime, o.FinishedAt = op.Status, op.Steps, op.Error, op.Revision, op.Downtime, op.FinishedAt
	})
}

// SaveOperationSteps implements ports.StateStore: only the operation's own file is written.
func (s *Store) SaveOperationSteps(_ context.Context, rel string, id int64, steps []release.Step) error {
	return s.updateOperation(rel, id, func(o *release.Operation) { o.Steps = steps })
}

// RunningOperation implements ports.StateStore.
func (s *Store) RunningOperation(_ context.Context, rel string) (release.Operation, error) {
	if err := checkRelease(rel); err != nil {
		return release.Operation{}, err
	}
	op, err := s.running(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return release.Operation{}, fmt.Errorf("running operation of %s: %w", rel, ports.ErrNotFound)
	}
	return op, err
}

// RunningOperations implements ports.StateStore: of every release, gone ones included. A release
// whose files cannot be read is left out.
func (s *Store) RunningOperations(context.Context) ([]release.Operation, error) {
	rels, err := s.dirs("operations")
	if err != nil {
		return nil, err
	}
	var out []release.Operation
	for _, rel := range rels {
		if op, err := s.running(rel); err == nil {
			out = append(out, op)
		}
	}
	return out, nil
}

// ListOperations implements ports.StateStore: newest first, at most limit (default 100), only those
// with an id above afterID, of release rel or of every release (""). Only those listed are read.
func (s *Store) ListOperations(_ context.Context, rel string, afterID int64, limit int) ([]release.Operation, error) {
	rels, err := s.releasesToList(rel)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 100
	}
	refs, err := s.refsAfter(rels, afterID)
	if err != nil {
		return nil, err
	}
	// every release's: an unreadable file hides its own only ('karga events <release>' says why)
	return s.readRefs(refs, limit, rel == "")
}

// opRef names one operation file: its release and id.
type opRef struct {
	rel string
	id  int64
}

// releasesToList are the releases ListOperations reads: rel, or every release with operations ("").
func (s *Store) releasesToList(rel string) ([]string, error) {
	if rel != "" {
		if err := checkRelease(rel); err != nil {
			return nil, err
		}
		return []string{rel}, nil
	}
	return s.dirs("operations")
}

// refsAfter are the operations of rels with an id above afterID, newest first.
func (s *Store) refsAfter(rels []string, afterID int64) ([]opRef, error) {
	var refs []opRef
	for _, r := range rels {
		ids, err := s.ids(r)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			if id > afterID {
				refs = append(refs, opRef{r, id})
			}
		}
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].id > refs[j].id })
	return refs, nil
}

// readRefs reads the operations of refs, at most limit; skipUnreadable leaves out one that cannot be
// read instead of failing.
func (s *Store) readRefs(refs []opRef, limit int, skipUnreadable bool) ([]release.Operation, error) {
	var out []release.Operation
	for _, r := range refs {
		if len(out) == limit {
			break
		}
		op, err := s.readOp(r.rel, r.id)
		if err != nil && skipUnreadable {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, op)
	}
	return out, nil
}
