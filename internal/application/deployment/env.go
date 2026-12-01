// Package deployment turns a rendered manifest into runtime objects: it plans (planning.Make, with
// what this host supports) and executes a plan.
package deployment

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"sync"
	"time"

	"github.com/hasankaradmir/karga-agent/internal/application/releaseproxy"
	"github.com/hasankaradmir/karga-agent/internal/application/secrets"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/application/gateway"
	"github.com/hasankaradmir/karga-agent/internal/application/platform"
	"github.com/hasankaradmir/karga-agent/internal/application/readiness"
	"github.com/hasankaradmir/karga-agent/internal/domain/addressing"
	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// Env is what deployments need from where they run: the host's proxies, network and runtime
// support, the state home, and the keeper of secret material. karga-agent makes one per state
// home; nothing in it changes after NewEnv.
type Env struct {
	platform    *platform.Platform
	secrets     Secrets
	proxies     *releaseproxy.Proxies
	files       ports.Files
	allowedCaps []string
	ready       *readiness.Checker
	every       time.Duration
	log         *slog.Logger
}

// EnvConfig configures NewEnv.
type EnvConfig struct {
	// Files keeps the revisions' Config and Secret files and the proxies' directories (nil: none,
	// for tests that write no files).
	Files ports.Files
	// Secrets keys the digests of secret material and learns every Secret value before anything is
	// written or logged (nil: unkeyed digests and no redactor, for tests).
	Secrets Secrets
	// AllowedCaps are the capabilities beyond resource.DefaultCaps workloads may add.
	AllowedCaps []string
	// PollInterval is how often a wait checks workload status (default 500ms); WaitEvery how often a
	// long wait reports that it still waits (default 2s).
	PollInterval, WaitEvery time.Duration
	// Log receives what the gateway leaves out (nil: nothing).
	Log *slog.Logger
}

// Secrets is what deployments need of the keeper of secret material (secrets.Keeper).
type Secrets interface {
	// Digest is the keyed digest of data.
	Digest(data []byte) string
	// Register gives the log redactor every Secret value of resources.
	Register(resources []resource.Resource)
}

// NewEnv returns the deployment environment of platform.
func NewEnv(platform *platform.Platform, c EnvConfig) *Env {
	if c.Secrets == nil {
		c.Secrets = secrets.New(secrets.Config{})
	}
	poll, every := or(c.PollInterval, 500*time.Millisecond), or(c.WaitEvery, 2*time.Second)
	return &Env{platform: platform, secrets: c.Secrets, proxies: releaseproxy.New(platform, c.Files), files: c.Files, allowedCaps: c.AllowedCaps,
		ready: readiness.New(platform, poll, every), every: every, log: c.Log}
}

// gateway is the gateway, logging to the environment's log.
func (e *Env) gateway(rt ports.Runtime) *gateway.Gateway {
	return gateway.New(rt, e.platform, e.gatewayFiles()).WithLog(e.log)
}

// Platform is the platform the deployments run on.
func (e *Env) Platform() *platform.Platform { return e.platform }

// Readiness is the checker deployments wait for their workloads with.
func (e *Env) Readiness() *readiness.Checker { return e.ready }

func (e *Env) waitEvery() time.Duration { return e.every }

func or(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// Materialize writes rs's Configs and Secrets for revision of rel (ports.ReleaseFiles), after giving
// every secret value to the log redactor.
func (e *Env) Materialize(rel string, revision int, rs []resource.Resource) (map[planning.Key]string, error) {
	e.secrets.Register(rs)
	return e.files.Releases.Materialize(rel, revision, rs)
}

// Files are the files deployments keep.
func (e *Env) Files() ports.Files { return e.files }

// gatewayFiles are the files of the gateway.
func (e *Env) gatewayFiles() gateway.Files {
	return gateway.Files{Gateway: e.files.Gateway, Settings: e.files.GatewaySettings, Releases: e.files.Releases}
}

// ReleaseSubnets is the pool release networks get their subnets from, as packages see it.
func (e *Env) ReleaseSubnets() string { return e.platform.ReleasePool() }

// netMu makes a release network's subnet picked and taken at once, by every Env of the process.
var netMu sync.Mutex

// createNetwork creates a release network on a /24 of the pool no network of the runtime uses
// (D51). A subnet taken meanwhile by someone else (another process) is looked for again.
func (e *Env) createNetwork(ctx context.Context, rt ports.Runtime, req ports.NetworkRequest) error {
	netMu.Lock()
	defer netMu.Unlock()
	var err error
	for range 5 {
		var taken []netip.Prefix
		if taken, err = rt.NetworkSubnets(ctx); err != nil {
			return err
		}
		if req.Subnet, err = addressing.FreeReleaseSubnet(e.platform.ReleasePool(), taken); err != nil {
			return err
		}
		if err = rt.CreateNetwork(ctx, req); !errors.Is(err, ports.ErrSubnetTaken) {
			return err
		}
	}
	return err
}

// ProxyAdminDir is the directory holding the admin socket of release proxy container name.
func (e *Env) ProxyAdminDir(releaseName, name string) string {
	return e.proxies.AdminDir(releaseName, name)
}
