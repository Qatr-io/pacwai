package domain

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Qatr-io/pacwai/internal/models"
)

// ---------- scheduler (M2 S3) ----------
//
// The tick loop (internal/scheduler) calls FireDueRoutines and
// SweepRoutineTimeouts on an interval. Both are batch-safe across
// replicas: due routines are re-checked and row-locked inside their own
// transaction, and promotion locks the routine and the pending run row
// (routine → run lock order, shared with fire/cancel), so a routine
// fires exactly once per due time and a pending run is seeded exactly
// once.

const (
	schedulerBatchLimit = 100 // routines processed per tick
	schedulerRunBatch   = 50  // pending runs promoted / timeouts swept per tick
)

// FireDueRoutines runs one scheduler pass over routines:
//
//  1. promotes queue_one runs waiting for a slot (pending → running + seed),
//  2. fires due routines (enabled, next_run_at <= now) under their overlap
//     policy — skip, queue_one, cancel_previous — and recomputes
//     next_run_at from the cron expression.
//
// A fired routine creates one seed (queued, current_stage=ideate) from its
// prompt_md and links it via routine_run.seed_id. Routines without a
// project cannot create a seed: the run fails with a clear error (the
// failure counts toward consecutive_failures).
//
// Returns the number of runs started. Errors of individual routines are
// joined; one bad routine does not stop the pass.
func (s *Service) FireDueRoutines(ctx context.Context, now time.Time) (int, error) {
	fired, err := s.promotePendingRoutineRuns(ctx)
	if err != nil {
		return fired, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id FROM routine
		WHERE enabled AND next_run_at IS NOT NULL AND next_run_at <= $1
		ORDER BY next_run_at LIMIT $2`, now, schedulerBatchLimit)
	if err != nil {
		return fired, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fired, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fired, err
	}
	rows.Close()

	var errs []error
	for _, id := range ids {
		n, err := s.fireRoutine(ctx, id, now)
		fired += n
		if err != nil {
			errs = append(errs, fmt.Errorf("routine %s: %w", id, err))
		}
	}
	return fired, errors.Join(errs...)
}

// fireRoutine fires one routine inside its own transaction: re-checks the
// due condition under a row lock (another replica may have taken it),
// applies the overlap policy, starts the run (+ seed) and recomputes
// next_run_at. Returns 1 when a run was started.
func (s *Service) fireRoutine(ctx context.Context, routineID string, now time.Time) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op after commit

	rt, err := lockDueRoutineTx(ctx, tx, routineID, &now)
	if err != nil {
		return 0, err
	}
	if rt == nil {
		return 0, nil // taken by another replica, or no longer due
	}

	// Overlap decision against the routine's non-terminal runs.
	type activeRun struct {
		id     string
		status string
		seedID *string
	}
	ars, err := tx.Query(ctx, `
		SELECT id, status, seed_id FROM routine_run
		WHERE routine_id=$1 AND status IN ('pending','running')
		ORDER BY started_at, id`, rt.ID)
	if err != nil {
		return 0, err
	}
	var active []activeRun
	for ars.Next() {
		var a activeRun
		if err := ars.Scan(&a.id, &a.status, &a.seedID); err != nil {
			ars.Close()
			return 0, err
		}
		active = append(active, a)
	}
	ars.Close()
	if err := ars.Err(); err != nil {
		return 0, err
	}

	created := false
	switch rt.OverlapPolicy {
	case models.OverlapCancelPrevious:
		for _, a := range active {
			if err := cancelRoutineRunTx(ctx, tx, a.id, a.seedID, "cancelled by overlap_policy=cancel_previous"); err != nil {
				return 0, err
			}
		}
		created = true
	case models.OverlapQueueOne:
		hasRunning, hasPending := false, false
		for _, a := range active {
			if a.status == models.RoutineStatusRunning {
				hasRunning = true
			} else {
				hasPending = true
			}
		}
		switch {
		case hasPending:
			// A queued fire already holds the next slot (it is promoted
			// on a later tick); firing another run would break the
			// one-running + one-pending invariant.
		case hasRunning:
			// queue one fire while the current run finishes; it is
			// promoted on a later tick once the slot frees up.
			if err := insertRoutineRunTx(ctx, tx, models.NewRoutineRunID(), rt.ID, models.RoutineStatusPending, now); err != nil {
				return 0, err
			}
		default:
			created = true
		}
	case models.OverlapSkip:
		created = len(active) == 0
	default:
		return 0, fmt.Errorf("routine %s: unknown overlap policy %q", rt.ID, rt.OverlapPolicy)
	}

	seedOK := false
	if created {
		runID := models.NewRoutineRunID()
		if err := insertRoutineRunTx(ctx, tx, runID, rt.ID, models.RoutineStatusPending, now); err != nil {
			return 0, err
		}
		seedOK, err = s.createSeedForRunTx(ctx, tx, rt, runID)
		if err != nil {
			return 0, err
		}
	}

	// Recompute next_run_at (cron drives the schedule; on-demand routines
	// never auto-fire) and reset the failure streak when a seed started.
	nextRun := nextRunFor(rt.Cron, now)
	q := `UPDATE routine SET next_run_at=$2`
	if seedOK {
		q += `, consecutive_failures=0`
	}
	q += ` WHERE id=$1`
	if _, err := tx.Exec(ctx, q, rt.ID, nextRun); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	if created {
		return 1, nil
	}
	return 0, nil
}

// promotePendingRoutineRuns gives queue_one runs waiting for a slot their
// seed: a pending run starts (seed created, status → running) once the
// routine holds no running run.
func (s *Service) promotePendingRoutineRuns(ctx context.Context) (int, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT rr.id, rr.routine_id FROM routine_run rr
		WHERE rr.status = $1
		ORDER BY rr.started_at, rr.id LIMIT $2`, models.RoutineStatusPending, schedulerRunBatch)
	if err != nil {
		return 0, err
	}
	type pending struct{ runID, routineID string }
	var pendings []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.runID, &p.routineID); err != nil {
			rows.Close()
			return 0, err
		}
		pendings = append(pendings, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	fired := 0
	var errs []error
	for _, p := range pendings {
		n, err := s.promoteRoutineRun(ctx, p.runID, p.routineID)
		fired += n
		if err != nil {
			errs = append(errs, fmt.Errorf("routine_run %s: %w", p.runID, err))
		}
	}
	return fired, errors.Join(errs...)
}

