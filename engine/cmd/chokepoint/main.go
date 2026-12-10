// Command chokepoint runs the proxy data plane and its admin API.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel"

	"github.com/ayberkaarda/chokepoint/engine/internal/admin"
	"github.com/ayberkaarda/chokepoint/engine/internal/capture"
	"github.com/ayberkaarda/chokepoint/engine/internal/config"
	"github.com/ayberkaarda/chokepoint/engine/internal/envflag"
	"github.com/ayberkaarda/chokepoint/engine/internal/limiter"
	"github.com/ayberkaarda/chokepoint/engine/internal/loadgen"
	"github.com/ayberkaarda/chokepoint/engine/internal/policy"
	"github.com/ayberkaarda/chokepoint/engine/internal/proxy"
	"github.com/ayberkaarda/chokepoint/engine/internal/rules"
	"github.com/ayberkaarda/chokepoint/engine/internal/server"
	"github.com/ayberkaarda/chokepoint/engine/internal/stats"
	"github.com/ayberkaarda/chokepoint/engine/internal/telemetry"
)

const serviceName = "chokepoint"

// defaultAdminListen keeps the admin API on loopback unless the operator
// chooses another address (Compose sets ":8081" and publishes it on loopback).
const defaultAdminListen = "127.0.0.1:8081"

