// Command chokepoint runs the proxy data plane and its admin API.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ayberkaarda/chokepoint/engine/internal/admin"
	"github.com/ayberkaarda/chokepoint/engine/internal/config"
	"github.com/ayberkaarda/chokepoint/engine/internal/envflag"
	"github.com/ayberkaarda/chokepoint/engine/internal/proxy"
	"github.com/ayberkaarda/chokepoint/engine/internal/server"
	"github.com/ayberkaarda/chokepoint/engine/internal/telemetry"
)

const serviceName = "chokepoint"

func main() {
	healthcheck := flag.String("healthcheck", "", "GET this URL, exit 0 on 2xx and 1 otherwise, then quit")
	listen := flag.String("listen", envflag.String("CHOKEPOINT_LISTEN", ":8080"), "data plane address")
	adminListen := flag.String("admin-listen", envflag.String("CHOKEPOINT_ADMIN_LISTEN", ":8081"), "admin API address")
	rulesPath := flag.String("config", envflag.String("CHOKEPOINT_CONFIG", "/etc/chokepoint/rules.yaml"), "rules file (YAML or JSON)")
	fallback := flag.String("fallback-upstream", envflag.String("CHOKEPOINT_FALLBACK_UPSTREAM", ""), "upstream URL for requests no route matches")
	grace := flag.Duration("shutdown-grace", envflag.Duration("CHOKEPOINT_SHUTDOWN_GRACE", 15*time.Second), "graceful shutdown timeout")
	upstreamTimeout := flag.Duration("upstream-timeout", envflag.Duration("CHOKEPOINT_UPSTREAM_TIMEOUT", proxy.DefaultUpstreamTimeout), "default upstream inactivity limit before response headers, restarted by request body progress (routes may override; negative disables, the transport's 5m header ceiling still applies)")
	bodyTimeout := flag.Duration("body-timeout", envflag.Duration("CHOKEPOINT_BODY_TIMEOUT", proxy.DefaultBodyTimeout), "default idle timeout between reads of a request body (routes may override; negative disables)")
	flag.Parse()

	if *healthcheck != "" {
		if err := server.Healthcheck(context.Background(), *healthcheck); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	log := telemetry.NewLogger(os.Stdout, logLevel(), serviceName)
	opts := proxy.Options{UpstreamTimeout: *upstreamTimeout, BodyTimeout: *bodyTimeout}
	if err := run(log, *listen, *adminListen, *rulesPath, *fallback, *grace, opts); err != nil {
		log.Error("exit", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger, listen, adminListen, rulesPath, fallback string, grace time.Duration, opts proxy.Options) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	shutdownTelemetry, enabled, err := telemetry.Setup(ctx, serviceName)
	if err != nil {
		return err
	}
	defer func() {
		flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdownTelemetry(flushCtx); err != nil {
			log.Warn("telemetry shutdown", "err", err)
		}
	}()
	log.Info("telemetry", "otlp_enabled", enabled)

	cfg, err := config.Load(rulesPath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		log.Warn("rules file not found, starting with no routes", "path", rulesPath)
		cfg = &config.Config{}
	case err != nil:
		return fmt.Errorf("load rules %s: %w", rulesPath, err)
	}
	log.Info("rules loaded", "path", rulesPath, "version", cfg.Version, "routes", len(cfg.Routes))

	var fallbackURL *url.URL
	if fallback != "" {
		if fallbackURL, err = url.Parse(fallback); err != nil {
			return fmt.Errorf("fallback upstream: %w", err)
		}
		if (fallbackURL.Scheme != "http" && fallbackURL.Scheme != "https") || fallbackURL.Host == "" {
			return fmt.Errorf("fallback upstream: want an absolute http(s) URL, got %q", fallback)
		}
	}

	metrics, err := telemetry.NewRequestMetrics(nil)
	if err != nil {
		return fmt.Errorf("metrics: %w", err)
	}
	opts.Fallback, opts.Metrics, opts.Log, opts.Tracing = fallbackURL, metrics, log, enabled
	p := proxy.New(cfg, opts)
	defer p.CloseIdleConnections()

	return server.Run(ctx, log, grace,
		server.New(listen, p.Handler()),
		server.New(adminListen, admin.Handler(p.Config)),
	)
}

func logLevel() slog.Level {
	var l slog.Level
	if err := l.UnmarshalText([]byte(envflag.String("LOG_LEVEL", "info"))); err != nil {
		return slog.LevelInfo
	}
	return l
}
