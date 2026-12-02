// Package releases implements the release lifecycle: install, upgrade, rollback, uninstall and reads.
package releases

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/hasankaradmir/karga-agent/internal/application/deploying"
	"github.com/hasankaradmir/karga-agent/internal/application/readiness"
	"github.com/hasankaradmir/karga-agent/internal/application/recovery"
	"github.com/hasankaradmir/karga-agent/internal/application/repairs"
	"github.com/hasankaradmir/karga-agent/internal/application/restores"
	"github.com/hasankaradmir/karga-agent/internal/application/secrets"

	"github.com/hasankaradmir/karga-agent/internal/application/backups"
	"github.com/hasankaradmir/karga-agent/internal/application/deployment"
	"github.com/hasankaradmir/karga-agent/internal/application/events"
	"github.com/hasankaradmir/karga-agent/internal/application/gateway"
	"github.com/hasankaradmir/karga-agent/internal/application/gatewaysettings"
	"github.com/hasankaradmir/karga-agent/internal/application/journal"
	"github.com/hasankaradmir/karga-agent/internal/application/mounting"
	"github.com/hasankaradmir/karga-agent/internal/application/platform"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// Errors callers can check.
var (
	ErrLocked      = journal.ErrLocked
	ErrInterrupted = journal.ErrInterrupted
	ErrExists      = release.ErrExists
)

// DefaultHistoryMax is how many revisions are kept per release unless a request says otherwise (D13).
const DefaultHistoryMax = deploying.DefaultHistoryMax

// Service is the release service: its use cases, built once by New over the same journal and
// deployment steps; nothing outside the package reaches what they share.
type Service struct {
	// Lifecycle installs, upgrades, rolls back and uninstalls releases.
	Lifecycle *Lifecycle
	// Repairs brings releases back to their current revision (the reconciler) and pauses them.
	Repairs *repairs.Repairs
	// Recovery finishes or aborts, at start, the operations a stopped karga-agent left running.
	Recovery *recovery.Recovery
	// Reads answers questions about releases; it changes nothing.
	Reads *Reads
	// Containers reach into a release's containers: logs and exec.
	Containers *Containers
	// Backups copies a release's volumes out; Restores writes backups into them.
	Backups  *backups.Service
	Restores *restores.Service
	// Gateway reads and changes the gateway.
	Gateway *gatewaysettings.Service

	journal *journal.Journal
	secrets *secrets.Keeper
	events  *events.Broker
}

// Lifecycle changes releases: install, upgrade, rollback and uninstall.
type Lifecycle struct {
	journal   *journal.Journal
	planner   *deploying.Planner
	deployer  *deploying.Deployer
	revisions *deploying.Revisions
	secrets   *secrets.Keeper
}

// Reads reads releases; it changes nothing.
type Reads struct {
	journal      *journal.Journal
	revisions    *deploying.Revisions
	repairs      *release.RepairHistory
	runtime      ports.Runtime
	env          *deployment.Env
	readiness    *readiness.Checker
	releaseFiles ports.ReleaseFiles
}

// Containers reach into a release's containers.
type Containers struct {
	store   ports.StateStore
	runtime ports.Runtime
	gateway *gateway.Gateway
}

// Deps are what the release service is made of.
type Deps struct {
	Store ports.StateStore
	// Runtime is the container runtime. Whether it can run karga's proxies is Platform's to know
	// (Platform.UseRuntime, once, where the service is made).
	Runtime ports.Runtime
	// Platform is where deployments run: its proxies and network.
	Platform *platform.Platform
	// Files are the files under KARGA_HOME besides the state: the digest key, the revisions' Config
	// and Secret files, the release proxies' and the gateway's files.
	Files ports.Files
	// Redact registers secret values with the log redactor (nil: none); Mask replaces those it
	// knows in a text (nil: none), for what operations record.
	Redact func(string)
	Mask   func(string) string
	Log    *slog.Logger
	// AllowedCaps are the Linux capabilities, besides resource.DefaultCaps, the host administrator
	// lets packages add (karga-agent --allow-capabilities).
	AllowedCaps []string
	// ResumeRetry is the first pause before a resume the runtime was unavailable for runs again
	// (zero: recovery's default).
	ResumeRetry time.Duration
	// RepairTimeout and RepairPullTimeout bound the repairs' waits (zero: repairs' defaults).
	RepairTimeout, RepairPullTimeout time.Duration
	// Notify, if set, is told the name of a release an install, upgrade or rollback changed (the
	// reconciler's queue).
	Notify func(name string)
}

