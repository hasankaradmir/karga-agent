package repairs

import (
	"time"

	"github.com/hasankaradmir/karga-agent/internal/application/deploying"
	"github.com/hasankaradmir/karga-agent/internal/application/deployment"
	"github.com/hasankaradmir/karga-agent/internal/application/gateway"
	"github.com/hasankaradmir/karga-agent/internal/application/journal"
	"github.com/hasankaradmir/karga-agent/internal/application/readiness"
	"github.com/hasankaradmir/karga-agent/internal/application/secrets"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// ReconcileResult is what one reconciliation of a release did.
type ReconcileResult struct {
	Release string
	// Skipped says why nothing was looked at (SkippedBusy: try again soon).
	Skipped string
	Actions []release.Step
	// GaveUp lists the resources karga stopped repairing, with their last error.
	GaveUp map[string]string
}

// Repairs brings releases back to their current revision and pauses their repairs.
type Repairs struct {
	journal   *journal.Journal
	planner   *deploying.Planner
	revisions *deploying.Revisions
	secrets   *secrets.Keeper
	repairs   *release.RepairHistory
	runtime   ports.Runtime
	env       *deployment.Env
	readiness *readiness.Checker
	gateway   *gateway.Gateway
	// timeout bounds a repair's wait for what it recreated, pullTimeout each image pull.
	timeout, pullTimeout time.Duration
}

// SkippedBusy is ReconcileResult.Skipped while a command works on the release: it leaves the
// release as it should be, and the reconciler looks again once it ended.
const SkippedBusy = "an operation is running"

// Deps are what the repairs are made of.
type Deps struct {
	Journal   *journal.Journal
	Planner   *deploying.Planner
	Revisions *deploying.Revisions
	Secrets   *secrets.Keeper
	// History is the memory of the repairs, shared with the use cases that forget it.
	History *release.RepairHistory
	Runtime ports.Runtime
	Env     *deployment.Env
	// Readiness checks the health karga checks itself (tcp, http).
	Readiness *readiness.Checker
	Gateway   *gateway.Gateway
	// Timeout bounds a repair's wait for what it recreated, PullTimeout each of its image pulls
	// (zero: DefaultTimeout, DefaultPullTimeout).
	Timeout, PullTimeout time.Duration
}

// New returns the repairs of deps.
func New(deps Deps) *Repairs {
	if deps.Timeout == 0 {
		deps.Timeout = DefaultTimeout
	}
	if deps.PullTimeout == 0 {
		deps.PullTimeout = DefaultPullTimeout
	}
	return &Repairs{journal: deps.Journal, planner: deps.Planner, revisions: deps.Revisions, secrets: deps.Secrets,
		repairs: deps.History, runtime: deps.Runtime, env: deps.Env, readiness: deps.Readiness, gateway: deps.Gateway,
		timeout: deps.Timeout, pullTimeout: deps.PullTimeout}
}
