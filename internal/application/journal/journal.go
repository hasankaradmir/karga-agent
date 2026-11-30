// Package journal records the operations on releases and serializes them: one operation per release
// at a time (Locks), its start and its end in the state (Journal). The release service and the volume
// service share one Journal.
package journal

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/hasankaradmir/karga-server/internal/domain/release"
	"github.com/hasankaradmir/karga-server/internal/ports"
)

// Errors of an operation's start: its release is busy, or an earlier operation on it was cut off.
var (
	ErrLocked      = errors.New("another operation is running on this release")
	ErrInterrupted = errors.New("a previous operation on this release was interrupted")
)

// Journal records operations in the state: who started one and from where, which operation holds a
// release, and how it ended. Its Store, Now and Log are the state, clock and log of the services
// built on it.
type Journal struct {
	Store ports.StateStore
	Log   *slog.Logger
	Now   func() time.Time
	// PID and hostname mark this process's operations: one left running by another was interrupted.
	PID      int
	Hostname string
	Locks    Locks
	// unrecorded holds, by release, an operation whose end could not be written (a full disk), to
	// write before the release's next operation.
	unrecorded sync.Map
}

func Describe(op release.Operation) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s of revision %d started %s by pid %d on %s", op.Type, op.Revision, op.StartedAt.Local().Format(time.RFC3339), op.PID, op.Hostname)
	for _, s := range op.Steps {
		fmt.Fprintf(&b, "\n  %s %s %s: %s", s.Action, s.Kind, s.Name, s.Status)
		if s.Error != "" {
			fmt.Fprintf(&b, " (%s)", s.Error)
		}
	}
	return b.String()
}

// Begin records a running operation; the caller holds the release's lock. An interrupted operation
// is only overridden with force (D15).
func (s *Journal) Begin(ctx context.Context, rel, typ string, revision int, force bool, opts release.Options) (release.Operation, error) {
	s.RecordUnfinished(ctx, rel)
	op := release.Operation{Release: rel, Type: typ, Revision: revision, Status: release.OperationRunning,
		PID: s.PID, Hostname: s.Hostname, Actor: ActorOf(ctx), Options: opts, StartedAt: s.Now()}
	id, err := s.Store.BeginOperation(ctx, op, func(running *release.Operation) error {
		// Under the release's lock no operation of this process runs, and only one karga-server runs
		// on a home (its lock file): an operation left running is an earlier process's, whatever
		// process has its PID now.
		if !force {
			return fmt.Errorf("%w: %s\nInspect with 'karga status %s'; rerun with --force to continue", ErrInterrupted, Describe(*running), rel)
		}
		s.Log.Warn("aborting interrupted operation", "release", rel, "operation", running.ID)
		return running.Abort("")
	})
	op.ID = id
	if err == nil {
		s.Log.Info("operation", "operation_id", id, "release", rel, "type", typ, "revision", revision, "user", op.Actor, "client", agentOf(ctx))
	}
	return op, err
}

type actorKey struct{}

type agentKey struct{}

// WithAgent tells the operations started with ctx what client asked (its User-Agent), for the log.
func WithAgent(ctx context.Context, agent string) context.Context {
	return context.WithValue(ctx, agentKey{}, agent)
}

func agentOf(ctx context.Context) string { a, _ := ctx.Value(agentKey{}).(string); return a }

// WithActor tells the operations started with ctx who asked for them.
func WithActor(ctx context.Context, user string) context.Context {
	return context.WithValue(ctx, actorKey{}, user)
}

// ServerActor is the actor of what karga-server does on its own: repairs and resumed operations.
const ServerActor = "karga-server"

func ActorOf(ctx context.Context) string {
	if u, _ := ctx.Value(actorKey{}).(string); u != "" {
		return u
	}
	return ServerActor
}

// Finish records the end of an operation. It uses a context that survives cancellation (Ctrl-C) so
// the operation is not left running.
func (s *Journal) Finish(ctx context.Context, op release.Operation, err error) {
	ctx = context.WithoutCancel(ctx)
	var end error
	if err != nil {
		end = op.Fail(err)
	} else {
		end = op.Succeed()
	}
	if end != nil {
		s.Log.Error("finish operation", "release", op.Release, "error", end)
	}
	attrs := []any{"operation_id", op.ID, "release", op.Release, "type", op.Type, "revision", op.Revision, "status", op.Status,
		"duration", s.Now().Sub(op.StartedAt).Round(time.Millisecond).String()} // "10.8s" in JSON too
	if err != nil {
		s.Log.Warn("operation finished", append(attrs, "error", err)...)
	} else {
		s.Log.Info("operation finished", attrs...)
	}
	if ferr := s.Store.FinishOperation(ctx, op); ferr != nil {
		s.Log.Error("record operation result", "release", op.Release, "error", ferr)
		s.unrecorded.Store(op.Release, op) // not left running: written before the release's next operation
	}
}

// RecordUnfinished writes the end of rel's operation finish could not, if any: once there is room again, the
// release is not taken for interrupted.
func (s *Journal) RecordUnfinished(ctx context.Context, rel string) {
	v, ok := s.unrecorded.Load(rel)
	if !ok {
		return
	}
	if err := s.Store.FinishOperation(context.WithoutCancel(ctx), v.(release.Operation)); err != nil {
		return // still no room: the operation that follows says so
	}
	s.unrecorded.Delete(rel) // the release's lock is held: no other end of it is stored meanwhile
}
