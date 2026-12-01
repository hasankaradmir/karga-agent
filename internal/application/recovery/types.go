package recovery

import (
	"time"

	"github.com/hasankaradmir/karga-agent/internal/application/deploying"
	"github.com/hasankaradmir/karga-agent/internal/application/journal"
	"github.com/hasankaradmir/karga-agent/internal/application/secrets"
	"github.com/hasankaradmir/karga-agent/internal/application/volumes"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// Recovery resumes interrupted operations: deployments and uninstalls through the deployer, volume
// restores and backups through volumes.
type Recovery struct {
	journal   *journal.Journal
	deployer  *deploying.Deployer
	revisions *deploying.Revisions
	secrets   *secrets.Keeper
	runtime   ports.Runtime
	volumes   *volumes.Service
	// retry is the first pause before an operation is resumed again when the runtime is
	// unavailable; it doubles up to retryMax.
	retry time.Duration
}

// Deps are what the recovery is made of.
type Deps struct {
	Journal   *journal.Journal
	Deployer  *deploying.Deployer
	Revisions *deploying.Revisions
	Secrets   *secrets.Keeper
	Runtime   ports.Runtime
	Volumes   *volumes.Service
	// Retry is the first pause before a resume the runtime was unavailable for runs again (zero:
	// DefaultRetry).
	Retry time.Duration
}

// DefaultRetry is the first pause before a resume runs again: it doubles up to retryMax.
const DefaultRetry = 5 * time.Second

// New returns the recovery of deps.
func New(deps Deps) *Recovery {
	if deps.Retry == 0 {
		deps.Retry = DefaultRetry
	}
	return &Recovery{journal: deps.Journal, deployer: deps.Deployer, revisions: deps.Revisions, secrets: deps.Secrets,
		runtime: deps.Runtime, volumes: deps.Volumes, retry: deps.Retry}
}
