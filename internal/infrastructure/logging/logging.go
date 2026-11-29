// Package logging builds karga-server's slog logger with mandatory secret redaction.
package logging

import (
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"sync"
)

const redacted = "[REDACTED]"

// Redactor removes registered secret values from every log record.
// shortcut: plain substring match, so a short secret also masks unrelated text that contains it.
// karga-server registers the current revisions' Secret values when it starts.
// shortcut: secrets are never removed (uninstalled releases' too); add reference counting if that matters.
type Redactor struct {
	mu      sync.RWMutex
	secrets map[string]struct{}
	rep     *strings.Replacer // of secrets, longest first; rebuilt when one is added
}

// NewRedactor returns an empty Redactor.
func NewRedactor() *Redactor {
	return &Redactor{secrets: map[string]struct{}{}}
}

// minSecretLen is the shortest value masked, as the SDK's writeOnly check (minWriteOnlyLen): a
// one- or two-character secret ("1", "on") would turn every log line and error into a heap of
// [REDACTED] (SC-20). A real secret is longer.
const minSecretLen = 4

// Add registers a secret value. Values shorter than minSecretLen are ignored.
func (r *Redactor) Add(secret string) {
	if len(secret) < minSecretLen {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.secrets[secret]; ok {
		return
	}
	r.secrets[secret] = struct{}{}
	// Longest first: at one position the Replacer takes the first pair that matches, so a secret
	// that contains another one is not left half-masked.
	list := make([]string, 0, len(r.secrets))
	for k := range r.secrets {
		list = append(list, k)
	}
	sort.Slice(list, func(i, j int) bool { return len(list[i]) > len(list[j]) })
	pairs := make([]string, 0, 2*len(list))
	for _, sec := range list {
		pairs = append(pairs, sec, redacted)
	}
	r.rep = strings.NewReplacer(pairs...)
}

// Redact replaces every registered secret in s.
func (r *Redactor) Redact(s string) string {
	r.mu.RLock()
	rep := r.rep
	r.mu.RUnlock()
	if rep == nil {
		return s
	}
	return rep.Replace(s)
}

// ReplaceAttr is a slog.HandlerOptions.ReplaceAttr hook. It also sees the message attribute.
func (r *Redactor) ReplaceAttr(_ []string, a slog.Attr) slog.Attr {
	switch a.Value.Kind() {
	case slog.KindString:
		a.Value = slog.StringValue(r.Redact(a.Value.String()))
	case slog.KindAny:
		s := fmt.Sprint(a.Value.Any())
		if red := r.Redact(s); red != s {
			a.Value = slog.StringValue(red)
		}
	default: // numbers, times and groups hold no secret text (a group's attributes come here one by one)
	}
	return a
}

// New builds a logger writing records at level and above to w. format is "text" or "json".
func New(w io.Writer, format string, level slog.Level, r *Redactor) (*slog.Logger, error) {
	opts := &slog.HandlerOptions{Level: level, ReplaceAttr: r.ReplaceAttr}
	switch format {
	case "text":
		return slog.New(slog.NewTextHandler(w, opts)), nil
	case "json":
		return slog.New(slog.NewJSONHandler(w, opts)), nil
	default:
		return nil, fmt.Errorf("invalid log format %q: must be \"text\" or \"json\"", format)
	}
}
