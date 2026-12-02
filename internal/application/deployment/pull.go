// Pulling images while reporting how far the pull got.

package deployment

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/application/progress"
)

// pull makes image available; while Docker pulls it, every WaitEvery it reports how far it got.
func (r *run) pull(ctx context.Context, kind resource.Kind, name, image, policy string) error {
	var current, total atomic.Int64
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		start := time.Now()
		tick := time.NewTicker(r.e.waitEvery())
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				took := time.Since(start).Round(time.Second)
				if t := total.Load(); t > 0 {
					progress.Report(ctx, kind, name, progress.PhasePull, "pulling %s: %s/%s (%s)", image, bytesOf(current.Load()), bytesOf(t), took)
				} else {
					progress.Report(ctx, kind, name, progress.PhasePull, "pulling %s (%s)", image, took)
				}
			}
		}
	})
	if r.req.PullTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.req.PullTimeout)
		defer cancel()
	}
	err := r.rt.EnsureImage(ctx, image, policy, func(c, t int64) { current.Store(c); total.Store(t) })
	close(done)
	wg.Wait() // no progress event after this returns
	return err
}

// bytesOf writes n bytes as Docker does: kB, MB or GB (powers of 1000).
func bytesOf(n int64) string {
	switch {
	case n >= 1e9:
		return fmt.Sprintf("%.1fGB", float64(n)/1e9)
	case n >= 1e6:
		return fmt.Sprintf("%.0fMB", float64(n)/1e6)
	default:
		return fmt.Sprintf("%.0fkB", float64(n)/1e3)
	}
}