func (s *Service) promoteRoutineRun(ctx context.Context, runID, routineID string) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Lock the routine (same lock order as fire: routine → run) so the
	// overlap decision of a concurrent fire cannot interleave with the
	// promotion.
	rt, err := loadRoutineTx(ctx, tx, routineID)
	if err != nil {
		return 0, err
	}
	if rt == nil {
		return 0, nil // routine deleted meanwhile
	}
	// Lock the pending run row: a concurrent promote or cancel either
	// commits first (we see no row below → skip) or waits for our lock
	// (their re-check sees 'running' → skip). Without this, two replicas
	// could both create the seed. (A row SELECT, not count(*): FOR UPDATE
	// is not allowed with aggregate functions.)
	var lockedID string
	err = tx.QueryRow(ctx, `
		SELECT id FROM routine_run WHERE id=$1 AND status=$2 FOR UPDATE`,
		runID, models.RoutineStatusPending).Scan(&lockedID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil // promoted, cancelled or timed out meanwhile
		}
		return 0, err
	}
	// A disabled routine's pending runs are cancelled, not promoted (the
	// disable hook is best effort; this is its backstop).
	if !rt.Enabled {
		if err := cancelRoutineRunTx(ctx, tx, runID, nil, "cancelled: routine disabled"); err != nil {
			return 0, err
		}
		if err := tx.Commit(ctx); err != nil {
			return 0, err
		}
		return 0, nil
	}
	// A running run holds the slot; the pending run waits for a later tick.
	var running int
	err = tx.QueryRow(ctx, `
		SELECT count(*) FROM routine_run
		WHERE routine_id=$1 AND status=$2 AND id <> $3`,
		rt.ID, models.RoutineStatusRunning, runID).Scan(&running)
	if err != nil {
		return 0, err
	}
	if running > 0 {
		return 0, nil
	}
	seedOK, err := s.createSeedForRunTx(ctx, tx, rt, runID)
	if err != nil {
		return 0, err
	}
	if seedOK {
		if _, err := tx.Exec(ctx, `
			UPDATE routine SET consecutive_failures=0 WHERE id=$1`, rt.ID); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return 1, nil
}

