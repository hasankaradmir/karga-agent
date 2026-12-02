// Package progress carries the live progress of a deployment or a volume operation to whoever
// shows it (the API streams it to the CLI).
package progress

import (
	"context"
	"fmt"

	"github.com/hasankaradmir/karga-sdk/resource"
)

// Event reports what an operation is doing, for a live progress display.
type Event struct {
	Kind   resource.Kind
	Name   string
	Phase  Phase
	Detail string
}

// Phase is a step of an Event.
type Phase string

// Progress phases.
const (
	PhasePull   Phase = "pull"
	PhaseCreate Phase = "create"
	PhaseStart  Phase = "start"
	PhaseWait   Phase = "wait"
	PhaseSwitch Phase = "switch"
	PhaseDrain  Phase = "drain"
	PhaseStop   Phase = "stop"
	PhaseRemove Phase = "remove"
	PhaseDone   Phase = "done"
	PhaseFailed Phase = "failed"
)

// Emit receives progress events; a nil Emit drops them.
type Emit func(Event)

// Send reports one event to emit, if it is set.
func (emit Emit) Send(kind resource.Kind, name string, phase Phase, detail string) {
	if emit != nil {
		emit(Event{Kind: kind, Name: name, Phase: phase, Detail: detail})
	}
}

type key struct{}

// With returns ctx carrying emit: Report sends what runs with it there. A nil emit leaves ctx as is.
func With(ctx context.Context, emit Emit) context.Context {
	if emit == nil {
		return ctx
	}
	return context.WithValue(ctx, key{}, emit)
}

// Report sends an event to the Emit ctx carries, if any.
func Report(ctx context.Context, kind resource.Kind, name string, phase Phase, format string, args ...any) {
	if emit, ok := ctx.Value(key{}).(Emit); ok {
		emit(Event{Kind: kind, Name: name, Phase: phase, Detail: fmt.Sprintf(format, args...)})
	}
}
