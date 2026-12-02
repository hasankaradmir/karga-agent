package gateway

import (
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
)

// SettingsChange is one difference: Kind "listener", "listen" or "accessLog"; Action "add",
// "remove" or "change".
type SettingsChange struct {
	Kind, Name, Action string
	Fields             []string
}

// Changes lists what differs between the applied settings and the edited ones.
func Changes(applied, edited Settings) []SettingsChange {
	var out []SettingsChange
	if !slices.Equal(applied.Listen, edited.Listen) {
		out = append(out, SettingsChange{Kind: "listen", Action: "change",
			Fields: []string{strings.Join(applied.Listen, ",") + " -> " + strings.Join(edited.Listen, ",")}})
	}
	if applied.AccessLog != edited.AccessLog {
		out = append(out, SettingsChange{Kind: "accessLog", Action: "change", Fields: []string{onOff(applied.AccessLog) + " -> " + onOff(edited.AccessLog)}})
	}
	for _, l := range applied.Listeners {
		if c, changed := listenerChange(l, edited); changed {
			out = append(out, c)
		}
	}
	for _, n := range edited.Listeners {
		if _, ok := ListenerOf(applied, n.Name); !ok {
			out = append(out, SettingsChange{Kind: "listener", Name: n.Name, Action: "add", Fields: setFields(n)})
		}
	}
	return out
}

// listenerChange is what becomes of applied listener l in edited: removed, or the fields that
// change; false when it stays as it is.
func listenerChange(l Listener, edited Settings) (SettingsChange, bool) {
	n, ok := ListenerOf(edited, l.Name)
	if !ok {
		return SettingsChange{Kind: "listener", Name: l.Name, Action: "remove"}, true
	}
	var fields []string
	for _, f := range listenerFields {
		if a, b := f.get(l), f.get(n); a != b {
			fields = append(fields, fmt.Sprintf("%s: %s -> %s", f.name, dash(a), dash(b)))
		}
	}
	return SettingsChange{Kind: "listener", Name: l.Name, Action: "change", Fields: fields}, len(fields) > 0
}

// setFields are the fields of a new listener n that are set.
func setFields(n Listener) []string {
	var fields []string
	for _, f := range listenerFields {
		if v := f.get(n); v != "" {
			fields = append(fields, f.name+": "+v)
		}
	}
	return fields
}

var listenerFields = []struct {
	name string
	get  func(Listener) string
}{
	{"port", func(l Listener) string { return strconv.Itoa(l.Port) }},
	{"protocol", func(l Listener) string { return l.Protocol }},
	{"timeout", func(l Listener) string { return l.Timeout }},
	{"idleTimeout", func(l Listener) string { return l.IdleTimeout }},
	{"maxBody", func(l Listener) string { return l.MaxBody }},
	{"rateLimit", func(l Listener) string { return l.RateLimit }},
	{"proxyProtocol", func(l Listener) string { return l.ProxyProtocol }},
	{"redirectHTTPS", func(l Listener) string {
		if l.RedirectHTTPS {
			return "on"
		}
		return ""
	}},
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// Opened says which ports the gateway starts to serve on an address other machines reach.
func Opened(applied, edited Settings) []string {
	var risks []string
	for _, n := range edited.Listeners {
		if old, had := ListenerOf(applied, n.Name); had && old.Port == n.Port {
			continue
		}
		if addrs := Reachable(edited.Listen, n.Port); len(addrs) > 0 {
			risks = append(risks, fmt.Sprintf("listener %s opens %s to other machines", n.Name, strings.Join(addrs, ", ")))
		}
	}
	return risks
}

// Reachable are the addresses of listen, with port, that other hosts can reach: every one but a
// loopback address.
func Reachable(listen []string, port int) []string {
	var out []string
	for _, ip := range listen {
		if a := net.ParseIP(ip); a == nil || a.IsLoopback() {
			continue
		}
		out = append(out, net.JoinHostPort(ip, strconv.Itoa(port)))
	}
	return out
}
