// Command upstream runs one demo upstream service in a chosen mode.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/ayberkaarda/chokepoint/engine/internal/envflag"
	"github.com/ayberkaarda/chokepoint/engine/internal/server"
	"github.com/ayberkaarda/chokepoint/engine/internal/telemetry"
	"github.com/ayberkaarda/chokepoint/engine/internal/upstream"
)

func main() {
	mode := flag.String("mode", envflag.String("UPSTREAM_MODE", upstream.ModeHealthy), "healthy, slow, flaky, degrading or tail")
	def := upstream.DefaultOptions(*mode)
	healthcheck := flag.String("healthcheck", "", "GET this URL, exit 0 on 2xx and 1 otherwise, then quit")
	listen := flag.String("listen", envflag.String("UPSTREAM_LISTEN", ":9001"), "listen address")
	latency := flag.Duration("latency", envflag.Duration("UPSTREAM_LATENCY", 0), "healthy and tail: fixed service time added to every answer")
	errorRate := flag.Float64("error-rate", envflag.Float("UPSTREAM_ERROR_RATE", def.ErrorRate), "flaky: fraction of requests answered with -error-code")
	errorCode := flag.Int("error-code", envflag.Int("UPSTREAM_ERROR_CODE", def.ErrorCode), "flaky: status of a failed request")
	tailRate := flag.Float64("tail-rate", envflag.Float("UPSTREAM_TAIL_RATE", def.TailRate), "tail: fraction of requests that take -tail-latency")
	tailLatency := flag.Duration("tail-latency", envflag.Duration("UPSTREAM_TAIL_LATENCY", def.TailLatency), "tail: latency of the slow fraction")
	slowMedian := flag.Duration("slow-median", envflag.Duration("UPSTREAM_SLOW_MEDIAN", def.SlowMedian), "slow: median latency")
	slowSigma := flag.Float64("slow-sigma", envflag.Float("UPSTREAM_SLOW_SIGMA", def.SlowSigma), "slow: lognormal sigma")
	base := flag.Duration("base-latency", envflag.Duration("UPSTREAM_BASE_LATENCY", def.BaseLatency), "degrading: latency with no concurrency")
	knee := flag.Float64("knee", envflag.Float("UPSTREAM_KNEE", def.Knee), "degrading: in-flight count at which latency doubles")
	maxLatency := flag.Duration("max-latency", envflag.Duration("UPSTREAM_MAX_LATENCY", def.MaxLatency), "cap on sampled latency")
	flag.Parse()

	if *healthcheck != "" {
		if err := server.Healthcheck(context.Background(), *healthcheck); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	opts := upstream.Options{
		Mode: *mode, Latency: *latency, ErrorRate: *errorRate, ErrorCode: *errorCode,
		TailRate: *tailRate, TailLatency: *tailLatency, SlowMedian: *slowMedian, SlowSigma: *slowSigma,
		BaseLatency: *base, Knee: *knee, MaxLatency: *maxLatency,
	}
	name := "upstream-" + *mode
	log := telemetry.NewLogger(os.Stdout, slog.LevelInfo, name)
	if err := run(log, name, *listen, opts); err != nil {
		log.Error("exit", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger, name, listen string, opts upstream.Options) error {
	svc, err := upstream.New(opts)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	shutdownTelemetry, enabled, err := telemetry.Setup(ctx, name)
	if err != nil {
		return err
	}
	defer func() {
		flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = shutdownTelemetry(flushCtx)
	}()
	log.Info("starting", "mode", opts.Mode, "otlp_enabled", enabled)

	return server.Run(ctx, log, 10*time.Second, server.New(listen, otelhttp.NewHandler(svc.Handler(), name)))
}
