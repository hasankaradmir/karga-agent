// Command karga-agent owns karga's state and container runtime and serves the karga CLI on a
// local unix socket.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/hasankaradmir/karga-agent/internal/domain/addressing"
	"github.com/hasankaradmir/karga-agent/internal/infrastructure/logging"

	"github.com/hasankaradmir/karga-sdk/api"

	"github.com/hasankaradmir/karga-agent/internal/adapters/docker"
	"github.com/hasankaradmir/karga-agent/internal/bootstrap"
	"github.com/hasankaradmir/karga-agent/internal/infrastructure/config"
)

func main() {
	switch err := run(os.Args[1:], os.Stdout, os.Stderr); {
	case errors.Is(err, flag.ErrHelp):
	case errors.As(err, new(usageError)):
		fmt.Fprintln(os.Stderr, "karga-agent:", err)
		os.Exit(2)
	case err != nil:
		fmt.Fprintln(os.Stderr, "karga-agent:", err)
		os.Exit(1)
	}
}

// usageError is a flag the flag package refused (exit 2, as with flag.ExitOnError).
type usageError struct{ error }

func (e usageError) Unwrap() error { return e.error }

// run is karga-agent with its arguments: it serves until a signal stops it.
func run(args []string, _, stderr io.Writer) error {
	opts, err := parseFlags(args, stderr)
	if err != nil {
		return err
	}
	cfg, err := config.Resolve(opts.home, os.Getenv)
	if err != nil {
		return err
	}
	if err := validateSubnets(opts.edge, opts.pool); err != nil {
		return err
	}
	redactor := logging.NewRedactor()
	log, err := newLogger(stderr, opts.logFormat, opts.logLevel, redactor)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go exitOnSecondSignal(ctx, log)

	rt, err := docker.New(ctx)
	if err != nil {
		return err
	}
	rt.WithHome(cfg.Home) // its objects are told from another KARGA_HOME's on the same Docker
	defer func() { _ = rt.Close() }()
	return serve(ctx, bootstrap.Config{Home: cfg.Home, Socket: opts.socket, Log: log, Redactor: redactor, AllowedCaps: allowedCaps(opts.allowCaps, log),
		ReconcileInterval: opts.interval, EdgeSubnet: opts.edge, ReleaseSubnets: opts.pool}, rt, opts.grace)
}

// options are karga-agent's flags.
type options struct {
	home, socket, allowCaps, edge, pool, logFormat, logLevel string
	interval, grace                                          time.Duration
}

// parseFlags parses args; a flag the flag package refuses, or a negative duration, is a usageError.
func parseFlags(args []string, stderr io.Writer) (options, error) {
	var o options
	fs := flag.NewFlagSet("karga-agent", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&o.home, "home", "", "state directory (default $KARGA_HOME, $XDG_DATA_HOME/karga or ~/.local/share/karga)")
	fs.StringVar(&o.socket, "socket", envOr("KARGA_SOCKET", api.DefaultSocket), "unix socket the CLI connects to")
	fs.DurationVar(&o.interval, "reconcile-interval", bootstrap.DefaultReconcileInterval, "time between reconciliations of every release (0: only on container events)")
	fs.StringVar(&o.allowCaps, "allow-capabilities", "", "comma-separated Linux capabilities packages may add beyond Docker's default set, e.g. NET_ADMIN (ALL: any; each one gives containers power over the host)")
	fs.DurationVar(&o.grace, "shutdown-grace", 5*time.Minute, "how long running operations may take to finish when the server stops (keep the systemd unit's TimeoutStopSec above it)")
	fs.StringVar(&o.edge, "edge-subnet", envOr("KARGA_EDGE_SUBNET", addressing.DefaultEdgeSubnet), "address range of the network the gateway reaches release proxies on (IPv4, /16 to /28; it cannot change once proxies use it)")
	fs.StringVar(&o.pool, "release-subnets", envOr("KARGA_RELEASE_SUBNETS", addressing.DefaultReleaseSubnets), "address range release networks get a /24 of (IPv4, /8 to /24; packages see it as .Host.ReleaseSubnets; networks made before keep theirs)")
	fs.StringVar(&o.logFormat, "log-format", "text", "log format: text or json")
	fs.StringVar(&o.logLevel, "log-level", "info", "lowest level logged: debug, info, warn or error")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return o, err
		}
		return o, usageError{err}
	}
	if o.interval < 0 {
		return o, usageError{fmt.Errorf("--reconcile-interval %s: must not be negative (0: only on container events)", o.interval)}
	}
	if o.grace < 0 {
		return o, usageError{fmt.Errorf("--shutdown-grace %s: must not be negative", o.grace)}
	}
	return o, nil
}

// validateSubnets checks the edge subnet, then the release subnets apart from it.
func validateSubnets(edge, pool string) error {
	if err := addressing.ValidateEdgeSubnet(edge); err != nil {
		return err
	}
	return addressing.ValidateReleaseSubnets(pool, edge)
}

// newLogger logs to w in format, from level on, through redactor.
func newLogger(w io.Writer, format, level string, redactor *logging.Redactor) (*slog.Logger, error) {
	var l slog.Level
	if err := l.UnmarshalText([]byte(level)); err != nil {
		return nil, fmt.Errorf("--log-level: %w", err)
	}
	return logging.New(w, format, l, redactor)
}

// exitOnSecondSignal exits once a signal comes after ctx ended: a second signal does not wait for
// running operations; they resume at the next start.
func exitOnSecondSignal(ctx context.Context, log *slog.Logger) {
	<-ctx.Done()
	again := make(chan os.Signal, 1)
	signal.Notify(again, os.Interrupt, syscall.SIGTERM)
	<-again
	log.Warn("second signal: exiting without waiting for running operations")
	os.Exit(1)
}

// allowedCaps are the capabilities of --allow-capabilities; ALL is warned about.
func allowedCaps(flagValue string, log *slog.Logger) []string {
	caps := splitList(flagValue)
	if slices.ContainsFunc(caps, func(c string) bool { return strings.EqualFold(c, "ALL") }) {
		log.Warn("--allow-capabilities ALL: packages may give their containers any capability, power over the host included")
	}
	return caps
}

// serve runs the server of cfg on rt until ctx ends, giving running operations grace to finish.
func serve(ctx context.Context, cfg bootstrap.Config, rt *docker.Runtime, grace time.Duration) error {
	srv, err := bootstrap.New(ctx, cfg, rt)
	if err != nil {
		return err
	}
	defer func() { _ = srv.Close() }()
	l, err := srv.Listen()
	if err != nil {
		return err
	}
	return srv.Serve(ctx, l, grace)
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// splitList splits a comma-separated flag value, dropping empty items.
func splitList(s string) []string {
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}
