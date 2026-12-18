// Package scheduler runs the M2 background tick loop: due routines fire
// (seeds created, routine runs tracked), timed-out runs are swept, and
// queued seeds are handed to the stage orchestrator once it exists (S4).
package scheduler

import (
	"context"
	"log/slog"
	"time"

	"github.com/Qatr-io/pacwai/internal/domain"
	"github.com/Qatr-io/pacwai/internal/models"
)

// Orchestrator consumes queued seeds. S4 implements it (the 5-stage
// engine); until then the scheduler runs with a nil orchestrator and
// queued seeds simply wait.
//
// CONTRACT for implementations: Dispatch runs concurrently with the
// scheduler's passes — claim the seed atomically (FOR UPDATE SKIP LOCKED
// or a conditional status update) and re-check that its routine run is
// still non-terminal before executing, or replicas double-dispatch and
// cancelled runs get executed.
type Orchestrator interface {
	// Dispatch hands one queued seed to the stage orchestrator.
	Dispatch(ctx context.Context, seed *models.Seed) error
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

// Tick runs one pass: routine fires, timeout sweep, queued-seed dispatch.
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
	s.dispatchSeeds(ctx)
}

func (s *Scheduler) dispatchSeeds(ctx context.Context) {
	if s.orch == nil {
		return
	}
	seeds, err := s.dom.ListQueuedSeeds(ctx, 20)
	if err != nil {
		slog.Error("scheduler: list queued seeds", "err", err)
		return
	}
	for i := range seeds {
		if err := s.orch.Dispatch(ctx, &seeds[i]); err != nil {
			slog.Error("scheduler: dispatch seed", "seed_id", seeds[i].ID, "err", err)
		}
	}
}
