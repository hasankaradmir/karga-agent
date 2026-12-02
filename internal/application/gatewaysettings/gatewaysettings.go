// Package gatewaysettings reads the gateway and changes its settings, as documents only (D47):
// each change is planned, confirmed when risky, kept as a revision and undone if the gateway does
// not route with it.
package gatewaysettings

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/hasankaradmir/karga-agent/internal/application/gateway"
	"github.com/hasankaradmir/karga-agent/internal/application/journal"
	"github.com/hasankaradmir/karga-agent/internal/application/platform"
	gatewaydomain "github.com/hasankaradmir/karga-agent/internal/domain/gateway"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// ErrNeedsConfirmation refuses settings with a risk the user did not agree to.
var ErrNeedsConfirmation = errors.New("confirmation needed")

// Service holds the gateway's settings and health.
type Service struct {
	gw    *gateway.Gateway
	files gateway.Files
	rt    ports.Runtime
	log   *slog.Logger
	actor func(context.Context) string // who asked, for the revision's history
}

// New returns the gateway settings service of gateway gw, with its files.
func New(gw *gateway.Gateway, files gateway.Files, rt ports.Runtime, log *slog.Logger, actor func(context.Context) string) *Service {
	return &Service{gw: gw, files: files, rt: rt, log: log, actor: actor}
}

// Routes lists what the gateway serves, across releases.
func (s *Service) Routes(ctx context.Context) ([]gateway.Exposed, error) {
	return s.gw.Routes(ctx)
}

// Settings returns the host's gateway settings and, per listener, the services using it.
func (s *Service) Settings(ctx context.Context) (gatewaydomain.Settings, map[string][]string, error) {
	settings, err := gateway.ReadSettings(s.files.Settings)
	if err != nil {
		return settings, nil, err
	}
	users, err := s.gw.Users(ctx)
	return settings, users, err
}

// Health reports the gateway container and whether its Envoy is ready.
func (s *Service) Health(ctx context.Context) (gateway.State, error) {
	return s.gw.Health(ctx)
}

// Diff compares a gateway document with the settings in force (D40); it changes nothing.
func (s *Service) Diff(ctx context.Context, content []byte) (gateway.SettingsPlan, error) {
	s.gw.PullImage(ctx)
	ctx, unlock, err := journal.LockGateway(ctx, s.files.Gateway)
	if err != nil {
		return gateway.SettingsPlan{}, err
	}
	defer unlock()
	plan, err := s.gw.PlanDocument(ctx, content)
	if err == nil {
		_, plan.Revision, err = s.files.Settings.Settings(0)
	}
	return plan, err
}

// Apply applies a gateway document as a new revision; see applySettings. With expect set, the
// settings in force must still be that revision (the one the user's diff showed): otherwise it is
// ErrConflict (SC-16). It returns the revision in force.
func (s *Service) Apply(ctx context.Context, content []byte, source string, confirmed bool, expect int) (gatewaydomain.SettingsRevision, error) {
	settings, err := gatewaydomain.ParseDocument(content)
	if err != nil {
		return gatewaydomain.SettingsRevision{}, fmt.Errorf("%w: gateway document: %w", ports.ErrInvalid, err)
	}
	if source == "" {
		source = "apply"
	}
	n, err := s.applySettings(ctx, source, confirmed, func(prev int) (gatewaydomain.Settings, error) {
		if expect > 0 && prev != expect {
			return gatewaydomain.Settings{}, fmt.Errorf("%w: the gateway settings changed since the diff (revision %d, now %d); run the command again", ports.ErrConflict, expect, prev)
		}
		return settings, nil
	})
	revs, herr := s.History()
	for _, r := range revs {
		if r.Revision == n {
			return r, errors.Join(err, herr)
		}
	}
	return gatewaydomain.SettingsRevision{Revision: n}, errors.Join(err, herr)
}

// Export returns revision n of the settings as a document (0: the one in force).
func (s *Service) Export(n int) ([]byte, error) {
	settings, _, err := s.files.Settings.Settings(n)
	if err != nil {
		return nil, err
	}
	return gatewaydomain.Document(settings), nil
}

// History lists the settings revisions kept, oldest first.
func (s *Service) History() ([]gatewaydomain.SettingsRevision, error) {
	return s.files.Settings.Revisions()
}

