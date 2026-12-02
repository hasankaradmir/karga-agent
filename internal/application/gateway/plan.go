package gateway

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"

	gatewaydomain "github.com/hasankaradmir/karga-agent/internal/domain/gateway"
)

// SettingsPlan is what applying a gateway document would change (D40). Problems refuse it; Risk
// needs the user's confirmation; Settings are what it applies.
type SettingsPlan struct {
	Changes  []gatewaydomain.SettingsChange
	Problems []string
	Risk     string
	Settings gatewaydomain.Settings
	// Revision is the revision in force the plan compares with (0: none applied).
	Revision int
}

// PlanDocument is PlanSettings for a document as the user wrote it: one that does not parse is a
// problem.
func (g *Gateway) PlanDocument(ctx context.Context, content []byte) (SettingsPlan, error) {
	edited, err := gatewaydomain.ParseDocument(content)
	if err != nil {
		return SettingsPlan{Problems: []string{err.Error()}}, nil
	}
	return g.PlanSettings(ctx, edited)
}

// PlanSettings compares edited settings with the ones in force, under the gateway lock: they must
// validate, the listeners Services use must stay with their protocol, and a port the gateway
// starts to serve must be free.
func (g *Gateway) PlanSettings(ctx context.Context, edited gatewaydomain.Settings) (SettingsPlan, error) {
	applied, err := ReadSettings(g.files.Settings)
	if err != nil {
		return SettingsPlan{}, err
	}
	plan := SettingsPlan{Settings: edited, Problems: validationProblems(edited)}
	users, err := g.Users(ctx)
	if err != nil {
		return plan, err
	}
	plan.Changes = gatewaydomain.Changes(applied, edited)
	problems, risks := removalProblems(applied, edited, users)
	plan.Problems = append(plan.Problems, problems...)
	plan.Problems = append(plan.Problems, g.portProblems(applied, edited, users)...)
	if open := newlyOpen(applied, edited); len(open) > 0 {
		risks = append(risks, fmt.Sprintf("every exposed service becomes reachable on %s, from other machines too", strings.Join(open, ", ")))
	}
	risks = append(risks, gatewaydomain.Opened(applied, edited)...)
	plan.Risk = strings.Join(risks, "; ")
	err = g.envoyProblem(ctx, &plan)
	return plan, err
}

// validationProblems are edited's own problems, one per line of its validation error.
func validationProblems(edited gatewaydomain.Settings) []string {
	err := gatewaydomain.Validate(edited)
	if err == nil {
		return nil
	}
	_, msg, _ := strings.Cut(err.Error(), ": ") // without the "invalid: " prefix
	return strings.Split(msg, "\n")
}

// removalProblems refuses removing a listener in use or changing its protocol; removing one
// nobody uses is a risk.
func removalProblems(applied, edited gatewaydomain.Settings, users map[string][]string) (problems, risks []string) {
	for _, l := range applied.Listeners {
		n, ok := gatewaydomain.ListenerOf(edited, l.Name)
		switch {
		case !ok && len(users[l.Name]) > 0:
			problems = append(problems, fmt.Sprintf("listener %s is used by %s; remove those exposures first", l.Name, strings.Join(users[l.Name], ", ")))
		case !ok:
			risks = append(risks, "this removes listener "+l.Name)
		case n.Protocol != l.Protocol && len(users[l.Name]) > 0:
			problems = append(problems, fmt.Sprintf("listener %s is used by %s; its protocol cannot change", l.Name, strings.Join(users[l.Name], ", ")))
		}
	}
	return problems, risks
}

// portProblems are the ports another process holds where a listener in use opens anew.
func (g *Gateway) portProblems(applied, edited gatewaydomain.Settings, users map[string][]string) []string {
	var problems []string
	for _, n := range edited.Listeners {
		if len(users[n.Name]) == 0 {
			continue
		}
		old, had := gatewaydomain.ListenerOf(applied, n.Name)
		for _, ip := range edited.Listen {
			if had && old.Port == n.Port && slices.Contains(applied.Listen, ip) {
				continue
			}
			if taken, err := g.platform.Probe.PortTaken("tcp", ip, n.Port); err == nil && taken {
				problems = append(problems, fmt.Sprintf("listener %s: %s is taken by another process on this host", n.Name, net.JoinHostPort(ip, strconv.Itoa(n.Port))))
			}
		}
	}
	return problems
}

// newlyOpen are the addresses edited listens on, other than loopback, that applied did not.
func newlyOpen(applied, edited gatewaydomain.Settings) []string {
	var open []string
	for _, ip := range edited.Listen {
		if a := net.ParseIP(ip); a != nil && !a.IsLoopback() && !slices.Contains(applied.Listen, ip) {
			open = append(open, ip)
		}
	}
	return open
}

// envoyProblem lets Envoy check what karga's own checks passed (a certificate it cannot load, a
// limit it refuses), when there is a change and no problem yet.
func (g *Gateway) envoyProblem(ctx context.Context, plan *SettingsPlan) error {
	if len(plan.Problems) > 0 || len(plan.Changes) == 0 || !g.platform.Supported() {
		return nil
	}
	why, err := g.validateEnvoy(ctx, plan.Settings)
	if err != nil {
		return err
	}
	if why != "" {
		plan.Problems = append(plan.Problems, why)
	}
	return nil
}
