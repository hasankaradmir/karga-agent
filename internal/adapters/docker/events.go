package docker

import (
	"context"

	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/client"

	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// Events implements ports.Runtime.
func (r *Runtime) Events(ctx context.Context) (<-chan ports.RuntimeEvent, error) {
	res := r.c.Events(ctx, client.EventsListOptions{Filters: client.Filters{}.
		Add("type", "container").Add("label", ports.LabelManaged+"=true")})
	out := make(chan ports.RuntimeEvent)
	go r.pump(ctx, res, out)
	return out, nil
}

// pump sends the events of res to out until the stream or ctx ends, and closes out.
func (r *Runtime) pump(ctx context.Context, res client.EventsResult, out chan<- ports.RuntimeEvent) {
	defer close(out)
	for {
		select {
		case <-ctx.Done():
			return
		case err := <-res.Err:
			// The stream broke (Docker restarted, ...): say why; the caller reconnects.
			send(ctx, out, ports.RuntimeEvent{Err: err})
			return
		case m, ok := <-res.Messages:
			if !ok {
				return
			}
			if e, ok := r.eventOf(m); ok && !send(ctx, out, e) {
				return
			}
		}
	}
}

// send sends e to out unless ctx ends first; it reports whether it did.
func send(ctx context.Context, out chan<- ports.RuntimeEvent, e ports.RuntimeEvent) bool {
	select {
	case out <- e:
		return true
	case <-ctx.Done():
		return false
	}
}

// eventOf is the RuntimeEvent of container event m, if the reconciler acts on its action and the
// container is this KARGA_HOME's (container events carry its labels).
func (r *Runtime) eventOf(m events.Message) (ports.RuntimeEvent, bool) {
	action, ok := eventAction(string(m.Action))
	if !ok || !ports.OfHome(r.home, m.Actor.Attributes) {
		return ports.RuntimeEvent{}, false
	}
	return ports.RuntimeEvent{Release: m.Actor.Attributes[ports.LabelRelease], Container: m.Actor.Attributes["name"], Action: action}, true
}

// eventAction is the action the reconciler knows a Docker container action by, if it acts on it.
func eventAction(action string) (string, bool) {
	switch action {
	case "health_status: unhealthy":
		return "unhealthy", true
	case "die", "oom", "destroy", "stop", "start":
		return action, true
	}
	return "", false
}