// New returns the release service of deps, with process defaults filled in. It reads (or creates) the
// state key, so every digest is keyed from the start.
func New(deps Deps) (*Service, error) {
	key, err := deps.Files.Keys.Key()
	if err != nil {
		return nil, err
	}
	hostname, _ := os.Hostname()
	if deps.Redact == nil {
		deps.Redact = func(string) {}
	}
	if deps.Log == nil {
		deps.Log = slog.New(slog.DiscardHandler)
	}
	// Watchers get operations as stored: published below the masking, never with a secret in them.
	broker := &events.Broker{}
	deps.Store = events.Publishing(deps.Store, broker)
	if deps.Mask != nil {
		deps.Store = secrets.Masking(deps.Store, deps.Mask)
	}
	if deps.Notify == nil {
		deps.Notify = func(string) {}
	}
	j := &journal.Journal{Store: deps.Store, Log: deps.Log, Now: time.Now, PID: os.Getpid(), Hostname: hostname}
	sharedGateway := gateway.New(deps.Runtime, deps.Platform, gateway.Files{Gateway: deps.Files.Gateway, Settings: deps.Files.GatewaySettings, Releases: deps.Files.Releases}).WithLog(deps.Log)
	repairHistory := &release.RepairHistory{}
	keeper := secrets.New(secrets.Config{Key: key, Store: deps.Store, ReleaseFiles: deps.Files.Releases, Redact: deps.Redact, Log: deps.Log})
	env := deployment.NewEnv(deps.Platform, deployment.EnvConfig{Files: deps.Files, Secrets: keeper, AllowedCaps: deps.AllowedCaps, Log: deps.Log})
	steps := deploying.New(deploying.Deps{Journal: j, Env: env, Runtime: deps.Runtime, Secrets: keeper, Repairs: repairHistory,
		ReleaseFiles: deps.Files.Releases, VolumeFiles: deps.Files.Volumes, Notify: deps.Notify})
	plans, history, deploys := steps.Planner, steps.Revisions, steps.Deployer
	lifecycle := &Lifecycle{journal: j, planner: plans, deployer: deploys, revisions: history, secrets: keeper}
	mounted := mounting.New(deps.Store, deps.Runtime, env)
	volumeBackups := backups.New(backups.Deps{Journal: j, Runtime: deps.Runtime, Volumes: mounted, Files: deps.Files.Volumes})
	volumeRestores := restores.New(restores.Deps{Journal: j, Runtime: deps.Runtime, Env: env, Materials: env.Materials(), Volumes: mounted, Files: deps.Files.Volumes, Secrets: keeper})
	return &Service{
		Lifecycle: lifecycle,
		Repairs: repairs.New(repairs.Deps{Journal: j, Planner: plans, Revisions: history, Secrets: keeper, History: repairHistory,
			Runtime: deps.Runtime, Env: env, Readiness: env.Readiness(), Gateway: sharedGateway, Timeout: deps.RepairTimeout, PullTimeout: deps.RepairPullTimeout}),
		Recovery: recovery.New(recovery.Deps{Journal: j, Deployer: deploys, Revisions: history, Secrets: keeper, Runtime: deps.Runtime,
			Backups: volumeBackups, Restores: volumeRestores, Retry: deps.ResumeRetry}),
		Reads: &Reads{journal: j, revisions: history, repairs: repairHistory, runtime: deps.Runtime, env: env, readiness: env.Readiness(),
			releaseFiles: deps.Files.Releases},
		Containers: &Containers{store: deps.Store, runtime: deps.Runtime, gateway: sharedGateway},
		Backups:    volumeBackups,
		Restores:   volumeRestores,
		Gateway: gatewaysettings.New(sharedGateway, gateway.Files{Gateway: deps.Files.Gateway, Settings: deps.Files.GatewaySettings, Releases: deps.Files.Releases},
			deps.Runtime, deps.Log, journal.ActorOf),
		journal: j, secrets: keeper, events: broker,
	}, nil
}

// RegisterSecrets gives the log redactor the Secret values of every revision of every release kept
// on disk (secrets.Keeper.RegisterStored). karga-agent calls it when it starts.
func (svc *Service) RegisterSecrets(ctx context.Context) { svc.secrets.RegisterStored(ctx) }
