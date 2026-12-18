// pacwai — Platform Agent Control Workspace AI.
//
// Single binary: REST API + embedded console, migrations at startup.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Qatr-io/pacwai/internal/api"
	"github.com/Qatr-io/pacwai/internal/auth"
	"github.com/Qatr-io/pacwai/internal/config"
	"github.com/Qatr-io/pacwai/internal/console"
	"github.com/Qatr-io/pacwai/internal/db"
	"github.com/Qatr-io/pacwai/internal/domain"
	"github.com/Qatr-io/pacwai/internal/migrate"
	"github.com/Qatr-io/pacwai/internal/org"
	"github.com/Qatr-io/pacwai/internal/runner"
	"github.com/Qatr-io/pacwai/internal/scheduler"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	slog.SetDefault(log)

	if err := run(); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := config.Load()
	if err != nil {
		return err
	}

	pool, err := db.Open(ctx, cfg.DBURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	if err := migrate.Run(ctx, pool); err != nil {
		return err
	}

	svc := org.New(pool)
	dom, err := domain.New(pool, cfg.SecretKey)
	if err != nil {
		return err
	}
	sessions := auth.NewSessions(cfg.SecretKey, cfg.SessionTTL)
	authenticator := auth.NewAuthenticator(sessions, svc.LookupPAT)
	handler := api.New(pool, svc, dom, authenticator, sessions, cfg)

	// S5-a async runner seam (Start/Poll) + per-run deadline; the mock is
	// the CI/smoke/dev mode. PACWAI_RUNNER_MODE and the K8s runner land
	// with S5-c.
	dom.SetRunner(runner.NewMock())
	dom.SetRunTimeout(cfg.RunTimeout)

	mux := http.NewServeMux()
	mux.Handle("/api/", handler.Routes())
	mux.Handle("/", console.Handler())

	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		slog.Info("listening", "addr", cfg.HTTPAddr)
		errCh <- srv.ListenAndServe()
	}()

	// Background scheduler (M2 S3+S4): routines, timeout sweep, engine
	// tick. *domain.Service implements scheduler.Orchestrator via Tick
	// (structural typing; no adapter).
	go scheduler.New(dom, cfg.SchedulerInterval, dom).Start(ctx)

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return err
		}
		return nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}
