package logging

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

const secret = "s3cr3t-pa55"

func TestRedaction(t *testing.T) {
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			var buf bytes.Buffer
			r := NewRedactor()
			r.Add(secret)
			log, err := New(&buf, format, slog.LevelDebug, r)
			if err != nil {
				t.Fatal(err)
			}
			log.Info("connecting with "+secret,
				"password", secret,
				"dsn", "postgres://app:"+secret+"@db",
				"err", errors.New("auth failed for "+secret),
			)
			log.WithGroup("db").Info("nested", "password", secret)

			out := buf.String()
			if strings.Contains(out, secret) {
				t.Fatalf("secret leaked:\n%s", out)
			}
			if got := strings.Count(out, redacted); got != 5 {
				t.Fatalf("want 5 redactions, got %d:\n%s", got, out)
			}
		})
	}
}

func TestRedactOverlappingSecrets(t *testing.T) {
	r := NewRedactor()
	r.Add("abcd")
	r.Add("abcdef")
	if got := r.Redact("x abcdef y"); got != "x "+redacted+" y" {
		t.Fatalf("got %q", got)
	}
}

func TestShortSecretIgnored(t *testing.T) {
	r := NewRedactor()
	for _, v := range []string{"", "1", "on", "abc"} {
		r.Add(v)
	}
	if got := r.Redact("hello on 1 abc"); got != "hello on 1 abc" {
		t.Fatalf("got %q", got)
	}
	r.Add("abcd")
	if got := r.Redact("x abcd"); got != "x "+redacted {
		t.Fatalf("got %q", got)
	}
}

func TestLevel(t *testing.T) {
	var buf bytes.Buffer
	log, err := New(&buf, "text", slog.LevelWarn, NewRedactor())
	if err != nil {
		t.Fatal(err)
	}
	log.Debug("hidden")
	log.Info("hidden")
	log.Warn("shown")
	if out := buf.String(); strings.Contains(out, "hidden") || !strings.Contains(out, "shown") {
		t.Fatalf("unexpected output:\n%s", out)
	}
}

func TestInvalidFormat(t *testing.T) {
	if _, err := New(&bytes.Buffer{}, "xml", slog.LevelInfo, NewRedactor()); err == nil {
		t.Fatal("expected error")
	}
}

// Redact runs on every attribute of every record: it must not sort the secrets each time.
func BenchmarkRedact(b *testing.B) {
	r := NewRedactor()
	for i := range 200 {
		r.Add(fmt.Sprintf("secret-value-%04d", i))
	}
	line := "level=INFO msg=reconciled release=cache resource=Workload/redis action=start status=done"
	for b.Loop() {
		_ = r.Redact(line)
	}
}