func main() {
	healthcheck := flag.String("healthcheck", "", "GET this URL, exit 0 on 2xx and 1 otherwise, then quit")
	listen := flag.String("listen", envflag.String("CHOKEPOINT_LISTEN", ":8080"), "data plane address")
	adminListen := flag.String("admin-listen", envflag.String("CHOKEPOINT_ADMIN_LISTEN", defaultAdminListen), "admin API address; an address other machines can reach needs CHOKEPOINT_ADMIN_TOKEN or -admin-insecure")
	adminInsecure := flag.Bool("admin-insecure", envflag.Bool("CHOKEPOINT_ADMIN_INSECURE", false), "allow an admin API without CHOKEPOINT_ADMIN_TOKEN on an address other machines can reach (anyone who reaches it can change the rules)")
	rulesPath := flag.String("config", envflag.String("CHOKEPOINT_CONFIG", "/etc/chokepoint/rules.yaml"), "rules file (YAML or JSON)")
	fallback := flag.String("fallback-upstream", envflag.String("CHOKEPOINT_FALLBACK_UPSTREAM", ""), "upstream URL for requests no route matches")
	grace := flag.Duration("shutdown-grace", envflag.Duration("CHOKEPOINT_SHUTDOWN_GRACE", 15*time.Second), "graceful shutdown timeout")
	upstreamTimeout := flag.Duration("upstream-timeout", envflag.Duration("CHOKEPOINT_UPSTREAM_TIMEOUT", proxy.DefaultUpstreamTimeout), "default upstream inactivity limit before response headers, restarted by request body progress (routes may override; negative disables, the transport's 5m header ceiling still applies)")
	bodyTimeout := flag.Duration("body-timeout", envflag.Duration("CHOKEPOINT_BODY_TIMEOUT", proxy.DefaultBodyTimeout), "default idle timeout between reads of a request body (routes may override; negative disables)")
	redisAddr := flag.String("redis-addr", envflag.String("REDIS_ADDR", ""), "Redis address (host:port) for shared sliding_window limits; empty enforces them per replica")
	redisTimeout := flag.Duration("redis-timeout", envflag.Duration("CHOKEPOINT_REDIS_TIMEOUT", limiter.DefaultBackendTimeout), "timeout of one rate limit check against Redis; on failure the replica-local fallback limiter decides")
	redisPool := flag.Int("redis-pool-size", envflag.Int("CHOKEPOINT_REDIS_POOL_SIZE", 0), "Redis connection pool size (0: 64 or 10 per CPU, whichever is larger)")
	redisTLS := flag.Bool("redis-tls", envflag.Bool("REDIS_TLS", false), "connect to Redis over TLS")
	history := flag.Int("rules-history", envflag.Int("CHOKEPOINT_RULES_HISTORY", rules.DefaultHistory), "rule versions kept in memory for GET /rules/versions and rollback")
	wsClients := flag.Int("admin-ws-max-clients", envflag.Int("CHOKEPOINT_ADMIN_WS_MAX_CLIENTS", admin.DefaultMaxClients), "concurrent WebSocket clients on the admin API")
	hosts := flag.String("admin-hosts", envflag.String("CHOKEPOINT_ADMIN_HOSTS", strings.Join(admin.DefaultHosts, ",")), "comma-separated Host names (patterns such as *.example.com) the admin API answers to; others get 403 (defeats DNS rebinding)")
	captureOn := flag.Bool("capture", envflag.Bool("CHOKEPOINT_CAPTURE", false), "record proxied requests and responses for the capture explorer and replay (headers on the redact list are masked)")
	captureCap := flag.Int("capture-capacity", envflag.Int("CHOKEPOINT_CAPTURE_CAPACITY", defaultCaptureCapacity), "captured exchanges kept; the oldest are dropped first")
	captureBody := flag.Int("capture-body-limit", envflag.Int("CHOKEPOINT_CAPTURE_BODY_LIMIT", defaultCaptureBodyLimit), "bytes of each request and response body kept per exchange; the rest is counted, not stored")
	captureDB := flag.String("capture-sqlite", envflag.String("CHOKEPOINT_CAPTURE_SQLITE", ""), "SQLite file that persists captured exchanges across restarts; empty keeps them in memory only")
	captureRedact := flag.String("capture-redact", envflag.String("CHOKEPOINT_CAPTURE_REDACT", ""), "comma-separated header names whose values are masked in captures; empty uses the built-in list")
	captureRedactQuery := flag.String("capture-redact-query", envflag.String("CHOKEPOINT_CAPTURE_REDACT_QUERY", ""), "comma-separated query parameter names whose values are masked in captures; empty uses the built-in list")
	captureHeaders := flag.Int("capture-header-limit", envflag.Int("CHOKEPOINT_CAPTURE_HEADER_LIMIT", capture.DefaultHeaderLimit), "bytes of path, query and headers (both directions) kept per exchange; what does not fit is left out and flagged")
	origins := flag.String("admin-origins", envflag.String("CHOKEPOINT_ADMIN_ORIGINS", ""), "comma-separated extra browser origin hosts (patterns such as *.example.com) allowed to call state-changing admin endpoints and /ws")
	loadgenMode := flag.String("loadgen", envflag.String("CHOKEPOINT_LOADGEN", "auto"), "load generator behind /loadgen on the admin API: true, false, or auto (on only when CHOKEPOINT_ADMIN_TOKEN is set)")
	loadgenTargets := flag.String("loadgen-targets", envflag.String("CHOKEPOINT_LOADGEN_TARGETS", ""), "comma-separated base URLs load runs may target besides this proxy's own data plane (empty: this proxy only)")
	loadgenRPS := flag.Float64("loadgen-max-rps", envflag.Float("CHOKEPOINT_LOADGEN_MAX_RPS", loadgen.DefaultMaxRPS), "highest request rate a load run may ask for")
	loadgenConc := flag.Int("loadgen-max-concurrency", envflag.Int("CHOKEPOINT_LOADGEN_MAX_CONCURRENCY", loadgen.DefaultMaxConcurrency), "most workers or requests in flight a load run may use")
	loadgenDur := flag.Duration("loadgen-max-duration", envflag.Duration("CHOKEPOINT_LOADGEN_MAX_DURATION", loadgen.DefaultMaxDuration), "longest a load run may last")
	loadgenRuns := flag.Int("loadgen-max-runs", envflag.Int("CHOKEPOINT_LOADGEN_MAX_RUNS", loadgen.DefaultMaxRuns), "load runs allowed at the same time")
	loadgenHistory := flag.Int("loadgen-history", envflag.Int("CHOKEPOINT_LOADGEN_HISTORY", loadgen.DefaultHistory), "finished load run reports kept in memory")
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
	rc := redisConfig{
		addr: *redisAddr, timeout: *redisTimeout, poolSize: *redisPool, tls: *redisTLS,
		// Credentials come from the environment only, never from flags, so
		// they do not show up in process listings.
		username: os.Getenv("REDIS_USERNAME"), password: os.Getenv("REDIS_PASSWORD"),
	}
	ac := adminConfig{
		listen: *adminListen, insecure: *adminInsecure, history: *history, wsClients: *wsClients, origins: splitList(*origins), hosts: splitList(*hosts),
		// The token comes from the environment only, never from a flag.
		token: os.Getenv("CHOKEPOINT_ADMIN_TOKEN"),
		loadgen: loadgenConfig{
			mode: *loadgenMode, targets: splitList(*loadgenTargets),
			limits: loadgen.Limits{
				MaxRPS: *loadgenRPS, MaxConcurrency: *loadgenConc, MaxDuration: *loadgenDur,
				MaxRuns: *loadgenRuns, History: *loadgenHistory,
			},
		},
	}
	cc := captureConfig{
		enabled: *captureOn, capacity: *captureCap, bodyLimit: *captureBody,
		sqlite: *captureDB, redact: splitList(*captureRedact), redactQuery: splitList(*captureRedactQuery),
		headerLimit: *captureHeaders,
	}
	if err := run(log, *listen, *rulesPath, *fallback, *grace, opts, rc, ac, cc); err != nil {
		log.Error("exit", "err", err)
		os.Exit(1)
	}
}

