package docker

import (
	"context"

	"github.com/moby/moby/client"

	"github.com/hasankaradmir/karga-server/internal/ports"
)

// Events implements ports.Runtime.
func (r *Runtime) Events(ctx context.Context) (<-chan ports.RuntimeEvent, error) {
	res := r.c.Events(ctx, client.EventsListOptions{Filters: client.Filters{}.
		Add("type", "container").Add("label", ports.LabelManaged+"=true")})
	out := make(chan ports.RuntimeEvent)
	go func() {
		defer close(out)
		for {
			select {
			case <-ctx.Done():
				return
			case err := <-res.Err:
				// The stream broke (Docker restarted, ...): say why; the caller reconnects.
				select {
				case out <- ports.RuntimeEvent{Err: err}:
				case <-ctx.Done():
				}
				return
			case m, ok := <-res.Messages:
				if !ok {
					return
				}
				action := string(m.Action)
				switch action {
				case "health_status: unhealthy":
					action = "unhealthy"
				case "die", "oom", "destroy", "stop", "start":
				default:
					continue
				}
				if !ports.OfHome(r.home, m.Actor.Attributes) { // container events carry its labels
					continue
				}
				e := ports.RuntimeEvent{Release: m.Actor.Attributes[ports.LabelRelease], Container: m.Actor.Attributes["name"], Action: action}
				select {
				case out <- e:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out, nil
}
