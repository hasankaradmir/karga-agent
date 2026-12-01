package deploying

import (
	"time"

	"github.com/hasankaradmir/karga-sdk/packages"

	"github.com/hasankaradmir/karga-agent/internal/application/deployment"
	"github.com/hasankaradmir/karga-agent/internal/application/journal"
	"github.com/hasankaradmir/karga-agent/internal/application/secrets"
	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// CommonOptions apply to every mutating command. Zero values leave the choice to the service.
type CommonOptions struct {
	DryRun bool
	// Timeout bounds how long the operation waits for workloads to become ready (0: DefaultTimeout).
	Timeout time.Duration
	// HistoryMax is how many revisions the release keeps (nil: DefaultHistoryMax; 0: unlimited).
	HistoryMax *int
	// Force aborts an interrupted operation (whose process is gone) instead of refusing to run.
	Force bool
	// DeleteVolumes allows a plan to delete volumes with retention delete, and their data.
	DeleteVolumes bool
}

// UninstallRequest removes a release's runtime objects.
type UninstallRequest struct {
	Name                                      string
	Force, DeleteVolumes, KeepHistory, DryRun bool
}

// Result describes what a mutating command did.
type Result struct {
	Release        string
	Revision, From int
	Status         string
	DryRun         bool
	// NoOp is set when an install or an upgrade found the release deployed with the same package and
	// values (and, for an upgrade, nothing to change on the runtime): no revision was made.
	NoOp bool
	Plan []planning.Summary
	// Warnings are problems that did not stop the operation.
	Warnings []string
	// Notes is the package's NOTES.txt for this revision.
	Notes string
}

// historyMax is the number of revisions a request keeps (0: all).
func historyMax(n *int) int {
	if n == nil {
		return DefaultHistoryMax
	}
	return *n
}

// DefaultHistoryMax is how many revisions are kept per release unless a request says otherwise (D13).
const DefaultHistoryMax = 10

// ResumeOperation is the type of the operation that finishes one karga-agent left running when it stopped.
const ResumeOperation = release.OpResume

// Deps are what the deploy steps are made of.
type Deps struct {
	Journal *journal.Journal
	Env     *deployment.Env
	Runtime ports.Runtime
	Secrets *secrets.Keeper
	// Repairs is the reconciler's memory of its repairs: a deployment or uninstall forgets the
	// release's.
	Repairs      *release.RepairHistory
	ReleaseFiles ports.ReleaseFiles
	VolumeFiles  ports.VolumeFiles
	// Notify is told the name of a release an install, upgrade or rollback changed (nil: nobody).
	Notify func(name string)
}

// Steps are the deploy steps of a state home: one Planner, Revisions and Deployer that share it.
type Steps struct {
	Planner   *Planner
	Revisions *Revisions
	Deployer  *Deployer
}

// New returns the deploy steps of deps.
func New(deps Deps) Steps {
	if deps.Notify == nil {
		deps.Notify = func(string) {}
	}
	planner := &Planner{journal: deps.Journal, env: deps.Env}
	revisions := &Revisions{journal: deps.Journal, secrets: deps.Secrets, runtime: deps.Runtime,
		releaseFiles: deps.ReleaseFiles, volumeFiles: deps.VolumeFiles}
	deployer := &Deployer{journal: deps.Journal, planner: planner, revisions: revisions, secrets: deps.Secrets,
		repairs: deps.Repairs, runtime: deps.Runtime, env: deps.Env, volumeFiles: deps.VolumeFiles, notify: deps.Notify}
	return Steps{Planner: planner, Revisions: revisions, Deployer: deployer}
}

// PackageOf is the package metadata a revision records.
func PackageOf(revision release.Revision) packages.Metadata {
	return packages.Metadata{Name: revision.PackageName, Version: revision.PackageVersion, Runtime: packages.Runtime{Supported: revision.RuntimeSupported}}
}