// applySettings applies the settings next returns as the next revision: settings with problems,
// or with a risk not confirmed, are refused; settings that change nothing write no revision. If
// the gateway does not route with them, the revision is dropped and the one before keeps serving.
// It returns the revision in force. All of it, next included, runs under the gateway lock.
func (s *Service) applySettings(ctx context.Context, source string, confirmed bool, next func(prev int) (gatewaydomain.Settings, error)) (int, error) {
	s.gw.PullImage(ctx) // validateEnvoy runs Envoy's image under the lock
	ctx, unlock, err := journal.LockGateway(ctx, s.files.Gateway)
	if err != nil {
		return 0, err
	}
	defer unlock()
	_, prev, err := s.files.Settings.Settings(0)
	if err != nil {
		return 0, err
	}
	settings, err := next(prev)
	if err != nil {
		return prev, err
	}
	plan, err := s.gw.PlanSettings(ctx, settings)
	switch {
	case err != nil:
		return prev, err
	case len(plan.Problems) > 0:
		return prev, fmt.Errorf("%w: gateway settings: %s", ports.ErrInvalid, strings.Join(plan.Problems, "; "))
	case plan.Risk != "" && !confirmed:
		return prev, fmt.Errorf("%w: %w: %s", ports.ErrInvalid, ErrNeedsConfirmation, plan.Risk)
	case len(plan.Changes) == 0:
		return prev, nil
	}
	// A karga-agent stopped from here until the gateway routes goes back to prev when it starts.
	if err := s.files.Settings.MarkPending(prev); err != nil {
		return prev, err
	}
	rev, err := s.files.Settings.WriteRevision(settings, s.actor(ctx), source)
	if err == nil {
		err = s.applyOrRevert(ctx, prev, func() error { return s.files.Settings.DropRevision(rev) })
	}
	if cerr := s.files.Settings.ClearPending(); cerr != nil && err == nil {
		err = cerr
	}
	if err != nil {
		return prev, err
	}
	return rev, nil
}

// Recover goes back to the gateway settings in force before an apply a stopped karga-agent left
// unconfirmed (SA-09), and syncs a running gateway with them. It runs when karga-agent starts.
func (s *Service) Recover(ctx context.Context) {
	ctx, unlock, err := journal.LockGateway(ctx, s.files.Gateway)
	if err != nil {
		s.log.Error("gateway recovery", "error", err)
		return
	}
	defer unlock()
	prev, reverted, err := s.files.Settings.RevertPending()
	switch {
	case err != nil:
		s.log.Error("gateway recovery", "error", err)
		return
	case !reverted:
		return
	}
	s.log.Warn("an interrupted gateway settings change was undone", "revision", prev)
	if _, err := s.gw.Current(ctx); errors.Is(err, ports.ErrNotFound) {
		return // applied when a release next exposes something
	}
	targets, err := s.gw.SyncLocked(ctx)
	if err == nil {
		err = s.gw.Wait(ctx, "", targets)
	}
	if err != nil {
		s.log.Error("gateway recovery: sync", "revision", prev, "error", err)
	}
}

// applyOrRevert syncs a running gateway with the settings in force and waits until it routes; on
// failure revert drops the new revision and the gateway is synced with revision prev again. The
// caller holds the gateway lock.
func (s *Service) applyOrRevert(ctx context.Context, prev int, revert func() error) error {
	name, err := s.gw.Current(ctx)
	if errors.Is(err, ports.ErrNotFound) {
		return nil // applied when a release next exposes something
	}
	if err == nil {
		var targets []gateway.Target
		if targets, err = s.gw.SyncLocked(ctx); err == nil {
			err = s.gw.Wait(ctx, "", targets)
		}
	}
	if err == nil {
		return nil
	}
	err = platform.EnvoyErr(ctx, s.rt, name, err)
	if rerr := revert(); rerr != nil {
		return errors.Join(err, rerr)
	}
	targets, serr := s.gw.SyncLocked(ctx)
	if serr == nil {
		serr = s.gw.Wait(ctx, "", targets)
	}
	if serr != nil {
		return fmt.Errorf("%w; revision %d is back but the gateway did not route with it either: %w", err, prev, serr)
	}
	return fmt.Errorf("%w; the gateway kept revision %d", err, prev)
}
