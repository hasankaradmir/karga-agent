package releases

import (
	"time"

	"github.com/hasankaradmir/karga-sdk/packages"
	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/application/deploying"
	"github.com/hasankaradmir/karga-agent/internal/application/repairs"
	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
)

// What the release service is asked and what it answers. internal/adapters/socketapi maps them to and from the
// API (karga-sdk/api); the service knows nothing of the wire.

// Values are what a user gives an install or upgrade, applied in this order onto the defaults.
type Values struct {
	Files  [][]byte       // contents of values files
	Sets   []packages.Set // --set and --set-string expressions, in the order given
	Strict bool           // reject values the schema does not declare
}

// InstallRequest installs the package in Archive (a .tgz a client sent), or else at Package (a
// directory or .tgz on this host).
type InstallRequest struct {
	CommonOptions
	Name, Package string
	Archive       []byte
	Values        Values
}

// UpgradeRequest moves a release to a new package version or new values.
type UpgradeRequest struct {
	CommonOptions
	Name, Package string
	Archive       []byte // as in InstallRequest
	Values        Values
	// ReuseValues starts from the current revision's overrides.
	ReuseValues bool
	// Install installs the release if it does not exist.
	Install bool
	// Strategy overrides the workloads' updateStrategy (recreate or replace); empty uses the spec.
	Strategy resource.Strategy
}

// RollbackRequest re-applies an earlier revision as a new revision.
type RollbackRequest struct {
	CommonOptions
	Name string
	// Revision 0 selects the last deployed revision before the current state.
	Revision int
	Strategy resource.Strategy
}

// LogsRequest selects containers to show logs of: the workloads of a release (all, or the named
// ones), its proxy, or the host gateway.
type LogsRequest struct {
	Release        string
	Workloads      []string
	Proxy, Gateway bool
	// Tail is the number of lines per container from the end (negative: all).
	Tail   int
	Follow bool
}

// ResourceStatus compares one applied resource with what the runtime reports.
type ResourceStatus struct {
	Kind              resource.Kind
	Name, RuntimeName string
	Revision          int
	// Desired is "applied", or "failed" when the last attempt to apply it failed.
	Desired string
	// Actual is the runtime state: running/healthy, exited, present or missing.
	Actual, Health string
	// Backend is the alias a proxy routes to.
	Backend string
	// Restarts counts restarts by the runtime; OOMKilled says the last run hit the memory limit.
	Restarts  int
	OOMKilled bool
}

// StatusReport is the desired vs actual state of a release.
type StatusReport struct {
	Release   release.Release
	Resources []ResourceStatus
	// Orphans are runtime objects labelled with the release that karga does not track.
	Orphans []string
	// Interrupted describes an operation that is still marked running.
	Interrupted string
	// Reconcile is the last reconciliation and what karga gave up repairing.
	Reconcile *ReconcileStatus
}

// ReconcileStatus is the reconciliation part of a status report.
type ReconcileStatus struct {
	Last          time.Time
	Status, Error string
	GaveUp        map[string]string
}

// RevisionDiff is how two revisions of a release differ.
type RevisionDiff struct {
	Release         string
	From, To        int
	Package, Values []planning.FieldChange
	Resources       []planning.ResourceDiff
}

// CommonOptions, UninstallRequest and Result are the deploy steps' (deploying), named here for the
// service's callers.
type (
	CommonOptions    = deploying.CommonOptions
	UninstallRequest = deploying.UninstallRequest
	Result           = deploying.Result
)

// ReconcileResult and SkippedBusy are the repairs' (repairs), named here for the service's callers.
type ReconcileResult = repairs.ReconcileResult

// SkippedBusy is a repair skipped because a command works on the release: try again soon.
const SkippedBusy = repairs.SkippedBusy

// ReconcileOperation is the operation type of a repair (repairs).
const ReconcileOperation = repairs.ReconcileOperation

// ResumeOperation is the type of the operation that finishes one karga-agent left running when it
// stopped (deploying).
const ResumeOperation = deploying.ResumeOperation
