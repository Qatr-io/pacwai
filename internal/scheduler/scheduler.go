// Package scheduler runs the M2 background tick loop: due routines fire
// (seeds created, routine runs tracked), timed-out runs are swept, and
// the stage engine is ticked (S4).
package scheduler

import (
	"context"
	"log/slog"
	"time"

	"github.com/Qatr-io/pacwai/internal/domain"
)

// Orchestrator advances the seed stage engine one pass per tick. S4
// implements it via *domain.Service.Tick (structural typing, no adapter):
// the engine owns claiming via conditional UPDATE, resume of
// running/awaiting_approval seeds, and the approval-timeout sweep — the
// atomic-claim + seed-row-lock contract lives in the engine, not here.
type Orchestrator interface {
	// Tick runs one engine pass. Errors are logged by the scheduler;
	// the next tick retries.
	Tick(ctx context.Context) error
}

// Scheduler ticks the background passes on a fixed interval.
type Scheduler struct {
	dom      *domain.Service
	interval time.Duration
	orch     Orchestrator
}

// New builds a scheduler. orch may be nil (S3: no orchestrator yet).
// A non-positive interval falls back to the 15s default (time.NewTicker
// panics on <= 0).
func New(dom *domain.Service, interval time.Duration, orch Orchestrator) *Scheduler {
	if interval <= 0 {
		interval = 15 * time.Second
	}
	return &Scheduler{dom: dom, interval: interval, orch: orch}
}

// Start runs the tick loop until ctx is cancelled.
func (s *Scheduler) Start(ctx context.Context) {
	t := time.NewTicker(s.interval)
	defer t.Stop()
	slog.Info("scheduler started", "interval", s.interval.String())
	for {
		select {
		case <-ctx.Done():
			slog.Info("scheduler stopped")
			return
		case <-t.C:
			s.Tick(ctx)
		}
	}
}

// Tick runs one pass: routine fires, timeout sweep, engine tick.
// Errors are logged, never fatal — the next tick retries.
func (s *Scheduler) Tick(ctx context.Context) {
	if n, err := s.dom.FireDueRoutines(ctx, time.Now()); err != nil {
		slog.Error("scheduler: fire due routines", "err", err)
	} else if n > 0 {
		slog.Info("scheduler: routine runs started", "count", n)
	}
	if n, err := s.dom.SweepRoutineTimeouts(ctx, time.Now()); err != nil {
		slog.Error("scheduler: sweep routine timeouts", "err", err)
	} else if n > 0 {
		slog.Info("scheduler: routine runs timed out", "count", n)
	}
	if s.orch != nil {
		if err := s.orch.Tick(ctx); err != nil {
			slog.Error("scheduler: engine tick", "err", err)
		}
	}
}