// createSeedForRunTx creates the seed for runID and flips the run to
// running. Seed-creation failures (no project, no resolvable policy
// definition) fail the run with the error text and bump the routine's
// consecutive_failures counter — the run stays observable either way.
// Returns true when the seed started.
func (s *Service) createSeedForRunTx(ctx context.Context, tx pgx.Tx, rt *models.Routine, runID string) (bool, error) {
	if rt.ProjectID == nil {
		return false, failRoutineRunTx(ctx, tx, rt.ID, runID, "routine has no project")
	}
	// Policy resolution is a read on the pool; the seed takes the resolved
	// definition (an FK — still valid at insert time).
	resolved, err := s.resolveSeedPolicyDef(ctx, rt.WorkspaceID, nil)
	if err != nil {
		return false, failRoutineRunTx(ctx, tx, rt.ID, runID, err.Error())
	}
	seedID := models.NewSeedID()
	if _, err := tx.Exec(ctx, `
		INSERT INTO seed (id, project_id, title, body_md, current_stage, status,
		                  policy_definition_id, created_by)
		VALUES ($1,$2,$3,$4,'ideate','queued',$5,$6)`,
		seedID, *rt.ProjectID, rt.Name, rt.PromptMD, resolved, rt.CreatedBy); err != nil {
		return false, fmt.Errorf("insert routine seed: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE routine_run SET status=$2, seed_id=$3, started_at=now()
		WHERE id=$1 AND status='pending'`,
		runID, models.RoutineStatusRunning, seedID); err != nil {
		return false, err
	}
	return true, nil
}

// failRoutineRunTx fails one non-terminal run with an error text and grows
// the routine's consecutive-failure streak.
func failRoutineRunTx(ctx context.Context, tx pgx.Tx, routineID, runID, msg string) error {
	tag, err := tx.Exec(ctx, `
		UPDATE routine_run SET status=$2, finished_at=now(), error=$3
		WHERE id=$1 AND status IN ('pending','running')`,
		runID, models.RoutineStatusFailed, msg)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return nil // resolved meanwhile — no streak bump for a run never failed
	}
	_, err = tx.Exec(ctx, `
		UPDATE routine SET consecutive_failures=consecutive_failures+1 WHERE id=$1`, routineID)
	return err
}

func insertRoutineRunTx(ctx context.Context, tx pgx.Tx, runID, routineID, status string, now time.Time) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO routine_run (id, routine_id, status, seed_id, started_at)
		VALUES ($1,$2,$3,NULL,$4)`,
		runID, routineID, status, now)
	return err
}

// lockDueRoutineTx loads a routine under a row lock, re-checking the due
// condition (a concurrent replica may have fired it first). Returns
// (nil, nil) when the routine is gone or no longer due.
func lockDueRoutineTx(ctx context.Context, tx pgx.Tx, routineID string, now *time.Time) (*models.Routine, error) {
	return scanRoutine(tx.QueryRow(ctx, `
		SELECT id, workspace_id, project_id, name, slug, cron, prompt_md, agent_id,
		       max_cost_per_run, overlap_policy, max_attempts, timeout_minutes, enabled,
		       next_run_at, consecutive_failures, created_by, created_at
		FROM routine WHERE id=$1 AND enabled AND next_run_at IS NOT NULL AND next_run_at <= $2
		FOR UPDATE`, routineID, *now))
}

func loadRoutineTx(ctx context.Context, tx pgx.Tx, routineID string) (*models.Routine, error) {
	// FOR UPDATE: serialises promotion against fire/cancel (same lock
	// order: routine → run).
	return scanRoutine(tx.QueryRow(ctx, `
		SELECT id, workspace_id, project_id, name, slug, cron, prompt_md, agent_id,
		       max_cost_per_run, overlap_policy, max_attempts, timeout_minutes, enabled,
		       next_run_at, consecutive_failures, created_by, created_at
		FROM routine WHERE id=$1 FOR UPDATE`, routineID))
}

func scanRoutine(row pgx.Row) (*models.Routine, error) {
	var rt models.Routine
	err := row.Scan(&rt.ID, &rt.WorkspaceID, &rt.ProjectID, &rt.Name, &rt.Slug, &rt.Cron, &rt.PromptMD,
		&rt.AgentID, &rt.MaxCostPerRun, &rt.OverlapPolicy, &rt.MaxAttempts, &rt.TimeoutMinutes,
		&rt.Enabled, &rt.NextRunAt, &rt.ConsecutiveFailures, &rt.CreatedBy, &rt.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &rt, nil
}

// cancelRoutineRunTx cancels one non-terminal run and stops its seed
// (S4: queued, running or awaiting_approval — a cancelled routine must
// not leave work behind, including seeds parked at a gate). Idempotent —
// terminal runs are left untouched.
func cancelRoutineRunTx(ctx context.Context, tx pgx.Tx, runID string, seedID *string, reason string) error {
	tag, err := tx.Exec(ctx, `
		UPDATE routine_run SET status=$2, finished_at=now(), error=$3
		WHERE id=$1 AND status IN ('pending','running')`,
		runID, models.RoutineStatusCancelled, reason)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return nil
	}
	if seedID != nil {
		if _, err := tx.Exec(ctx, `
			UPDATE seed SET status='stopped', updated_at=now()
			WHERE id=$1 AND status IN ('queued','running','awaiting_approval')`, *seedID); err != nil {
			return err
		}
	}
	return nil
}

// CancelActiveRoutineRuns cancels a routine's non-terminal runs and stops
// their queued seeds. Used when a routine is disabled (plan S3:
// "cancelled via … stop de la routine"). The routine row is locked for
// the whole cancel, serialising it with fire (fire holds that lock for
// its whole transaction, so either the fire sees enabled=false or the
// cancel sees the fire's fresh run). Best effort outside the main update:
// a failure here is cleaned up by the promotion's enabled check and the
// timeout sweep.
func (s *Service) CancelActiveRoutineRuns(ctx context.Context, routineID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var exists bool
	err = tx.QueryRow(ctx, `SELECT true FROM routine WHERE id=$1 FOR UPDATE`, routineID).Scan(&exists)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // routine deleted — its runs cascaded
		}
		return err
	}
	rows, err := tx.Query(ctx, `
		SELECT id, seed_id FROM routine_run
		WHERE routine_id=$1 AND status IN ('pending','running')`, routineID)
	if err != nil {
		return err
	}
	type act struct {
		id     string
		seedID *string
	}
	var acts []act
	for rows.Next() {
		var a act
		if err := rows.Scan(&a.id, &a.seedID); err != nil {
			rows.Close()
			return err
		}
		acts = append(acts, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, a := range acts {
		if err := cancelRoutineRunTx(ctx, tx, a.id, a.seedID, "cancelled: routine disabled"); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// SweepRoutineTimeouts fails RUNNING runs whose routine timeout_minutes
// have elapsed since started_at (re-stamped at promotion, so queue wait
// does not consume the budget): status → timeout, the seed is stopped
// (queued, running or awaiting_approval), and the routine's failure
// streak grows. Pending runs are never
// swept — they are promoted on a later tick or cancelled (disable,
// cancel_previous), and the run holding their slot is itself swept.
// Returns the number of runs timed out.
func (s *Service) SweepRoutineTimeouts(ctx context.Context, now time.Time) (int, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT rr.id, rr.routine_id, rr.seed_id
		FROM routine_run rr JOIN routine r ON r.id = rr.routine_id
		WHERE rr.status = 'running'
		  AND rr.started_at + make_interval(mins => r.timeout_minutes) <= $1
		ORDER BY rr.started_at LIMIT $2`, now, schedulerRunBatch)
	if err != nil {
		return 0, err
	}
	type timedOut struct {
		runID     string
		routineID string
		seedID    *string
	}
	var todos []timedOut
	for rows.Next() {
		var t timedOut
		if err := rows.Scan(&t.runID, &t.routineID, &t.seedID); err != nil {
			rows.Close()
			return 0, err
		}
		todos = append(todos, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	swept := 0
	for _, t := range todos {
		n, err := s.sweepOneTimeout(ctx, t.runID, t.routineID, t.seedID)
		swept += n
		if err != nil {
			return swept, err
		}
	}
	return swept, nil
}

func (s *Service) sweepOneTimeout(ctx context.Context, runID, routineID string, seedID *string) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Streak first, then the guarded run flip: this keeps the lock order
	// routine → run everywhere (fire, promote, cancel, sweep), so the
	// sweep can never deadlock against a concurrent fire. If the run was
	// resolved meanwhile the flip matches no row and the rollback undoes
	// the streak bump.
	if _, err := tx.Exec(ctx, `
		UPDATE routine SET consecutive_failures=consecutive_failures+1 WHERE id=$1`, routineID); err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, `
		UPDATE routine_run SET status=$2, finished_at=now(), error=$3
		WHERE id=$1 AND status='running'`,
		runID, models.RoutineStatusTimeout, "timed out")
	if err != nil {
		return 0, err
	}
	if tag.RowsAffected() == 0 {
		return 0, nil // resolved meanwhile — rollback undoes the streak bump
	}
	if seedID != nil {
		if _, err := tx.Exec(ctx, `
			UPDATE seed SET status='stopped', updated_at=now()
			WHERE id=$1 AND status IN ('queued','running','awaiting_approval')`, *seedID); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return 1, nil
}

// ListQueuedSeeds lists queued seeds oldest-first for the orchestrator
// dispatch (S4 consumes this through the scheduler seam).
func (s *Service) ListQueuedSeeds(ctx context.Context, limit int) ([]models.Seed, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, project_id, title, body_md, specification, current_stage,
		       status, blocked_reason, policy_definition_id, started_by,
		       created_by, created_at, updated_at
		FROM seed WHERE status = 'queued'
		ORDER BY created_at, id LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	return scanSeeds(rows)
}

// routineRunStatusForSeed maps a seed's terminal status to the outcome of
// its routine run (S3 hook: stopping/closing a seed cancels its run; the
// orchestrator's merged/failed transitions complete it).
func routineRunStatusForSeed(seedStatus string) (string, bool) {
	switch seedStatus {
	case models.SeedStopped, models.SeedClosed:
		return models.RoutineStatusCancelled, true
	case models.SeedMerged:
		return models.RoutineStatusSucceeded, true
	case models.SeedFailed, models.SeedBlocked:
		return models.RoutineStatusFailed, true
	default:
		return "", false
	}
}

// finishRoutineRunForSeed completes the routine run of a seed that just
// reached a terminal status. Best effort: a failure here never blocks the
// seed transition (the timeout sweep is the safety net) — but it is
// logged, so a persistently failing hook is visible in ops.
func (s *Service) finishRoutineRunForSeed(ctx context.Context, seedID, seedStatus string) {
	status, ok := routineRunStatusForSeed(seedStatus)
	if !ok {
		return
	}
	if _, err := s.pool.Exec(ctx, `
		UPDATE routine_run SET status=$2, finished_at=now()
		WHERE seed_id=$1 AND status IN ('pending','running')`,
		seedID, status); err != nil {
		slog.Warn("finish routine run for seed", "seed_id", seedID, "err", err)
	}
}
