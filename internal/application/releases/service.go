// Package releases implements the release lifecycle: install, upgrade, rollback, uninstall and reads.
package releases

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/hasankaradmir/karga-agent/internal/application/secrets"

	"github.com/hasankaradmir/karga-agent/internal/application/deployment"
	"github.com/hasankaradmir/karga-agent/internal/application/events"
	"github.com/hasankaradmir/karga-agent/internal/application/gateway"
	"github.com/hasankaradmir/karga-agent/internal/application/gatewaysettings"
	"github.com/hasankaradmir/karga-agent/internal/application/journal"
	"github.com/hasankaradmir/karga-agent/internal/application/proxyops"
	"github.com/hasankaradmir/karga-agent/internal/application/volumes"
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
const DefaultHistoryMax = 10

// historyMax is the number of revisions a request keeps (0: all).
func historyMax(n *int) int {
	if n == nil {
		return DefaultHistoryMax
	}
	return *n
}

// invalid marks an error as the caller's (a package that does not render, values that do not
// validate): it is ports.ErrInvalid. The message is unchanged.
type invalid struct{ error }

func (e invalid) Unwrap() error { return e.error }

func (invalid) Is(target error) bool { return target == ports.ErrInvalid }

// Service is the release service: its use cases, built once by New over the same journal and
// deployment steps; nothing outside the package reaches what they share.
type Service struct {
	// Lifecycle installs, upgrades, rolls back and uninstalls releases.
	Lifecycle *Lifecycle
	// Repairs brings releases back to their current revision (the reconciler) and pauses them.
	Repairs *Repairs
	// Recovery finishes or aborts, at start, the operations a stopped karga-agent left running.
	Recovery *Recovery
	// Reads answers questions about releases; it changes nothing.
	Reads *Reads
	// Containers reach into a release's containers: logs and exec.
	Containers *Containers
	// Volumes backs up and restores a release's volumes.
	Volumes *volumes.Service
	// Gateway reads and changes the host gateway.
	Gateway *gatewaysettings.Service

	journal *journal.Journal
	secrets *secrets.Keeper
	events  *events.Broker
}

// Lifecycle changes releases: install, upgrade, rollback and uninstall.
type Lifecycle struct {
	journal     *journal.Journal
	planner     *planner
	deployer    *deployer
	revisions   *revisions
	secrets     *secrets.Keeper
	repairs     *release.RepairHistory
	runtime     ports.Runtime
	env         *deployment.Env
	volumeFiles ports.VolumeFiles
}

// Repairs brings releases back to their current revision and pauses their repairs.
type Repairs struct {
	journal   *journal.Journal
	planner   *planner
	revisions *revisions
	secrets   *secrets.Keeper
	repairs   *release.RepairHistory
	runtime   ports.Runtime
	env       *deployment.Env
	gateway   *gateway.Gateway
}

// Recovery resumes interrupted operations: deployments and uninstalls through lifecycle, volume
// restores and backups through volumes.
type Recovery struct {
	journal   *journal.Journal
	deployer  *deployer
	revisions *revisions
	secrets   *secrets.Keeper
	runtime   ports.Runtime
	lifecycle *Lifecycle
	volumes   *volumes.Service
}

// Reads reads releases; it changes nothing.
type Reads struct {
	journal      *journal.Journal
	revisions    *revisions
	repairs      *release.RepairHistory
	runtime      ports.Runtime
	env          *deployment.Env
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
	// Runtime is the container runtime. Whether it can run karga's proxies is Host's to know
	// (Host.UseRuntime, once, where the service is made).
	Runtime ports.Runtime
	// Host is where deployments run: its proxies and network.
	Host *proxyops.Host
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
	hostGateway := gateway.New(deps.Runtime, deps.Host, gateway.Files{Gateway: deps.Files.Gateway, Settings: deps.Files.GatewaySettings, Releases: deps.Files.Releases}).WithLog(deps.Log)
	repairs := &release.RepairHistory{}
	keeper := secrets.New(secrets.Config{Key: key, Store: deps.Store, ReleaseFiles: deps.Files.Releases, Redact: deps.Redact, Log: deps.Log})
	env := deployment.NewEnv(deps.Host, deployment.EnvConfig{Files: deps.Files, Secrets: keeper, AllowedCaps: deps.AllowedCaps, Log: deps.Log})
	plans := &planner{journal: j, env: env}
	history := &revisions{journal: j, secrets: keeper, runtime: deps.Runtime, releaseFiles: deps.Files.Releases, volumeFiles: deps.Files.Volumes}
	deploys := &deployer{journal: j, planner: plans, revisions: history, secrets: keeper, repairs: repairs, runtime: deps.Runtime, env: env, notify: deps.Notify}
	lifecycle := &Lifecycle{journal: j, planner: plans, deployer: deploys, revisions: history, secrets: keeper, repairs: repairs,
		runtime: deps.Runtime, env: env, volumeFiles: deps.Files.Volumes}
	volumeList := volumes.New(volumes.Deps{Journal: j, Runtime: deps.Runtime, Env: env, Files: deps.Files.Volumes, Redact: deps.Redact, Secrets: keeper})
	return &Service{
		Lifecycle: lifecycle,
		Repairs: &Repairs{journal: j, planner: plans, revisions: history, secrets: keeper, repairs: repairs,
			runtime: deps.Runtime, env: env, gateway: hostGateway},
		Recovery: &Recovery{journal: j, deployer: deploys, revisions: history, secrets: keeper, runtime: deps.Runtime,
			lifecycle: lifecycle, volumes: volumeList},
		Reads: &Reads{journal: j, revisions: history, repairs: repairs, runtime: deps.Runtime, env: env,
			releaseFiles: deps.Files.Releases},
		Containers: &Containers{store: deps.Store, runtime: deps.Runtime, gateway: hostGateway},
		Volumes:    volumeList,
		Gateway: gatewaysettings.New(hostGateway, gateway.Files{Gateway: deps.Files.Gateway, Settings: deps.Files.GatewaySettings, Releases: deps.Files.Releases},
			deps.Runtime, deps.Log, journal.ActorOf),
		journal: j, secrets: keeper, events: broker,
	}, nil
}

// RegisterSecrets gives the log redactor the Secret values of every revision of every release kept
// on disk (secrets.Keeper.RegisterStored). karga-agent calls it when it starts.
func (svc *Service) RegisterSecrets(ctx context.Context) { svc.secrets.RegisterStored(ctx) }
