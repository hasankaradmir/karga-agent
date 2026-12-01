package deployment

import (
	"time"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/application/progress"
	"github.com/hasankaradmir/karga-agent/internal/application/releaseproxy"
	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
)

// DefaultTimeout bounds how long Execute waits for workloads to become ready.
const DefaultTimeout = 5 * time.Minute

// ExecError is returned by Execute. Disrupted is false when the failure happened before any running
// workload was stopped, removed or created: what ran before still runs, unchanged.
type ExecError struct {
	Err       error
	Disrupted bool
	// Down are the workloads left without a running container: the previous one was replaced
	// (recreate) by one that did not get ready and was stopped.
	Down []string
}

func (e *ExecError) Error() string { return e.Err.Error() }

func (e *ExecError) Unwrap() error { return e.Err }

// ExecRequest applies Plan, computed from Resources against the applied state, as revision Revision.
type ExecRequest struct {
	Release   string
	Revision  int
	Supported []string
	// Resources is the full desired manifest (pre-flight and materialization need all of it).
	Resources []resource.Resource
	Plan      planning.Plan
	Timeout   time.Duration
	// PullTimeout bounds each image pull (0: none, the runtime's own limit).
	PullTimeout time.Duration
	// OnStep is called after every runtime step so the caller can record applied state and progress.
	OnStep func(planning.Change, release.Step) error
	// OnProgress, if set, receives what is going on as it happens (for display only).
	OnProgress progress.Emit
	ProxyUser  string
	// OnWarning, if set, receives problems that do not stop the deployment.
	OnWarning func(string)
}

// proxyRequest is the release proxy the deployment of req creates.
func (req ExecRequest) proxyRequest() releaseproxy.Request {
	return releaseproxy.Request{Release: req.Release, Revision: req.Revision, User: req.ProxyUser, Plan: req.Plan}
}
