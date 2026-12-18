// M2 S4 engine: drives queued seeds through the five stages (ideate →
// plan → execute → review → merge), creating one run per stage attempt,
// validating stage artifacts, enforcing approval gates and blocking seeds
// that exhaust their attempt budget.
//
// The scheduler tick calls Tick (the scheduler.Orchestrator seam). Each
// stage step runs in its own transaction and re-locks the seed row, so a
// concurrent human action (stop/close/retry) always wins over an
// in-flight engine step. The runner seam is asynchronous since S5-a
// (Start/Poll): the mock resolves in the same tick, the K8s runner
// (S5-c) stays in flight across ticks, and the run-deadline sweep times
// out orphaned runs.
package domain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
	"github.com/Qatr-io/pacwai/internal/runner"
)

// Engine defaults for NULL policy rule fields. M1 stores rules as nullable
// columns (NULL = inherit); the effective value collapses to these.
const (
	defaultEnabled           = true
	defaultRequiresApproval  = false
	defaultAllowAutoApprove  = false
	defaultAllowSelfApproval = false
	defaultMinApprovers      = 1
	defaultMaxAttempts       = 3
	defaultTimeoutMinutes    = 1440 // approval deadline: one day
)

// runnerPollTimeout bounds a single Poll call. The mock resolves
// instantly; the bound matters for real runners (S5-c K8s API) so a
// stalled poll cannot freeze the serial tick.
const runnerPollTimeout = 2 * time.Second

// defaultRunTimeout is the per-run deadline when unset (S5-a).
const defaultRunTimeout = 30 * time.Minute

func boolOr(v *bool, def bool) bool {
	if v != nil {
		return *v
	}
	return def
}

func intOr(v *int, def int) int {
	if v != nil {
		return *v
	}
	return def
}

// runTimeoutOr collapses the unset run timeout (<=0) to the default
// (S5-a).
func (s *Service) runTimeoutOr() time.Duration {
	if s.runTimeout > 0 {
		return s.runTimeout
	}
	return defaultRunTimeout
}

// engineBatch bounds how many seeds one tick processes.
const engineBatch = 20

// driveStepCap bounds the steps of one seed per tick (a mock-driven seed
// can chain stages and retries; the cap only guards runaway loops — the
// next tick continues where this one stopped).
const driveStepCap = 32

