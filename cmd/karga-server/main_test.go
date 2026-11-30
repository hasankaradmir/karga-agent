package main

import (
	"bytes"
	"errors"
	"flag"
	"strings"
	"testing"
)

// run stops before serving on what it cannot use; --version prints and returns.
func TestRun(t *testing.T) {
	var out, errOut bytes.Buffer
	if err := run([]string{"--version"}, &out, &errOut); err != nil || !strings.HasPrefix(out.String(), "karga-server ") {
		t.Fatalf("--version: %q %v", out.String(), err)
	}
	if err := run([]string{"--no-such-flag"}, &out, &errOut); !errors.As(err, new(usageError)) {
		t.Fatalf("unknown flag: %v, want a usage error", err)
	}
	if err := run([]string{"-h"}, &out, &errOut); !errors.Is(err, flag.ErrHelp) || !strings.Contains(errOut.String(), "-home") {
		t.Fatalf("-h: %v", err)
	}
	for _, args := range []string{"--reconcile-interval=-1s", "--shutdown-grace=-1s"} {
		if err := run([]string{args}, &out, &errOut); !errors.As(err, new(usageError)) || !strings.Contains(err.Error(), "negative") {
			t.Errorf("%s: %v, want a usage error", args, err)
		}
	}
	home := t.TempDir()
	for args, want := range map[string]string{
		"--edge-subnet 10.0.0.0/8": "edge",
		"--log-level loud":         "--log-level",
		"--log-format xml":         "xml",
	} {
		err := run(append([]string{"--home", home}, strings.Fields(args)...), &out, &errOut)
		if err == nil || errors.As(err, new(usageError)) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want an error naming %q", args, err, want)
		}
	}
	if got := splitList(" NET_ADMIN, ,SYS_TIME,"); strings.Join(got, "|") != "NET_ADMIN|SYS_TIME" {
		t.Fatalf("splitList: %q", got)
	}
}