// Capture defaults: enough for an interactive session without holding much
// memory: at most capacity × (2 × body limit + header limit) of entry data,
// about 144 MiB with these values.
const (
	defaultCaptureCapacity  = 1000
	defaultCaptureBodyLimit = 64 << 10
)

type captureConfig struct {
	enabled     bool
	capacity    int
	bodyLimit   int
	sqlite      string
	redact      []string
	redactQuery []string
	headerLimit int
}

// newCaptureStore opens the capture store, or returns nil when capture is off.
func newCaptureStore(log *slog.Logger, cc captureConfig) (*capture.Store, error) {
	if !cc.enabled {
		return nil, nil
	}
	if cc.capacity < 1 || cc.bodyLimit < 0 || cc.headerLimit < capture.MinHeaderLimit {
		return nil, fmt.Errorf("capture: capacity must be at least 1, the body limit at least 0 and the header limit at least %d, got %d, %d and %d",
			capture.MinHeaderLimit, cc.capacity, cc.bodyLimit, cc.headerLimit)
	}
	opts := []capture.Option{
		capture.WithCapacity(cc.capacity), capture.WithBodyLimit(cc.bodyLimit), capture.WithHeaderLimit(cc.headerLimit),
	}
	if len(cc.redact) > 0 {
		opts = append(opts, capture.WithRedact(cc.redact...))
	}
	if len(cc.redactQuery) > 0 {
		opts = append(opts, capture.WithRedactQuery(cc.redactQuery...))
	}
	if cc.sqlite != "" {
		opts = append(opts, capture.WithSQLite(cc.sqlite, capture.WithLogger(log)))
	}
	// Open reports a SQLite file that cannot be opened or read: start-up
	// fails rather than run without the persistence that was asked for.
	st, err := capture.Open(opts...)
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("capture sqlite %s: %w", cc.sqlite, err)
	}
	log.Info("capture enabled", "capacity", cc.capacity, "body_limit", cc.bodyLimit, "header_limit", cc.headerLimit,
		"max_memory_mib", cc.capacity*(2*cc.bodyLimit+cc.headerLimit)>>20, "sqlite", cc.sqlite != "")
	return st, nil
}

type adminConfig struct {
	listen    string
	insecure  bool // an open admin API on a non-loopback address was asked for
	token     string
	history   int
	wsClients int
	origins   []string
	hosts     []string
	loadgen   loadgenConfig
}

type loadgenConfig struct {
	mode    string // true, false or auto
	targets []string
	limits  loadgen.Limits
	tracing bool // trace runs and a sample of their requests
}

// newLoadgen returns the load generator, or nil when it is off. "auto" turns
// it on only when the admin API has a token: an open admin API with a load
// generator would let anyone who reaches it drive load through the proxy, so
// that needs an explicit CHOKEPOINT_LOADGEN=true. Runs without a target
// connect to the data-plane listener of this process.
func newLoadgen(log *slog.Logger, listen, token string, lc loadgenConfig) (*loadgen.Manager, error) {
	var on bool
	switch strings.ToLower(strings.TrimSpace(lc.mode)) {
	case "", "auto":
		on = token != ""
		if !on {
			log.Info("load generator off: CHOKEPOINT_ADMIN_TOKEN is not set (set CHOKEPOINT_LOADGEN=true to enable it anyway)")
		}
	default:
		v, err := strconv.ParseBool(lc.mode)
		if err != nil {
			return nil, fmt.Errorf("loadgen: CHOKEPOINT_LOADGEN must be true, false or auto, got %q", lc.mode)
		}
		on = v
		if on && token == "" {
			log.Warn("load generator enabled without CHOKEPOINT_ADMIN_TOKEN: anyone who can reach the admin address can drive load through the proxy", "max_rps", lc.limits.MaxRPS)
		}
	}
	if !on {
		return nil, nil
	}
	if lc.limits.MaxRPS <= 0 || lc.limits.MaxConcurrency <= 0 || lc.limits.MaxDuration <= 0 || lc.limits.MaxRuns <= 0 || lc.limits.History <= 0 {
		return nil, errors.New("loadgen: the maximum rate, concurrency, duration and runs and the history must be positive")
	}
	self, err := loadgen.SelfAddr(listen)
	if err != nil {
		return nil, fmt.Errorf("loadgen: data plane address %q: %w", listen, err)
	}
	lo := loadgen.Options{Self: self, Targets: lc.targets, Limits: lc.limits}
	if lc.tracing {
		lo.Tracer = otel.GetTracerProvider()
	}
	m, err := loadgen.NewManager(lo)
	if err != nil {
		return nil, err
	}
	lim := m.Limits()
	log.Info("load generator enabled", "self", self, "extra_targets", len(lc.targets),
		"max_rps", lim.MaxRPS, "max_concurrency", lim.MaxConcurrency, "max_duration", lim.MaxDuration, "max_runs", lim.MaxRuns)
	return m, nil
}