// Tick drives all active seeds: it sweeps approval and run-deadline
// timeouts, claims queued seeds and advances running / awaiting_approval
// ones. It implements the scheduler's Orchestrator seam.
func (s *Service) Tick(ctx context.Context) error {
	if s.runner == nil {
		return nil // runner not wired: seeds stay queued
	}
	if err := s.sweepApprovalTimeouts(ctx); err != nil {
		return err
	}
	// Run-deadline sweep before the active-seed pass: a run timed out
	// here is retried in the same tick.
	if err := s.sweepRunTimeouts(ctx); err != nil {
		return err
	}
	queued, err := s.ListQueuedSeeds(ctx, engineBatch)
	if err != nil {
		return err
	}
	for i := range queued {
		// Claim: the conditional update is the atomic hand-off between
		// replicas — only one sees RowsAffected=1.
		tag, err := s.pool.Exec(ctx, `
			UPDATE seed SET status='running', updated_at=now()
			WHERE id=$1 AND status='queued'`, queued[i].ID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			continue // claimed elsewhere, or stopped meanwhile
		}
		if err := s.driveSeed(ctx, queued[i].ID); err != nil {
			slog.Error("engine: drive seed", "seed_id", queued[i].ID, "err", err)
		}
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, project_id, title, body_md, specification, current_stage,
		       status, blocked_reason, policy_definition_id, started_by,
		       created_by, created_at, updated_at
		FROM seed WHERE status IN ('running','awaiting_approval')
		ORDER BY updated_at LIMIT $1`, engineBatch)
	if err != nil {
		return err
	}
	active, err := scanSeeds(rows)
	if err != nil {
		return err
	}
	for i := range active {
		if err := s.driveSeed(ctx, active[i].ID); err != nil {
			slog.Error("engine: drive seed", "seed_id", active[i].ID, "err", err)
		}
	}
	return nil
}

// driveSeed advances one seed until it reaches a stopping point: a
// terminal status, an approval gate, an in-flight run, or a blocked seed
// waiting for a maintainer retry.
func (s *Service) driveSeed(ctx context.Context, seedID string) error {
	for step := 0; step < driveStepCap; step++ {
		sd, err := s.loadSeedByID(ctx, seedID)
		if err != nil {
			if org.IsNotFound(err) {
				return nil // deleted meanwhile
			}
			return err
		}
		var done bool
		switch sd.Status {
		case models.SeedRunning:
			done, err = s.driveStage(ctx, sd)
		case models.SeedAwaitingApproval:
			done, err = s.driveGate(ctx, sd)
		default:
			return nil // staged/queued (claim lost), stopped, closed, blocked, failed, merged
		}
		if err != nil || done {
			return err
		}
	}
	return nil
}

func (s *Service) loadSeedByID(ctx context.Context, seedID string) (*models.Seed, error) {
	var d models.Seed
	err := s.pool.QueryRow(ctx, `
		SELECT id, project_id, title, body_md, specification, current_stage,
		       status, blocked_reason, policy_definition_id, started_by,
		       created_by, created_at, updated_at
		FROM seed WHERE id=$1`, seedID).
		Scan(&d.ID, &d.ProjectID, &d.Title, &d.BodyMD, &d.Specification, &d.CurrentStage,
			&d.Status, &d.BlockedReason, &d.PolicyDefinitionID, &d.StartedBy,
			&d.CreatedBy, &d.CreatedAt, &d.UpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("seed not found")
		}
		return nil, err
	}
	return &d, nil
}

// ---------- stage driving ----------

// driveStage advances one running seed by one stage step. done=true means
// the seed reached a stopping point this tick.
func (s *Service) driveStage(ctx context.Context, sd *models.Seed) (bool, error) {
	stages, err := s.stageRules(ctx, sd)
	if err != nil {
		// A policy that cannot be resolved is a configuration problem,
		// not a transient error: block with the reason so a maintainer
		// can fix the policy and retry.
		if org.IsNotFound(err) || org.IsNoContext(err) {
			_, uerr := s.pool.Exec(ctx, `
				UPDATE seed SET status='blocked', blocked_reason=$2, updated_at=now()
				WHERE id=$1 AND status='running'`, sd.ID, err.Error())
			if uerr != nil {
				return true, uerr
			}
			s.finishRoutineRunForSeed(ctx, sd.ID, models.SeedBlocked)
			return true, nil
		}
		return true, err
	}
	stage := models.StageIdeate
	if sd.CurrentStage != nil && *sd.CurrentStage != "" {
		stage = *sd.CurrentStage
	}
	rule := stages[stage]
	// A disabled stage is skipped; execute and merge always run (the
	// policy API rejects disabling them; the engine ignores the flag
	// defensively for rules written before that check).
	if !boolOr(rule.Enabled, defaultEnabled) && stage != models.StageExecute && stage != models.StageMerge {
		return true, s.advanceStage(ctx, sd, stage)
	}
	runs, err := s.listStageRuns(ctx, sd.ID, stage)
	if err != nil {
		return true, err
	}
	if len(runs) == 0 {
		return false, s.executeStage(ctx, sd, rule, stage, 1, nil)
	}
	latest := runs[0]
	switch latest.Status {
	case models.RunPending, models.RunPreparing, models.RunRunning:
		// A live run: poll the runner — the single poll site (executeStage
		// starts and returns; this case lands the result on the drive
		// loop's next iteration, same tick for the mock). A real runner
		// (S5-c K8s) stays in flight across ticks until the pod reports.
		pctx, cancel := context.WithTimeout(ctx, runnerPollTimeout)
		outcome, out, perr := s.runner.Poll(pctx, latest.ID)
		cancel()
		switch {
		case outcome == runner.OutcomeSucceeded && perr == nil:
			if vErr := validateArtifact(stage, out); vErr != nil {
				return false, s.applyRunResult(ctx, sd, rule, stage, latest.ID, nil, vErr)
			}
			return false, s.applyRunResult(ctx, sd, rule, stage, latest.ID, out, nil)
		case outcome == runner.OutcomeFailed:
			if perr == nil {
				perr = fmt.Errorf("runner reported failure")
			}
			return false, s.applyRunResult(ctx, sd, rule, stage, latest.ID, nil, perr)
		default:
			if perr != nil {
				// In-flight is silent; a poll ERROR would otherwise
				// vanish into the next tick and surface only as the
				// deadline sweep's "run deadline exceeded" 30m later.
				// In k8s mode this is where RBAC/network faults show
				// up (review M-4) — log it, keep the retry semantics.
				slog.Warn("engine: run poll error (retrying next tick)",
					"run_id", latest.ID, "err", perr)
			}
			return true, nil // in flight or transient poll error: next tick
		}
	case models.RunAwaitingApproval:
		// The gate committed but the seed side did not (crash window):
		// re-apply it.
		if _, err := s.pool.Exec(ctx, `
			UPDATE seed SET status='awaiting_approval', updated_at=now()
			WHERE id=$1 AND status='running'`, sd.ID); err != nil {
			return true, err
		}
		return true, nil
	case models.RunSucceeded:
		// Success is written atomically with its gate or advance, so a
		// succeeded run with the seed still on the stage is an anomaly;
		// re-derive defensively.
		return true, s.settleSucceededRun(ctx, sd, rule, stage, latest.ID)
	default:
		// failed / timeout / stopped: retry while the attempt budget
		// lasts, otherwise block. (A run stopped by a maintainer retry
		// is excluded from the attempt count, so the budget restarts.)
		attempts, err := s.stageAttemptCount(ctx, sd.ID, stage)
		if err != nil {
			return true, err
		}
		note, err := s.changesRequestedNote(ctx, latest.ID)
		if err != nil {
			return true, err
		}
		if attempts >= intOr(rule.MaxAttempts, defaultMaxAttempts) {
			// Carry the reviewer's note when the budget ran out on
			// changes_requested loops; otherwise a generic cause.
			cause := "stage failures"
			if note != nil && *note != "" {
				cause = "changes requested: " + *note
			}
			return true, s.blockSeed(ctx, sd, stage, attempts, cause)
		}
		return false, s.executeStage(ctx, sd, rule, stage, latest.Attempt+1, note)
	}
}

// settleSucceededRun re-derives the gate/advance state of a succeeded run
// (defensive path — see driveStage).
func (s *Service) settleSucceededRun(ctx context.Context, sd *models.Seed, rule models.Policy, stage, runID string) error {
	ap, err := s.loadRunApproval(ctx, runID)
	if err != nil {
		return err
	}
	if ap != nil {
		return s.applyApprovalOutcome(ctx, sd, stage, ap)
	}
	if boolOr(rule.RequiresApproval, defaultRequiresApproval) && !boolOr(rule.AllowAutoApprove, defaultAllowAutoApprove) {
		return s.createGate(ctx, sd, rule, stage, runID)
	}
	return s.advanceStage(ctx, sd, stage)
}

// blockSeed moves a running seed to blocked with a reason and ends its
// routine run (blocked maps to a failed routine run).
func (s *Service) blockSeed(ctx context.Context, sd *models.Seed, stage string, attempts int, cause string) error {
	reason := fmt.Sprintf("stage %s: %s after %d attempt(s)", stage, cause, attempts)
	tag, err := s.pool.Exec(ctx, `
		UPDATE seed SET status='blocked', blocked_reason=$2, updated_at=now()
		WHERE id=$1 AND status='running'`, sd.ID, reason)
	if err != nil {
		return err
	}
	if tag.RowsAffected() > 0 {
		s.finishRoutineRunForSeed(ctx, sd.ID, models.SeedBlocked)
	}
	return nil
}

// advanceStage moves the seed past a completed stage (merge completes the
// seed). Returns an error only on DB failure; a seed that moved
// concurrently is left alone (the step loop reloads it).
func (s *Service) advanceStage(ctx context.Context, sd *models.Seed, stage string) error {
	idx := stageIndex(stage)
	if idx < 0 {
		return fmt.Errorf("engine: unknown stage %q", stage)
	}
	if idx == len(models.Stages)-1 {
		tag, err := s.pool.Exec(ctx, `
			UPDATE seed SET status='merged', updated_at=now()
			WHERE id=$1 AND status='running'`, sd.ID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			s.finishRoutineRunForSeed(ctx, sd.ID, models.SeedMerged)
		}
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE seed SET current_stage=$2, updated_at=now()
		WHERE id=$1 AND status='running'`, sd.ID, models.Stages[idx+1])
	return err
}

