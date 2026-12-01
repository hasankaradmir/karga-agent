// Package releases implements the release lifecycle: install, upgrade, rollback, uninstall and reads.
package releases

import (
	"log/slog"
	"os"
	"time"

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
	secrets *secretFiles
	events  *events.Broker
}

// Lifecycle changes releases: install, upgrade, rollback and uninstall.
type Lifecycle struct {
	journal     *journal.Journal
	planner     *planner
	deployer    *deployer
	revisions   *revisions
	secrets     *secretFiles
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
	secrets   *secretFiles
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
	secrets   *secretFiles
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

// secretFiles keeps secret material out of what is recorded: the keyed digests of values and
// manifests, the Secret values a revision wrote to disk, and the log redactor's knowledge of them.
type secretFiles struct {
	journal      *journal.Journal
	env          *deployment.Env
	releaseFiles ports.ReleaseFiles
	redact       func(string) // registers secret values with the log redactor
}

// planner turns a release's desired revision into a plan against what the runtime has.
type planner struct {
	journal *journal.Journal
	env     *deployment.Env
}

// revisions keeps a release's recorded state: the applied resources step by step, the outcome of
// a revision, and the history it prunes.
type revisions struct {
	journal      *journal.Journal
	secrets      *secretFiles
	runtime      ports.Runtime
	releaseFiles ports.ReleaseFiles
	volumeFiles  ports.VolumeFiles
}

// deployer applies a desired revision: it plans, records the revision and runs the plan as one
// operation, and settles the outcome.
type deployer struct {
	journal   *journal.Journal
	planner   *planner
	revisions *revisions
	secrets   *secretFiles
	repairs   *release.RepairHistory
	runtime   ports.Runtime
	env       *deployment.Env
	// notify is told the name of a release an install, upgrade or rollback changed.
	notify func(name string)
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

// New returns the release service of d, with process defaults filled in. It reads (or creates) the
// state key, so every digest is keyed from the start.
func New(d Deps) (*Service, error) {
	key, err := d.Files.Keys.Key()
	if err != nil {
		return nil, err
	}
	hostname, _ := os.Hostname()
	if d.Redact == nil {
		d.Redact = func(string) {}
	}
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}
	env := deployment.NewEnv(d.Host, deployment.EnvConfig{Files: d.Files, DigestKey: key, Redact: d.Redact, AllowedCaps: d.AllowedCaps, Log: d.Log})
	// Watchers get operations as stored: published below the masking, never with a secret in them.
	broker := &events.Broker{}
	d.Store = events.Publishing(d.Store, broker)
	if d.Mask != nil {
		d.Store = maskingStore{d.Store, d.Mask}
	}
	if d.Notify == nil {
		d.Notify = func(string) {}
	}
	j := &journal.Journal{Store: d.Store, Log: d.Log, Now: time.Now, PID: os.Getpid(), Hostname: hostname}
	gw := gateway.New(d.Runtime, d.Host, gateway.Files{Gateway: d.Files.Gateway, Settings: d.Files.GatewaySettings, Releases: d.Files.Releases}).WithLog(d.Log)
	repairs := &release.RepairHistory{}
	secrets := &secretFiles{journal: j, env: env, releaseFiles: d.Files.Releases, redact: d.Redact}
	plans := &planner{journal: j, env: env}
	history := &revisions{journal: j, secrets: secrets, runtime: d.Runtime, releaseFiles: d.Files.Releases, volumeFiles: d.Files.Volumes}
	deploys := &deployer{journal: j, planner: plans, revisions: history, secrets: secrets, repairs: repairs, runtime: d.Runtime, env: env, notify: d.Notify}
	lifecycle := &Lifecycle{journal: j, planner: plans, deployer: deploys, revisions: history, secrets: secrets, repairs: repairs,
		runtime: d.Runtime, env: env, volumeFiles: d.Files.Volumes}
	vols := volumes.New(volumes.Deps{Journal: j, Runtime: d.Runtime, Env: env, Files: d.Files.Volumes, Redact: d.Redact, Secrets: secrets})
	return &Service{
		Lifecycle: lifecycle,
		Repairs: &Repairs{journal: j, planner: plans, revisions: history, secrets: secrets, repairs: repairs,
			runtime: d.Runtime, env: env, gateway: gw},
		Recovery: &Recovery{journal: j, deployer: deploys, revisions: history, secrets: secrets, runtime: d.Runtime,
			lifecycle: lifecycle, volumes: vols},
		Reads: &Reads{journal: j, revisions: history, repairs: repairs, runtime: d.Runtime, env: env,
			releaseFiles: d.Files.Releases},
		Containers: &Containers{store: d.Store, runtime: d.Runtime, gateway: gw},
		Volumes:    vols,
		Gateway: gatewaysettings.New(gw, gateway.Files{Gateway: d.Files.Gateway, Settings: d.Files.GatewaySettings, Releases: d.Files.Releases},
			d.Runtime, d.Log, journal.ActorOf),
		journal: j, secrets: secrets, events: broker,
	}, nil
}
