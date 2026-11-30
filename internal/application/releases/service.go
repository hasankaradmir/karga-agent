// Package releases implements the release lifecycle: install, upgrade, rollback, uninstall and reads.
package releases

import (
	"log/slog"
	"os"
	"time"

	"github.com/hasankaradmir/karga-server/internal/application/deployment"
	"github.com/hasankaradmir/karga-server/internal/application/events"
	"github.com/hasankaradmir/karga-server/internal/application/gateway"
	"github.com/hasankaradmir/karga-server/internal/application/gatewaysettings"
	"github.com/hasankaradmir/karga-server/internal/application/journal"
	"github.com/hasankaradmir/karga-server/internal/application/proxyops"
	"github.com/hasankaradmir/karga-server/internal/application/volumes"
	"github.com/hasankaradmir/karga-server/internal/domain/release"
	"github.com/hasankaradmir/karga-server/internal/ports"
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

// Service is the release service. Its faces share one core: the state, the runtime, the locks and
// the deploy steps; nothing outside the package reaches it.
type Service struct {
	// Lifecycle installs, upgrades, rolls back and uninstalls releases.
	Lifecycle *Lifecycle
	// Repairs brings releases back to their current revision (the reconciler) and pauses them.
	Repairs *Repairs
	// Recovery finishes or aborts, at start, the operations a stopped karga-server left running.
	Recovery *Recovery
	// Reads answers questions about releases; it changes nothing.
	Reads *Reads
	// Containers reach into a release's containers: logs and exec.
	Containers *Containers
	// Volumes backs up and restores a release's volumes.
	Volumes *volumes.Service
	// Gateway reads and changes the host gateway.
	Gateway *gatewaysettings.Service

	*core
	events *events.Broker
}

// Lifecycle changes releases.
type Lifecycle struct{ *core }

// Repairs repairs releases and pauses their repairs.
type Repairs struct{ *core }

// Recovery resumes interrupted operations: deployments and uninstalls through life, volume
// restores and backups through vols.
type Recovery struct {
	*core
	life *Lifecycle
	vols *volumes.Service
}

// Reads reads releases; it changes nothing.
type Reads struct{ *core }

// Containers reach into a release's containers.
type Containers struct{ *core }

// core is what the faces share. It is set up by New and does not change after.
type core struct {
	*journal.Journal
	// env plans and applies deployments on this host; gw is the host gateway.
	env    *deployment.Env
	gw     *gateway.Gateway
	rt     ports.Runtime
	home   string
	files  ports.ReleaseFiles
	redact func(string) // registers secret values with the log redactor
	// notify is told the name of a release an install, upgrade or rollback changed.
	notify func(name string)

	repairs repairs
}

// Deps are what the release service is made of.
type Deps struct {
	Store ports.StateStore
	// Runtime is the container runtime. Whether it can run karga's proxies is Host's to know
	// (Host.UseRuntime, once, where the service is made).
	Runtime ports.Runtime
	// Host is where deployments run: its proxies and network.
	Host *proxyops.Host
	// Home is $KARGA_HOME (the gateway's and the volumes' files, until they have ports of their own).
	Home string
	// Files are the files under KARGA_HOME besides the state: the digest key, the revisions' Config
	// and Secret files, the release proxies' and the gateway's files.
	Files ports.Files
	// Redact registers secret values with the log redactor (nil: none); Mask replaces those it
	// knows in a text (nil: none), for what operations record.
	Redact func(string)
	Mask   func(string) string
	Log    *slog.Logger
	// AllowedCaps are the Linux capabilities, besides resource.DefaultCaps, the host administrator
	// lets packages add (karga-server --allow-capabilities).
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
	env := deployment.NewEnv(d.Host, deployment.EnvConfig{Home: d.Home, Files: d.Files, DigestKey: key, Redact: d.Redact, AllowedCaps: d.AllowedCaps, Log: d.Log})
	// Watchers get operations as stored: published below the masking, never with a secret in them.
	broker := &events.Broker{}
	d.Store = events.Publishing(d.Store, broker)
	if d.Mask != nil {
		d.Store = maskingStore{d.Store, d.Mask}
	}
	if d.Notify == nil {
		d.Notify = func(string) {}
	}
	c := &core{Journal: &journal.Journal{Store: d.Store, Log: d.Log, Now: time.Now, PID: os.Getpid(), Hostname: hostname},
		env: env, gw: gateway.New(d.Runtime, d.Host, gateway.Files{Gateway: d.Files.Gateway, Settings: d.Files.GatewaySettings, Releases: d.Files.Releases}).WithLog(d.Log), rt: d.Runtime, home: d.Home, files: d.Files.Releases, redact: d.Redact,
		notify: d.Notify}
	life := &Lifecycle{c}
	vols := volumes.New(volumes.Deps{Journal: c.Journal, Runtime: c.rt, Env: c.env, Home: c.home, Redact: c.redact, Secrets: c})
	return &Service{Lifecycle: life, Repairs: &Repairs{c}, Recovery: &Recovery{c, life, vols}, Reads: &Reads{c}, Containers: &Containers{c}, Volumes: vols,
		Gateway: gatewaysettings.New(c.gw, gateway.Files{Gateway: d.Files.Gateway, Settings: d.Files.GatewaySettings, Releases: d.Files.Releases}, c.rt, c.Log, journal.ActorOf), core: c, events: broker}, nil
}
