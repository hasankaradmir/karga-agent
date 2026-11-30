package deployment

import (
	"context"
	"fmt"

	"github.com/hasankaradmir/karga-sdk/resource"
)

// Event reports what Execute is doing, for a live progress display.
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

type progressKey struct{}

func withProgress(ctx context.Context, fn func(Event)) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, progressKey{}, fn)
}

// progress reports an event to the callback carried by ctx, if any.
func progress(ctx context.Context, kind resource.Kind, name string, phase Phase, format string, args ...any) {
	if fn, ok := ctx.Value(progressKey{}).(func(Event)); ok {
		fn(Event{Kind: kind, Name: name, Phase: phase, Detail: fmt.Sprintf(format, args...)})
	}
}