func stageIndex(stage string) int {
	for i, st := range models.Stages {
		if st == stage {
			return i
		}
	}
	return -1
}

// ---------- stage execution ----------

// executeStage creates one run attempt (stamping its deadline in the same
// INSERT) and starts it through the runner. The outcome is applied by the
// drive loop's in-flight path (same tick for the mock): success writes the
// artifact (and the ideate specification), then either opens an approval
// gate or advances; failure retries or blocks. A Start error fails the
// attempt right here.
func (s *Service) executeStage(ctx context.Context, sd *models.Seed, rule models.Policy, stage string, attempt int, note *string) error {
	runID := models.NewRunID()
	// The run row is created before the runner call so the runner never
	// runs inside a transaction. The deadline is stamped in the same
	// INSERT (atomic: no window can leave a deadline-less live run), so a
	// crash between here and the result tx leaves an orphaned 'running'
	// run that the run-deadline sweep (migration 0009) times out. The
	// partial unique index (migration 0008) allows one live run per
	// (seed, stage): a 0-row insert means another replica owns this step
	// — back off and let the next tick reload.
	tag, err := s.pool.Exec(ctx, `
		INSERT INTO run (id, seed_id, stage, attempt, status, agent_id, started_at, deadline)
		VALUES ($1,$2,$3,$4,'running',$5,now(),now()+make_interval(secs => $6))
		ON CONFLICT DO NOTHING`,
		runID, sd.ID, stage, attempt, rule.AgentID, int64(s.runTimeoutOr().Seconds()))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return nil // a live run for this stage already exists
	}
	req := runner.Request{
		RunID:         runID,
		SeedID:        sd.ID,
		ProjectID:     sd.ProjectID,
		Stage:         stage,
		Attempt:       attempt,
		SeedTitle:     sd.Title,
		SeedBodyMD:    sd.BodyMD,
		Specification: sd.Specification,
		Note:          note,
		// The same duration the INSERT stamps (now() + run timeout),
		// computed once for the runner; DB now() vs app-clock drift is
		// covered by the S5-c token TTL margin.
		Deadline: time.Now().Add(s.runTimeoutOr()),
	}
	if serr := s.runner.Start(ctx, req); serr != nil {
		return s.applyRunResult(ctx, sd, rule, stage, runID, nil, serr)
	}
	// No immediate poll here: both driveStage call sites return done=false,
	// so the drive loop's next iteration — the SAME tick — enters the
	// in-flight case, the single poll site (executeStage and driveStage
	// must not grow separate poll semantics; S5-c hangs its terminal
	// cleanup off that one path). The mock resolves instantly; a real
	// runner stays in flight until the next poll observes it.
	return nil
}

