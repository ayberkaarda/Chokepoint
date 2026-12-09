// Package server runs HTTP servers with graceful shutdown and provides the
// container healthcheck probe.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"
)

// Listener timeouts. ReadTimeout and WriteTimeout stay zero on purpose: they
// would cut streamed and upgraded exchanges. Request bodies get a per-route
// read deadline from the proxy instead, and response streams end when the
// upstream or the client ends them.
const (
	ReadHeaderTimeout = 10 * time.Second
	IdleTimeout       = 120 * time.Second
	MaxHeaderBytes    = 1 << 20
)

// New returns an http.Server with conservative timeouts.
func New(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: ReadHeaderTimeout,
		IdleTimeout:       IdleTimeout,
		MaxHeaderBytes:    MaxHeaderBytes,
	}
}

// Drainer is implemented by handlers that own connections http.Server.Shutdown
// does not track, such as hijacked upgrade tunnels. Drain waits for them until
// ctx ends and then closes what is left.
type Drainer interface {
	Drain(ctx context.Context) error
}

// Run serves every server until ctx is cancelled or one of them fails, then
// shuts all of them down, giving in-flight requests up to grace to finish.
func Run(ctx context.Context, log *slog.Logger, grace time.Duration, servers ...*http.Server) error {
	listeners := make([]net.Listener, 0, len(servers))
	var lc net.ListenConfig
	for _, srv := range servers {
		ln, err := lc.Listen(ctx, "tcp", srv.Addr)
		if err != nil {
			for _, l := range listeners {
				_ = l.Close()
			}
			return fmt.Errorf("listen %s: %w", srv.Addr, err)
		}
		listeners = append(listeners, ln)
	}
	return Serve(ctx, log, grace, servers, listeners)
}

// Serve is Run with listeners that are already bound (servers[i] uses listeners[i]).
func Serve(ctx context.Context, log *slog.Logger, grace time.Duration, servers []*http.Server, listeners []net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	errc := make(chan error, len(servers))
	var wg sync.WaitGroup
	for i, srv := range servers {
		wg.Add(1)
		go func(srv *http.Server, ln net.Listener) {
			defer wg.Done()
			log.Info("listening", "addr", ln.Addr().String())
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errc <- fmt.Errorf("serve %s: %w", ln.Addr(), err)
				cancel()
			}
		}(srv, listeners[i])
	}

	<-ctx.Done()
	log.Info("shutting down", "grace", grace.String())
	shutdownCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), grace)
	defer stop()
	shutdownErrs := make([]error, len(servers))
	var sd sync.WaitGroup
	for i, srv := range servers {
		sd.Add(1)
		go func(i int, srv *http.Server) {
			defer sd.Done()
			shutdownErrs[i] = shutdown(shutdownCtx, srv)
		}(i, srv)
	}
	sd.Wait()
	wg.Wait()
	close(errc)
	errs := shutdownErrs
	for err := range errc {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// shutdown drains one server within ctx: first in-flight requests, then, when
// the handler is a Drainer, its tunnels. Draining after Shutdown has returned
// means every upgrade that was still in flight has either opened its tunnel
// (and is waited for) or been refused. Whatever is still open when ctx ends is
// closed, so no handler outlives the shutdown.
func shutdown(ctx context.Context, srv *http.Server) error {
	err := srv.Shutdown(ctx)
	if err != nil {
		_ = srv.Close()
		err = fmt.Errorf("shutdown %s: %w", srv.Addr, err)
	}
	if d, ok := srv.Handler.(Drainer); ok {
		if derr := d.Drain(ctx); derr != nil {
			err = errors.Join(err, fmt.Errorf("drain %s: %w", srv.Addr, derr))
		}
	}
	return err
}

// Healthcheck performs a GET on url and fails unless the response is 2xx.
// It backs the -healthcheck flag so images without a shell can be probed.
func Healthcheck(ctx context.Context, url string) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("unhealthy: %s", resp.Status)
	}
	return nil
}