func splitList(s string) []string {
	var out []string
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

type redisConfig struct {
	addr               string
	timeout            time.Duration
	poolSize           int
	tls                bool
	username, password string
}

// newRedis builds the client for shared rate limits. It fails fast: a slow,
// busy or absent Redis must not hold requests up; the limiter then decides
// locally (see limiter.SlidingWindowCounter).
func newRedis(rc redisConfig) *redis.Client {
	pool := rc.poolSize
	if pool <= 0 {
		pool = max(64, 10*runtime.GOMAXPROCS(0))
	}
	opts := &redis.Options{
		Addr:         rc.addr,
		Username:     rc.username,
		Password:     rc.password,
		DialTimeout:  250 * time.Millisecond,
		ReadTimeout:  rc.timeout,
		WriteTimeout: rc.timeout,
		PoolSize:     pool,
		// Half the call timeout: a saturated pool then surfaces as
		// redis.ErrPoolTimeout well before the call deadline, which the limiter
		// treats as "this replica is busy" (no back-off), not "Redis is down".
		PoolTimeout:           max(rc.timeout/2, time.Millisecond),
		MaxRetries:            -1,
		ContextTimeoutEnabled: true,
		DisableIdentity:       true,
	}
	if rc.tls {
		host, _, err := net.SplitHostPort(rc.addr)
		if err != nil {
			host = rc.addr
		}
		opts.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host}
	}
	return redis.NewClient(opts)
}

func run(log *slog.Logger, listen, rulesPath, fallback string, grace time.Duration, opts proxy.Options, rc redisConfig, ac adminConfig, cc captureConfig) error {
	if err := checkAdminExposure(log, ac.listen, ac.token, ac.insecure); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Registered before anything else so that an early SIGHUP is queued for
	// the reload loop instead of killing the process.
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)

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
		if fallbackURL, err = parseFallback(fallback); err != nil {
			return err
		}
	}

	metrics, err := telemetry.NewRequestMetrics(nil)
	if err != nil {
		return fmt.Errorf("metrics: %w", err)
	}
	policyMetrics, err := telemetry.NewPolicyMetrics(nil)
	if err != nil {
		return fmt.Errorf("metrics: %w", err)
	}
	resMetrics, err := telemetry.NewResilienceMetrics(nil)
	if err != nil {
		return fmt.Errorf("metrics: %w", err)
	}
	popts := policy.Options{Metrics: policyMetrics, Log: log, RedisTimeout: rc.timeout}
	if rc.addr != "" {
		rdb := newRedis(rc)
		defer func() { _ = rdb.Close() }()
		popts.Redis = rdb
		log.Info("rate limit backend", "redis", rc.addr, "timeout", rc.timeout, "tls", rc.tls, "auth", rc.password != "")
	}
	pol := policy.New(popts)
	stages := pol.Stages()
	st := stats.New()
	opts.Stages.Limiter, opts.Stages.Breaker, opts.Stages.Faults, opts.Policies = stages.Limiter, stages.Breaker, stages.Faults, pol
	captures, err := newCaptureStore(log, cc)
	if err != nil {
		return err
	}
	if captures != nil {
		defer func() { _ = captures.Close() }()
		opts.Stages.Capture = proxy.Capture(captures, cc.bodyLimit)
	}
	opts.Fallback, opts.Metrics, opts.Log, opts.Tracing, opts.Stats = fallbackURL, metrics, log, enabled, st
	opts.Resilience = resMetrics
	p := proxy.New(nil, opts)
	defer p.CloseIdleConnections()

	store, err := rules.New(p, cfg, rules.SourceFile, rules.Options{
		History: ac.history,
		// Forget per-route state of routes that are gone: stats rings and
		// cached metric attributes.
		OnApply: func(cur *config.Config) {
			live := rules.RouteNames(cur, proxy.UnmatchedRoute)
			keep := func(route string) bool { return live[route] }
			for _, route := range st.Routes() {
				if !keep(route) {
					st.Forget(route)
				}
			}
			metrics.Prune(keep)
			policyMetrics.Prune(keep)
			resMetrics.Prune(keep)
		},
	})
	if err != nil {
		return fmt.Errorf("rules %s: %w", rulesPath, err)
	}
	go reloadOnSignal(ctx, log, store, rulesPath, hup)

	if ac.token == "" {
		log.Warn("CHOKEPOINT_ADMIN_TOKEN is not set: the admin API is open to anyone who can reach the admin address", "addr", ac.listen, "hosts", ac.hosts)
	}
	ac.loadgen.tracing = enabled
	lg, err := newLoadgen(log, listen, ac.token, ac.loadgen)
	if err != nil {
		return err
	}
	if lg != nil {
		// Stop load runs as soon as shutdown begins, so the data plane is not
		// kept busy by this process's own traffic while it drains.
		stopRuns := func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), grace)
			defer cancel()
			if err := lg.Close(closeCtx); err != nil {
				log.Warn("load generator shutdown", "err", err)
			}
		}
		defer stopRuns()
		go func() {
			<-ctx.Done()
			stopRuns()
		}()
	}
	api := admin.New(store, st, admin.Options{
		Token: ac.token, Hosts: ac.hosts, MaxClients: ac.wsClients, OriginPatterns: ac.origins,
		Unmatched: proxy.UnmatchedRoute, Log: log,
		Captures: captures, Replay: p.Handler(), ReplayBodyLimit: cc.bodyLimit,
		Loadgen: lg, Breakers: pol.BreakerState,
	})
	return server.Run(ctx, log, grace,
		server.New(listen, p.Handler()),
		server.New(ac.listen, api),
	)
}

