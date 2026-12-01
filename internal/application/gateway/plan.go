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
	plan := SettingsPlan{Settings: edited}
	if err := gatewaydomain.Validate(edited); err != nil {
		_, msg, _ := strings.Cut(err.Error(), ": ") // without the "invalid: " prefix
		plan.Problems = append(plan.Problems, strings.Split(msg, "\n")...)
	}
	users, err := g.Users(ctx)
	if err != nil {
		return plan, err
	}
	plan.Changes = gatewaydomain.Changes(applied, edited)
	var risks []string
	for _, l := range applied.Listeners {
		n, ok := gatewaydomain.ListenerOf(edited, l.Name)
		switch {
		case !ok && len(users[l.Name]) > 0:
			plan.Problems = append(plan.Problems, fmt.Sprintf("listener %s is used by %s; remove those exposures first", l.Name, strings.Join(users[l.Name], ", ")))
		case !ok:
			risks = append(risks, "this removes listener "+l.Name)
		case n.Protocol != l.Protocol && len(users[l.Name]) > 0:
			plan.Problems = append(plan.Problems, fmt.Sprintf("listener %s is used by %s; its protocol cannot change", l.Name, strings.Join(users[l.Name], ", ")))
		}
	}
	// A listener in use opens where it was not open: nothing else may hold the port.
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
				plan.Problems = append(plan.Problems, fmt.Sprintf("listener %s: %s is taken by another process on this host", n.Name, net.JoinHostPort(ip, strconv.Itoa(n.Port))))
			}
		}
	}
	var open []string
	for _, ip := range edited.Listen {
		if a := net.ParseIP(ip); a != nil && !a.IsLoopback() && !slices.Contains(applied.Listen, ip) {
			open = append(open, ip)
		}
	}
	if len(open) > 0 {
		risks = append(risks, fmt.Sprintf("every exposed service becomes reachable on %s, from other machines too", strings.Join(open, ", ")))
	}
	risks = append(risks, gatewaydomain.Opened(applied, edited)...)
	plan.Risk = strings.Join(risks, "; ")
	// Envoy checks what karga's own checks passed (a certificate it cannot load, a limit it refuses).
	if len(plan.Problems) == 0 && len(plan.Changes) > 0 && g.platform.Supported() {
		why, err := g.validateEnvoy(ctx, edited)
		if err != nil {
			return plan, err
		}
		if why != "" {
			plan.Problems = append(plan.Problems, why)
		}
	}
	return plan, nil
}
