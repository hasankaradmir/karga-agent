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
	r.secrets[secret] = struct{}{}
	r.mu.Unlock()
}

// Redact replaces every registered secret in s.
func (r *Redactor) Redact(s string) string {
	r.mu.RLock()
	list := make([]string, 0, len(r.secrets))
	for k := range r.secrets {
		list = append(list, k)
	}
	r.mu.RUnlock()
	// Longest first, so a secret that contains another one is not left half-masked.
	sort.Slice(list, func(i, j int) bool { return len(list[i]) > len(list[j]) })
	for _, sec := range list {
		s = strings.ReplaceAll(s, sec, redacted)
	}
	return s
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