// applyRunResult applies one run's outcome in a single transaction: it
// locks the seed row (a human stop/close/retry always wins), then writes
// the artifact + gate/advance on success, or the failure + retry/block
// path on error. rerr == nil implies out is a validated artifact.
func (s *Service) applyRunResult(ctx context.Context, sd *models.Seed, rule models.Policy, stage, runID string, out map[string]any, rerr error) error {
	// Secret-scan (S5-c2): an artifact whose diff carries a secret fails
	// the run through the rerr path below — whose output invariant
	// neutralizes the pod's pre-verdict report. Pure check first: no DB
	// work for a doomed run.
	if rerr == nil {
		if serr := scanRunArtifact(out); serr != nil {
			rerr = serr
		}
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Serialize against human actions: lock the seed and verify it is
	// still the status this step expects. A seed stopped/closed meanwhile
	// aborts the step (and stops the run it would have advanced).
	var seedStatus string
	err = tx.QueryRow(ctx, `SELECT status FROM seed WHERE id=$1 FOR UPDATE`, sd.ID).Scan(&seedStatus)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // seed deleted
		}
		return err
	}
	if seedStatus != models.SeedRunning {
		// Human actions win (the run is not failed, no retry follows) —
		// but the pod's report must not persist either: same output
		// invariant as the failure path below (un-scanned content).
		if _, err := tx.Exec(ctx, `
			UPDATE run SET status='stopped', finished_at=now(), output=NULL
			WHERE id=$1 AND status='running'`, runID); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}

	if rerr != nil {
		msg := rerr.Error()
		// run.output invariant (S5-c2 review): the column persists ONLY
		// the scan-validated success artifact (written below). Every
		// other terminal resolution nulls it — the pod reports through
		// the GSA path BEFORE any verdict exists (ReportRunArtifact,
		// status='running' guard), so a failed run's output is
		// un-scanned pod-controlled content: a scan-rejected diff, a
		// schema-invalid one, or a plausible-looking one from a pod
		// that failed after reporting. Diagnostics live in run_event
		// (the log channel), not in an untrusted blob.
		tag, err := tx.Exec(ctx, `
			UPDATE run SET status='failed', finished_at=now(), output=NULL
			WHERE id=$1 AND status='running'`, runID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return tx.Commit(ctx) // resolved meanwhile
		}
		if err := insertRunEventTx(ctx, tx, runID, models.RunEventError, map[string]any{"error": msg}); err != nil {
			return err
		}
		attempts, err := s.stageAttemptCountTx(ctx, tx, sd.ID, stage)
		if err != nil {
			return err
		}
		if attempts >= intOr(rule.MaxAttempts, defaultMaxAttempts) {
			reason := fmt.Sprintf("stage %s failed after %d attempt(s): %s", stage, attempts, msg)
			tag, err := tx.Exec(ctx, `
				UPDATE seed SET status='blocked', blocked_reason=$2, updated_at=now()
				WHERE id=$1 AND status='running'`, sd.ID, reason)
			if err != nil {
				return err
			}
			if err := tx.Commit(ctx); err != nil {
				return err
			}
			if tag.RowsAffected() > 0 {
				s.finishRoutineRunForSeed(ctx, sd.ID, models.SeedBlocked)
			}
			return nil
		}
		return tx.Commit(ctx) // next step retries this stage
	}

	// Success: write the artifact, then gate or advance — atomically.
	outJSON, err := json.Marshal(out)
	if err != nil {
		return err
	}
	outTag, err := tx.Exec(ctx, `
		UPDATE run SET output=$2 WHERE id=$1 AND status='running'`, runID, outJSON)
	if err != nil {
		return err
	}
	if outTag.RowsAffected() == 0 {
		// The run was stopped meanwhile (human action): leave it alone.
		return tx.Commit(ctx)
	}
	if stage == models.StageIdeate {
		if spec, ok := out["specification_md"].(string); ok {
			if _, err := tx.Exec(ctx, `
				UPDATE seed SET specification=$2, updated_at=now()
				WHERE id=$1 AND status='running'`, sd.ID, spec); err != nil {
				return err
			}
		}
	}
	if err := insertRunEventTx(ctx, tx, runID, models.RunEventArtifact, out); err != nil {
		return err
	}

	gated := boolOr(rule.RequiresApproval, defaultRequiresApproval)
	auto := boolOr(rule.AllowAutoApprove, defaultAllowAutoApprove)
	timeoutM := intOr(rule.TimeoutMinutes, defaultTimeoutMinutes)
	terminal := false
	switch {
	case gated && auto:
		// The audit trail keeps an auto-approved row.
		approvalID := models.NewApprovalID()
		if _, err := tx.Exec(ctx, `
			INSERT INTO approval (id, run_id, stage, status, requested_by,
			                      decision_note, decided_at, timeout_at)
			VALUES ($1,$2,$3,'approved',$4,'auto-approved by policy',now(),
			        now()+make_interval(mins => $5))`,
			approvalID, runID, stage, sd.StartedBy, timeoutM); err != nil {
			return err
		}
		if err := insertRunEventTx(ctx, tx, runID, models.RunEventApprovalRequest,
			map[string]any{"stage": stage, "auto": true}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE run SET status='succeeded', finished_at=now()
			WHERE id=$1 AND status='running'`, runID); err != nil {
			return err
		}
		terminal, err = s.advanceStageTx(ctx, tx, sd.ID, stage)
		if err != nil {
			return err
		}
	case gated:
		approvalID := models.NewApprovalID()
		if _, err := tx.Exec(ctx, `
			INSERT INTO approval (id, run_id, stage, status, requested_by, timeout_at)
			VALUES ($1,$2,$3,'pending',$4,now()+make_interval(mins => $5))`,
			approvalID, runID, stage, sd.StartedBy, timeoutM); err != nil {
			return err
		}
		if err := insertRunEventTx(ctx, tx, runID, models.RunEventApprovalRequest,
			map[string]any{"stage": stage, "approval_id": approvalID}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE run SET status='awaiting_approval' WHERE id=$1 AND status='running'`, runID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE seed SET status='awaiting_approval', updated_at=now()
			WHERE id=$1 AND status='running'`, sd.ID); err != nil {
			return err
		}
	default:
		if _, err := tx.Exec(ctx, `
			UPDATE run SET status='succeeded', finished_at=now()
			WHERE id=$1 AND status='running'`, runID); err != nil {
			return err
		}
		terminal, err = s.advanceStageTx(ctx, tx, sd.ID, stage)
		if err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if terminal {
		s.finishRoutineRunForSeed(ctx, sd.ID, models.SeedMerged)
	}
	return nil
}

// advanceStageTx is the transactional twin of advanceStage (used inside
// the applyRunResult result tx). It reports whether the seed became merged.
func (s *Service) advanceStageTx(ctx context.Context, tx pgx.Tx, seedID, stage string) (bool, error) {
	idx := stageIndex(stage)
	if idx < 0 {
		return false, fmt.Errorf("engine: unknown stage %q", stage)
	}
	if idx == len(models.Stages)-1 {
		tag, err := tx.Exec(ctx, `
			UPDATE seed SET status='merged', updated_at=now()
			WHERE id=$1 AND status='running'`, seedID)
		if err != nil {
			return false, err
		}
		return tag.RowsAffected() > 0, nil
	}
	if _, err := tx.Exec(ctx, `
		UPDATE seed SET current_stage=$2, updated_at=now()
		WHERE id=$1 AND status='running'`, seedID, models.Stages[idx+1]); err != nil {
		return false, err
	}
	return false, nil
}

// ---------- approval gates ----------

// driveGate applies the outcome of a seed's approval gate. done=true means
// the seed reached a stopping point this tick.
func (s *Service) driveGate(ctx context.Context, sd *models.Seed) (bool, error) {
	stage := ""
	if sd.CurrentStage != nil {
		stage = *sd.CurrentStage
	}
	if stage == "" {
		slog.Error("engine: awaiting_approval seed without a stage", "seed_id", sd.ID)
		return true, nil
	}
	runs, err := s.listStageRuns(ctx, sd.ID, stage)
	if err != nil {
		return true, err
	}
	if len(runs) == 0 || runs[0].Status != models.RunAwaitingApproval {
		// Anomaly (the gate tx is atomic): log loudly and wait.
		slog.Error("engine: awaiting_approval seed without a gated run",
			"seed_id", sd.ID, "stage", stage)
		return true, nil
	}
	ap, err := s.loadRunApproval(ctx, runs[0].ID)
	if err != nil {
		return true, err
	}
	if ap == nil {
		slog.Error("engine: gated run without an approval", "run_id", runs[0].ID)
		return true, nil
	}
	if ap.Status == models.ApprovalPending {
		return true, nil // waiting for the decision
	}
	// The outcome needs no stage rule (applyApprovalOutcome works off the
	// approval alone) — a seed whose policy became unresolvable meanwhile
	// (def deleted, no fallback) must still resolve its decided gate.
	return true, s.applyApprovalOutcome(ctx, sd, stage, ap)
}

// applyApprovalOutcome applies a decided approval to the run and seed.
func (s *Service) applyApprovalOutcome(ctx context.Context, sd *models.Seed, stage string, ap *models.Approval) error {
	runID := ap.RunID
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var seedStatus string
	err = tx.QueryRow(ctx, `SELECT status FROM seed WHERE id=$1 FOR UPDATE`, sd.ID).Scan(&seedStatus)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	if seedStatus != models.SeedAwaitingApproval {
		return nil // moved meanwhile (stop/close): the sweep resolves leftovers
	}
	switch ap.Status {
	case models.ApprovalApproved:
		if _, err := tx.Exec(ctx, `
			UPDATE run SET status='succeeded', finished_at=now()
			WHERE id=$1 AND status='awaiting_approval'`, runID); err != nil {
			return err
		}
		// Release the gate: the seed goes back to running so
		// advanceStageTx can move it to the next stage (or merge it).
		// The seed row is locked and verified awaiting_approval above.
		if _, err := tx.Exec(ctx, `
			UPDATE seed SET status='running', updated_at=now()
			WHERE id=$1 AND status='awaiting_approval'`, sd.ID); err != nil {
			return err
		}
		terminal, err := s.advanceStageTx(ctx, tx, sd.ID, stage)
		if err != nil {
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		if terminal {
			s.finishRoutineRunForSeed(ctx, sd.ID, models.SeedMerged)
		}
	case models.ApprovalDeclined, models.ApprovalTimeout:
		errMsg := "approval declined"
		if ap.Status == models.ApprovalTimeout {
			errMsg = "approval timed out"
		}
		if _, err := tx.Exec(ctx, `
			UPDATE run SET status='failed', finished_at=now()
			WHERE id=$1 AND status='awaiting_approval'`, runID); err != nil {
			return err
		}
		if err := insertRunEventTx(ctx, tx, runID, models.RunEventError,
			map[string]any{"error": errMsg}); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE seed SET status='failed', updated_at=now()
			WHERE id=$1 AND status='awaiting_approval'`, sd.ID)
		if err != nil {
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			s.finishRoutineRunForSeed(ctx, sd.ID, models.SeedFailed)
		}
	case models.ApprovalChangesRequested:
		errMsg := "changes requested"
		if ap.DecisionNote != nil && *ap.DecisionNote != "" {
			errMsg = "changes requested: " + *ap.DecisionNote
		}
		if _, err := tx.Exec(ctx, `
			UPDATE run SET status='failed', finished_at=now()
			WHERE id=$1 AND status='awaiting_approval'`, runID); err != nil {
			return err
		}
		if err := insertRunEventTx(ctx, tx, runID, models.RunEventError,
			map[string]any{"error": errMsg}); err != nil {
			return err
		}
		// The stage re-runs with the reviewer's note (next step of the
		// drive loop picks up the failed run).
		if _, err := tx.Exec(ctx, `
			UPDATE seed SET status='running', updated_at=now()
			WHERE id=$1 AND status='awaiting_approval'`, sd.ID); err != nil {
			return err
		}
		return tx.Commit(ctx)
	default:
		return fmt.Errorf("engine: unknown approval status %q", ap.Status)
	}
	return nil
}

