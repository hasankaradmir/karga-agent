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
func run(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("karga-agent", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := fs.String("home", "", "state directory (default $KARGA_HOME, $XDG_DATA_HOME/karga or ~/.local/share/karga)")
	socket := fs.String("socket", envOr("KARGA_SOCKET", api.DefaultSocket), "unix socket the CLI connects to")
	interval := fs.Duration("reconcile-interval", bootstrap.DefaultReconcileInterval, "time between reconciliations of every release (0: only on container events)")
	allowCaps := fs.String("allow-capabilities", "", "comma-separated Linux capabilities packages may add beyond Docker's default set, e.g. NET_ADMIN (ALL: any; each one gives containers power over the host)")
	grace := fs.Duration("shutdown-grace", 5*time.Minute, "how long running operations may take to finish when the server stops (keep the systemd unit's TimeoutStopSec above it)")
	edge := fs.String("edge-subnet", envOr("KARGA_EDGE_SUBNET", addressing.DefaultEdgeSubnet), "address range of the network the gateway reaches release proxies on (IPv4, /16 to /28; it cannot change once proxies use it)")
	pool := fs.String("release-subnets", envOr("KARGA_RELEASE_SUBNETS", addressing.DefaultReleaseSubnets), "address range release networks get a /24 of (IPv4, /8 to /24; packages see it as .Host.ReleaseSubnets; networks made before keep theirs)")
	logFormat := fs.String("log-format", "text", "log format: text or json")
	logLevel := fs.String("log-level", "info", "lowest level logged: debug, info, warn or error")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return usageError{err}
	}
	if *interval < 0 {
		return usageError{fmt.Errorf("--reconcile-interval %s: must not be negative (0: only on container events)", *interval)}
	}
	if *grace < 0 {
		return usageError{fmt.Errorf("--shutdown-grace %s: must not be negative", *grace)}
	}
	cfg, err := config.Resolve(*home, os.Getenv)
	if err != nil {
		return err
	}
	if err := addressing.ValidateEdgeSubnet(*edge); err != nil {
		return err
	}
	if err := addressing.ValidateReleaseSubnets(*pool, *edge); err != nil {
		return err
	}
	redactor := logging.NewRedactor()
	var level slog.Level
	if err := level.UnmarshalText([]byte(*logLevel)); err != nil {
		return fmt.Errorf("--log-level: %w", err)
	}
	log, err := logging.New(stderr, *logFormat, level, redactor)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		// A second signal does not wait for running operations: they resume at the next start.
		again := make(chan os.Signal, 1)
		signal.Notify(again, os.Interrupt, syscall.SIGTERM)
		<-again
		log.Warn("second signal: exiting without waiting for running operations")
		os.Exit(1)
	}()

	rt, err := docker.New(ctx)
	if err != nil {
		return err
	}
	rt.WithHome(cfg.Home) // its objects are told from another KARGA_HOME's on the same Docker
	defer func() { _ = rt.Close() }()
	caps := splitList(*allowCaps)
	if slices.ContainsFunc(caps, func(c string) bool { return strings.EqualFold(c, "ALL") }) {
		log.Warn("--allow-capabilities ALL: packages may give their containers any capability, power over the host included")
	}
	srv, err := bootstrap.New(ctx, bootstrap.Config{Home: cfg.Home, Socket: *socket, Log: log, Redactor: redactor, AllowedCaps: caps, ReconcileInterval: *interval, EdgeSubnet: *edge, ReleaseSubnets: *pool}, rt)
	if err != nil {
		return err
	}
	defer func() { _ = srv.Close() }()
	l, err := srv.Listen()
	if err != nil {
		return err
	}
	return srv.Serve(ctx, l, *grace)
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
