package docker

import (
	"context"
	"fmt"
	"iter"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/containerd/errdefs/pkg/errhttp"
	"github.com/moby/moby/api/types/jsonstream"
	"github.com/moby/moby/client"

	"github.com/hasankaradmir/karga-server/internal/ports"
)

// RemoveImage implements ports.Runtime. It never forces: Docker keeps an image a container uses.
func (r *Runtime) RemoveImage(ctx context.Context, ref string) error {
	ctx, cancel := bounded(ctx, callTimeout)
	defer cancel()
	_, err := r.c.ImageRemove(ctx, ref, client.ImageRemoveOptions{})
	return ignoreNotFound(wrap(err, "remove image "+ref))
}

// EnsureImage implements ports.Runtime.
// shortcut: pulls are anonymous; private registries need credentials from the docker config.
func (r *Runtime) EnsureImage(ctx context.Context, ref, policy string, progress func(current, total int64)) error {
	ctx, cancel := context.WithTimeout(ctx, pullTimeout)
	defer cancel()
	if policy != "always" {
		_, err := r.c.ImageInspect(ctx, ref)
		switch {
		case err == nil:
			return nil
		case !cerrdefs.IsNotFound(err):
			return wrap(err, "inspect image "+ref)
		case policy == "never":
			return fmt.Errorf("image %s is not present locally and pullPolicy is never: %w", ref, ports.ErrImageNotFound)
		}
	}
	// A registry that stops sending (a stalled download) ends the pull long before pullTimeout.
	pctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	idle := time.AfterFunc(pullStall, func() { stop(fmt.Errorf("pull image %s: no progress for %s", ref, pullStall)) })
	defer idle.Stop()
	resp, err := r.c.ImagePull(pctx, ref, client.ImagePullOptions{})
	if err == nil {
		err = readPull(resp.JSONMessages(pctx), func() { idle.Reset(pullStall) }, progress)
		_ = resp.Close()
	}
	if err == nil {
		return nil
	}
	if pctx.Err() != nil && ctx.Err() == nil {
		return context.Cause(pctx)
	}
	msg := err.Error()
	if cerrdefs.IsNotFound(err) || strings.Contains(msg, "manifest unknown") || strings.Contains(msg, "pull access denied") {
		return fmt.Errorf("image %s was not found in its registry; check the repository and tag (%s): %w",
			ref, strings.TrimPrefix(msg, "Error response from daemon: "), ports.ErrImageNotFound)
	}
	return wrap(err, "pull image "+ref)
}

// readPull reads a pull's messages to the end, calling alive at each, as the client's Wait does (an error message becomes
// an error of its HTTP code), and reports the bytes downloaded so far of the layers seen so far.
func readPull(msgs iter.Seq2[jsonstream.Message, error], alive func(), progress func(current, total int64)) error {
	type layer struct{ current, total int64 }
	layers := map[string]*layer{}
	for m, err := range msgs {
		if err != nil {
			return err
		}
		if alive != nil {
			alive()
		}
		if m.Error != nil {
			return &pullError{msg: m.Error.Message, errdef: errhttp.ToNative(m.Error.Code)}
		}
		if progress == nil || m.ID == "" {
			continue
		}
		l := layers[m.ID]
		switch {
		case m.Status == "Downloading" && m.Progress != nil && m.Progress.Total > 0:
			if l == nil {
				l = &layer{}
				layers[m.ID] = l
			}
			l.current, l.total = m.Progress.Current, m.Progress.Total
		case m.Status == "Download complete" && l != nil:
			l.current = l.total
		default:
			continue
		}
		var current, total int64
		for _, l := range layers {
			current, total = current+l.current, total+l.total
		}
		progress(current, total)
	}
	return nil
}

// pullError is an error the daemon reported in a pull's messages, with its kind (errdefs).
type pullError struct {
	msg    string
	errdef error
}

func (e *pullError) Error() string { return e.msg }

func (e *pullError) Unwrap() error { return e.errdef }