// createGate opens a pending approval for a succeeded run (defensive path
// — see settleSucceededRun).
func (s *Service) createGate(ctx context.Context, sd *models.Seed, rule models.Policy, stage, runID string) error {
	timeoutM := intOr(rule.TimeoutMinutes, defaultTimeoutMinutes)
	approvalID := models.NewApprovalID()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var seedStatus string
	if err := tx.QueryRow(ctx, `SELECT status FROM seed WHERE id=$1 FOR UPDATE`, sd.ID).Scan(&seedStatus); err != nil {
		return err
	}
	if seedStatus != models.SeedRunning {
		return nil
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO approval (id, run_id, stage, status, requested_by, timeout_at)
		VALUES ($1,$2,$3,'pending',$4,now()+make_interval(mins => $5))`,
		approvalID, runID, stage, sd.StartedBy, timeoutM); err != nil {
		return err
	}
	if err := insertRunEventTx(ctx, tx, runID, models.RunEventApprovalRequest,
		map[string]any{"stage": stage, "approval_id": approvalID}); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE run SET status='awaiting_approval' WHERE id=$1 AND status='succeeded'`, runID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE seed SET status='awaiting_approval', updated_at=now()
		WHERE id=$1 AND status='running'`, sd.ID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// changesRequestedNote returns the decision note of a changes_requested
// approval on a run (nil when the run failed for another reason).
func (s *Service) changesRequestedNote(ctx context.Context, runID string) (*string, error) {
	var note *string
	err := s.pool.QueryRow(ctx, `
		SELECT decision_note FROM approval
		WHERE run_id=$1 AND status='changes_requested'
		ORDER BY id DESC LIMIT 1`, runID).Scan(&note)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return note, nil
}

// loadRunApproval returns the approval of a run (nil when the run has
// none — the ungated path).
func (s *Service) loadRunApproval(ctx context.Context, runID string) (*models.Approval, error) {
	var ap models.Approval
	err := s.pool.QueryRow(ctx, `
		SELECT id, run_id, stage, status, requested_by, decided_by, justification,
		       decision_note, decided_at, timeout_at
		FROM approval WHERE run_id=$1
		ORDER BY id DESC LIMIT 1`, runID).
		Scan(&ap.ID, &ap.RunID, &ap.Stage, &ap.Status, &ap.RequestedBy, &ap.DecidedBy,
			&ap.Justification, &ap.DecisionNote, &ap.DecidedAt, &ap.TimeoutAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &ap, nil
}

// ---------- approval timeout sweep ----------

// sweepApprovalTimeouts resolves pending approvals that expired or whose
// seed is no longer active (crash-window backstop; StopSeed/CloseSeed
// resolve them eagerly). The engine's resume pass applies the outcomes
// (timeout declines, per the plan's "configurable: decline").
func (s *Service) sweepApprovalTimeouts(ctx context.Context) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `
		UPDATE approval SET status='timeout', decided_at=now(),
		    decision_note=COALESCE(decision_note, 'approval timed out')
		WHERE status='pending'
		  AND (timeout_at < now()
		       OR run_id IN (SELECT r.id FROM run r JOIN seed sd ON sd.id=r.seed_id
	                          WHERE sd.status NOT IN ('running','awaiting_approval')))
		RETURNING id, run_id`)
	if err != nil {
		return err
	}
	type swept struct{ id, runID string }
	var out []swept
	for rows.Next() {
		var v swept
		if err := rows.Scan(&v.id, &v.runID); err != nil {
			rows.Close()
			return err
		}
		out = append(out, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, v := range out {
		if err := insertRunEventTx(ctx, tx, v.runID, models.RunEventApprovalDecision,
			map[string]any{"decision": models.ApprovalTimeout, "auto": true}); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// ---------- run deadline sweep ----------

// sweepRunTimeouts times out live runs whose deadline passed — the
// safety net for a runner that stalled or died (the mock resolves in
// the same tick, so this fires for real runners and crash orphans).
// The conditional UPDATE is the per-row claim between replicas: a
// concurrent sweeper blocks on the row lock, then sees status='timeout'
// and skips it. The seed side (retry/block) is left to driveStage's
// default branch, which already handles 'timeout' runs.
//
// output=NULL follows the run.output invariant (see applyRunResult):
// the sweep runs BEFORE the drive pass each tick and cannot scan what
// a pod reported, so a timed-out run's output is un-scanned by
// definition — fail-closed. The partial artifact was never validated;
// diagnostics live in run_event and the retry replaces the run.
func (s *Service) sweepRunTimeouts(ctx context.Context) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// NULL deadline (rows from before migration 0009) is never swept:
	// only engine-inserted runs carry one.
	rows, err := tx.Query(ctx, `
		UPDATE run SET status='timeout', finished_at=now(), output=NULL
		WHERE status IN ('pending','preparing','running')
		  AND deadline IS NOT NULL AND deadline < now()
		RETURNING id`)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if err := insertRunEventTx(ctx, tx, id, models.RunEventError,
			map[string]any{"error": "run deadline exceeded"}); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// ---------- policy resolution ----------

// stageRules resolves the five effective stage rules of a seed's policy
// definition (project overrides applied).
func (s *Service) stageRules(ctx context.Context, sd *models.Seed) (map[string]models.Policy, error) {
	defID := sd.PolicyDefinitionID
	if defID == nil {
		// Seeds resolve a definition at creation; NULL here means the
		// definition was deleted (FK SET NULL). Fall back to the
		// workspace resolution before giving up.
		var wsID string
		err := s.pool.QueryRow(ctx, `SELECT workspace_id FROM project WHERE id=$1`, sd.ProjectID).Scan(&wsID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, org.ErrNotFoundf("project not found")
			}
			return nil, err
		}
		resolved, err := s.resolveSeedPolicyDef(ctx, wsID, nil)
		if err != nil {
			return nil, err
		}
		defID = resolved
	}
	resolved, err := s.ResolveStages(ctx, *defID, &sd.ProjectID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]models.Policy, len(resolved))
	for _, r := range resolved {
		out[r.Stage] = r.Rule
	}
	return out, nil
}

// ---------- run bookkeeping ----------

type runBrief struct {
	ID      string
	Stage   string
	Attempt int
	Status  string
}

// listStageRuns lists a seed's runs of one stage, newest attempt first.
func (s *Service) listStageRuns(ctx context.Context, seedID, stage string) ([]runBrief, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, stage, attempt, status FROM run
		WHERE seed_id=$1 AND stage=$2 ORDER BY attempt DESC, id DESC`, seedID, stage)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []runBrief{}
	for rows.Next() {
		var r runBrief
		if err := rows.Scan(&r.ID, &r.Stage, &r.Attempt, &r.Status); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// stageAttemptCount counts the live attempts of a stage (runs stopped by
// a maintainer retry are excluded, so the budget restarts after a retry).
func (s *Service) stageAttemptCount(ctx context.Context, seedID, stage string) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `
		SELECT count(*) FROM run
		WHERE seed_id=$1 AND stage=$2 AND status <> 'stopped'`, seedID, stage).Scan(&n)
	return n, err
}