// parseFallback checks the fallback upstream like an upstream URL in the
// rules: an absolute http(s) URL without user information (which the proxy
// would not send). The error does not quote a URL that carries credentials.
func parseFallback(raw string) (*url.URL, error) {
	if err := config.CheckUpstreamURL(raw); err != nil {
		return nil, fmt.Errorf("fallback upstream: %w", err)
	}
	return url.Parse(raw)
}

// checkAdminExposure refuses an admin API without a token on an address other
// machines can reach: anyone reaching it could rewrite the rules and send every
// client's traffic elsewhere (the Host allowlist reads a header the peer
// writes). Loopback addresses ("127.0.0.0/8", "::1", "localhost") need no
// token. insecure accepts the open API anyway, with a warning; Compose sets it
// because it publishes the port on loopback only.
func checkAdminExposure(log *slog.Logger, addr, token string, insecure bool) error {
	if token != "" || loopbackAddr(addr) {
		return nil
	}
	if insecure {
		log.Warn("INSECURE: the admin API has no CHOKEPOINT_ADMIN_TOKEN and listens on an address other machines may reach; anyone who reaches it can change the rules (CHOKEPOINT_ADMIN_INSECURE is set)", "addr", addr)
		return nil
	}
	return fmt.Errorf("admin API on %q has no CHOKEPOINT_ADMIN_TOKEN and is not bound to loopback: set CHOKEPOINT_ADMIN_TOKEN, listen on 127.0.0.1 (CHOKEPOINT_ADMIN_LISTEN=%s), or set CHOKEPOINT_ADMIN_INSECURE=true to run it open", addr, defaultAdminListen)
}

// loopbackAddr reports whether a listen address binds to loopback only.
func loopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// reloadOnSignal re-reads the rules file on SIGHUP and applies it as a new
// version (no base-version check: the operator asked for it). An invalid
// file is logged and the rules in force stay.
func reloadOnSignal(ctx context.Context, log *slog.Logger, store *rules.Store, path string, hup <-chan os.Signal) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-hup:
		}
		cfg, err := config.Load(path)
		if err == nil {
			var v *rules.Version
			if v, err = store.Apply(cfg, rules.Any, rules.SourceSignal, "reloaded from "+path); err == nil {
				log.Info("rules reloaded", "path", path, "version", v.Number, "routes", len(v.Rules.Routes))
				continue
			}
		}
		log.Error("rules reload failed, keeping the rules in force", "path", path, "err", err)
	}
}

func logLevel() slog.Level {
	var l slog.Level
	if err := l.UnmarshalText([]byte(envflag.String("LOG_LEVEL", "info"))); err != nil {
		return slog.LevelInfo
	}
	return l
}
