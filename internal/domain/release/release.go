// Package release models installed packages, their immutable revisions and operations.
package release

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/hasankaradmir/karga-sdk/resource"
)

// Status is the lifecycle state of a release.
type Status string

// Release statuses.
const (
	StatusPending      Status = "pending"
	StatusDeploying    Status = "deploying"
	StatusDeployed     Status = "deployed"
	StatusUpgrading    Status = "upgrading"
	StatusFailed       Status = "failed"
	StatusUninstalling Status = "uninstalling"
	StatusUninstalled  Status = "uninstalled"
	// StatusUnreadable is not stored: a release whose state file cannot be read is listed with it.
	StatusUnreadable Status = "unreadable"
)

var transitions = map[Status][]Status{
	StatusPending:      {StatusDeploying},
	StatusDeploying:    {StatusDeployed, StatusFailed},
	StatusDeployed:     {StatusUpgrading, StatusUninstalling},
	StatusUpgrading:    {StatusDeployed, StatusFailed},
	StatusFailed:       {StatusDeploying, StatusUpgrading, StatusUninstalling},
	StatusUninstalling: {StatusUninstalled, StatusFailed},
	StatusUninstalled:  {StatusDeploying},
}

// Transition validates moving from one status to another.
func Transition(from, to Status) error {
	if slices.Contains(transitions[from], to) {
		return nil
	}
	return fmt.Errorf("release cannot go from %s to %s", from, to)
}

// Release is an installed instance of a package.
type Release struct {
	Name           string
	PackageName    string
	PackageVersion string
	// CurrentRevision is the last successfully deployed revision; 0 if none.
	CurrentRevision int
	Status          Status
	CreatedAt       time.Time
	UpdatedAt       time.Time
	// Paused releases are left alone by the reconciler.
	Paused bool
}

// RevisionStatus is the outcome of one revision.
type RevisionStatus string

// Revision statuses.
const (
	RevisionPending  RevisionStatus = "pending"
	RevisionDeployed RevisionStatus = "deployed"
	RevisionFailed   RevisionStatus = "failed"
	// RevisionSuperseded is shown, never stored: a deployed revision a newer deployed one replaced.
	RevisionSuperseded RevisionStatus = "superseded"
)

// Revision is one immutable desired configuration of a release.
type Revision struct {
	Release        string
	Number         int
	PackageName    string
	PackageVersion string
	// RuntimeSupported is the package's runtime.supported, needed to re-check a rollback.
	RuntimeSupported []string
	PackageDigest    string
	ValuesDigest     string
	ManifestDigest   string
	// Values are the user overrides (-f, --set); ValuesAll is the merged result used to render.
	Values    map[string]any
	ValuesAll map[string]any
	// Manifest is the rendered resources as a JSON array, with secret values replaced by digests.
	Manifest json.RawMessage
	// Notes is the package's rendered NOTES.txt (writeOnly values redacted).
	Notes       string
	Status      RevisionStatus
	Description string
	CreatedAt   time.Time
}

// AppliedResource is what is currently applied on the runtime for one resource of a release.
type AppliedResource struct {
	Kind        resource.Kind
	Name        string
	Revision    int
	RuntimeName string
	// Spec is the canonical redacted spec JSON; Digest covers it plus mounted content.
	Spec   json.RawMessage
	Digest string
}

// OperationStatus is the state of an operation.
type OperationStatus string

// Operation statuses.
const (
	OperationRunning   OperationStatus = "running"
	OperationSucceeded OperationStatus = "succeeded"
	OperationFailed    OperationStatus = "failed"
	OperationAborted   OperationStatus = "aborted"
)

// Operation types: what a user's command (install, upgrade, rollback, uninstall, volume backup and
// restore) or karga-server itself (reconcile, resume) does to a release.
const (
	OpInstall       = "install"
	OpUpgrade       = "upgrade"
	OpRollback      = "rollback"
	OpUninstall     = "uninstall"
	OpReconcile     = "reconcile"
	OpResume        = "resume"
	OpVolumeBackup  = "volume-backup"
	OpVolumeRestore = "volume-restore" // also an undo-restore
)

// Operation records a mutating command so an interrupted one can be detected.
type Operation struct {
	ID       int64
	Release  string
	Type     string
	Revision int
	Status   OperationStatus
	PID      int
	Hostname string
	// Actor is who asked for it: a user of the karga CLI, or karga-server (repairs, resumes).
	Actor string
	// Options are the request's choices, so an interrupted operation resumes as it was asked.
	Options Options
	Steps   []Step
	Error   string
	// Downtime is how long it kept workloads stopped (volume backups and restores).
	Downtime   time.Duration
	StartedAt  time.Time
	FinishedAt time.Time
}

// Options are the choices of the request that started an operation.
type Options struct {
	DeleteVolumes bool
	Strategy      resource.Strategy
	Timeout       time.Duration
	KeepHistory   bool
	// HistoryMax is the request's --history-max (nil: the default).
	HistoryMax *int
	// Restore is what a volume restore writes and how, kept until it is done so it can be resumed.
	Restore *RestoreOptions
	// BackupVolume is the volume a volume backup copies: a resume starts what it stopped again.
	BackupVolume string
}

// RestoreOptions are a volume restore's choices: the backup file it was given (under KARGA_HOME
// until the restore is done), its name, and whether it merges or keeps no restore point.
type RestoreOptions struct {
	Volume         string
	From           string
	Name           string
	Merge          bool
	NoRestorePoint bool
	// Undo marks a restore of the volume's restore point (undo-restore): its file stays.
	Undo bool
}

// Step is one runtime action of an operation.
type Step struct {
	Kind   resource.Kind
	Name   string
	Action string
	Status StepStatus
	Error  string
}

// StepStatus is how a step ended.
type StepStatus string

// Step statuses. StepKept means the change failed before anything running was touched: the
// previous state is still applied (a replace whose new container failed).
const (
	StepDone   StepStatus = "done"
	StepFailed StepStatus = "failed"
	StepKept   StepStatus = "kept-previous"
)

// ErrFinished is returned when an operation that has ended is ended again.
var ErrFinished = errors.New("operation already ended")

// Succeed, Fail and Abort end a running operation: running is its only status that changes.
func (o *Operation) Succeed() error { return o.end(OperationSucceeded, "") }

// Fail ends o with err.
func (o *Operation) Fail(err error) error { return o.end(OperationFailed, err.Error()) }

// Abort ends o, interrupted, with why.
func (o *Operation) Abort(why string) error { return o.end(OperationAborted, why) }

func (o *Operation) end(status OperationStatus, msg string) error {
	if o.Status != OperationRunning {
		return fmt.Errorf("%w: %s operation %d of %s is %s", ErrFinished, o.Type, o.ID, o.Release, o.Status)
	}
	o.Status, o.Error = status, msg
	return nil
}