func (s *Service) stageAttemptCountTx(ctx context.Context, tx pgx.Tx, seedID, stage string) (int, error) {
	var n int
	err := tx.QueryRow(ctx, `
		SELECT count(*) FROM run
		WHERE seed_id=$1 AND stage=$2 AND status <> 'stopped'`, seedID, stage).Scan(&n)
	return n, err
}

func insertRunEventTx(ctx context.Context, tx pgx.Tx, runID, kind string, payload map[string]any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO run_event (run_id, kind, payload) VALUES ($1,$2,$3::jsonb)`,
		runID, kind, data)
	return err
}

// ---------- artifact validation ----------

// artifactRequired lists the required non-empty string keys per stage
// (MVP schemas; S5/S7 enrich execute/merge with PR references from the
// delivery provider).
var artifactRequired = map[string][]string{
	models.StageIdeate:  {"specification_md"},
	models.StagePlan:    {"plan_md"},
	models.StageExecute: {"summary"},
	models.StageReview:  {"summary"},
	models.StageMerge:   {"summary"},
}

// validateArtifact checks a stage output against its schema.
func validateArtifact(stage string, out map[string]any) error {
	keys, ok := artifactRequired[stage]
	if !ok {
		return fmt.Errorf("no artifact schema for stage %q", stage)
	}
	if out == nil {
		return fmt.Errorf("stage %s produced no artifact", stage)
	}
	for _, k := range keys {
		v, ok := out[k]
		if !ok {
			return fmt.Errorf("artifact missing %q", k)
		}
		str, ok := v.(string)
		if !ok || strings.TrimSpace(str) == "" {
			return fmt.Errorf("artifact %q must be a non-empty string", k)
		}
	}
	return nil
}

// ---------- maintainer retry ----------

// RetrySeed resumes a blocked seed at its current stage (maintainer, via
// the handler). The stage's failed runs are marked stopped (superseded) so
// the attempt budget restarts; attempt numbering stays monotonic. The
// seed's routine run already ended when the seed blocked — a retry does
// not revive it (the next cron fire starts a fresh run).
func (s *Service) RetrySeed(ctx context.Context, seedID, projectID string) (*models.Seed, error) {
	d, err := s.LoadSeedForProject(ctx, seedID, projectID)
	if err != nil {
		return nil, err
	}
	if d.Status != models.SeedBlocked {
		return nil, org.ErrConflictf("seed is %s, cannot retry", d.Status)
	}
	stage := models.StageIdeate
	if d.CurrentStage != nil && *d.CurrentStage != "" {
		stage = *d.CurrentStage
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Supersede the stage's failed AND timed-out runs (the attempt
	// budget restarts — stopped runs are excluded from the count); the
	// timeline records why.
	rows, err := tx.Query(ctx, `
		UPDATE run SET status='stopped', finished_at=now()
		WHERE seed_id=$1 AND stage=$2 AND status IN ('failed','timeout') RETURNING id`, d.ID, stage)
	if err != nil {
		return nil, err
	}
	var superseded []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		superseded = append(superseded, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	for _, id := range superseded {
		if err := insertRunEventTx(ctx, tx, id, models.RunEventError,
			map[string]any{"error": "superseded by maintainer retry"}); err != nil {
			return nil, err
		}
	}
	tag, err := tx.Exec(ctx, `
		UPDATE seed SET status='running', blocked_reason=NULL, updated_at=now()
		WHERE id=$1 AND status='blocked'`, d.ID)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, org.ErrConflictf("seed is no longer blocked")
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.loadSeedByID(ctx, d.ID)
}
