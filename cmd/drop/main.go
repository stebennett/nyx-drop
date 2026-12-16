// Command drop is the nyx-drop process entrypoint: parses configuration,
// wires the server, and serves until SIGINT/SIGTERM triggers a graceful
// shutdown.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"nyx-drop/internal/clock"
	"nyx-drop/internal/config"
	"nyx-drop/internal/lock"
	"nyx-drop/internal/metrics"
	"nyx-drop/internal/reaper"
	"nyx-drop/internal/server"
	"nyx-drop/internal/store"
	"nyx-drop/internal/update"
)

// idleTimeout bounds how long a keep-alive connection may sit idle
// between requests before the server closes it. Without this, idle
// connections are never reaped (IdleTimeout falls back to ReadTimeout,
// not ReadHeaderTimeout, and both were previously zero/unlimited) — a
// connection-hold resource-exhaustion vector. WriteTimeout is
// deliberately left unset: CARD-003/004 add real site/upload responses
// bounded by MAX_SITE_SIZE/MAX_UPLOAD_SIZE, and a fixed WriteTimeout set
// now could truncate those later without knowing their size/bandwidth
// envelope.
const idleTimeout = 120 * time.Second

// newHTTPServer builds the http.Server with its timeout policy, split
// out so the policy is unit-testable without binding a real listener.
func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       idleTimeout,
	}
}

func main() {
	if err := run(os.Getenv); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// run builds and serves the process. It is separated from main so tests
// can drive it with a fake getenv rather than mutating the real process
// environment; config.Load and server.New already cover the fail-fast and
// routing behavior this wires together, so run's own responsibility is
// startup wiring and graceful shutdown.
func run(getenv func(string) string) error {
	cfg, err := config.Load(getenv)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	releaseVolume, err := reaper.AcquireVolume(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("volume ownership: %w", err)
	}
	defer releaseVolume()
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	defer st.Close()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))
	clk := clock.Real{}
	reg := prometheus.NewRegistry()
	m := metrics.New(reg)
	locks := &lock.Sites{}
	updates, err := update.New(st, cfg.DataDir)
	if err != nil {
		return fmt.Errorf("update storage: %w", err)
	}
	updates.Logger = logger
	reap := reaper.New(reaper.Deps{Store: st, DataDir: cfg.DataDir, Clock: clk, Locks: locks, Metrics: m, Logger: logger,
		RecoverUpdates: updates.Recover, SettleUpdate: updates.Settle})
	// Recovery, generic reconciliation, and expiry all precede readiness.
	if err := reap.Startup(context.Background()); err != nil {
		return fmt.Errorf("startup reconciliation: %w", err)
	}

	handler, err := server.New(server.Deps{
		Config:   cfg,
		Clock:    clk,
		Logger:   logger,
		Metrics:  m,
		Registry: reg,
		Health:   store.Readiness(st, cfg.DataDir),
		Store:    st,
		Updates:  updates,
		Locks:    locks,
	})
	if err != nil {
		return fmt.Errorf("server: %w", err)
	}

	// Shutdown can time out while handlers are still using the PVC. Keep the
	// exclusive volume lock until every request has stopped, even on that path.
	var active sync.WaitGroup
	var gate sync.Mutex
	closing := false
	guarded := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gate.Lock()
		if closing {
			gate.Unlock()
			http.Error(w, "shutting down", http.StatusServiceUnavailable)
			return
		}
		active.Add(1)
		gate.Unlock()
		defer active.Done()
		handler.ServeHTTP(w, r)
	})
	httpServer := newHTTPServer(cfg.Addr(), guarded)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	goDone := make(chan struct{})
	go func() {
		defer close(goDone)
		reap.Run(ctx, time.Minute)
	}()
	// Quiesce handlers before joining the reaper: a handler may hold a site
	// lock that a sweep is waiting for. Both finish before SQLite is closed.
	defer func() {
		stop()
		gate.Lock()
		closing = true
		gate.Unlock()
		_ = httpServer.Close()
		active.Wait()
		<-goDone
	}()

	serveErr := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", cfg.Addr())
		serveErr <- httpServer.ListenAndServe()
	}()

	select {
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("listen: %w", err)
		}
		return nil
	case <-ctx.Done():
		stop()
		logger.Info("shutting down")

		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shutdown: %w", err)
		}
		return nil
	}
}
