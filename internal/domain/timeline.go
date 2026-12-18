// M2 S8 timeline reads: the run/event/approval history behind the seed
// console page. Read-only views over the execution tables (0004) — the
// engine owns the writes (S2/S3/S4), this file only shapes them for the
// API. Scope enforcement lives in the handlers (projectScope/seedScope);
// the run-scoped reads take the seed id alongside the run id so a run id
// from another seed 404s instead of leaking another project's timeline.
package domain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// ListSeedRuns returns a seed's runs in timeline order (oldest first;
// within a stage the attempts ascend). output rides along: the run.output
// invariant (S5-c2) means only scan-validated succeeded runs carry one,
// so the console renders artefacts without a second query per run — a
// failed run's diagnostics live in its run_event error channel instead.
func (s *Service) ListSeedRuns(ctx context.Context, seedID string) ([]models.Run, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, seed_id, stage, attempt, status, k8s_namespace, k8s_pod, model,
		       agent_id, started_at, finished_at, output, created_at
		FROM run WHERE seed_id=$1
		ORDER BY created_at, id`, seedID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []models.Run{}
	for rows.Next() {
		var (
			r    models.Run
			data []byte
		)
		if err := rows.Scan(&r.ID, &r.SeedID, &r.Stage, &r.Attempt, &r.Status,
			&r.K8sNamespace, &r.K8sPod, &r.Model, &r.AgentID, &r.StartedAt,
			&r.FinishedAt, &data, &r.CreatedAt); err != nil {
			return nil, err
		}
		if data != nil {
			if err := json.Unmarshal(data, &r.Output); err != nil {
				return nil, fmt.Errorf("decode output of run %q: %w", r.ID, err)
			}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// EnsureRunInSeed 404s when the run is unknown or belongs to another
// seed — the timeline endpoints take both ids so the project scope check
// never has to trust the run id alone (same contract as the run-report
// path's explicit run lookup).
func (s *Service) EnsureRunInSeed(ctx context.Context, seedID, runID string) error {
	var one int
	err := s.pool.QueryRow(ctx,
		`SELECT 1 FROM run WHERE id=$1 AND seed_id=$2`, runID, seedID).Scan(&one)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return org.ErrNotFoundf("run not found")
		}
		return err
	}
	return nil
}

// ListRunEvents returns a run's event timeline in append order (the id
// bigserial is the tick order), keyset-paginated (S8 review M-2): rows
// with id > after, ascending, capped at limit rows. The write path is
// deliberately unthrottled (a pod may append until its token expires),
// so the read must bound its result set — the house precedent caps list
// reads too (ListWSApprovals LIMIT 100). after=0 starts at the beginning;
// callers page with the last id they saw. payload is surfaced as parsed
// JSON — the kinds carry heterogeneous shapes (log/stage_output:
// {message}, error: {error}, artifact: the artefact map, approval_*:
// decision fields).
func (s *Service) ListRunEvents(ctx context.Context, runID string, after int64, limit int) ([]models.RunEvent, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, run_id, kind, payload, created_at
		FROM run_event WHERE run_id=$1 AND id>$2
		ORDER BY id LIMIT $3`, runID, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []models.RunEvent{}
	for rows.Next() {
		var (
			e    models.RunEvent
			data []byte
		)
		if err := rows.Scan(&e.ID, &e.RunID, &e.Kind, &data, &e.CreatedAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &e.Payload); err != nil {
			return nil, fmt.Errorf("decode payload of event %d: %w", e.ID, err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ListRunApprovals returns the approvals opened on a run (gate history:
// at most one per stage attempt). The approval table has no created_at —
// timeout_at is creation-ordered (created + the rule's timeout) and the
// id breaks ties.
//
// justification rides along on the full model, but note the asymmetry
// with the workspace list (ApprovalView deliberately omits it): the
// column is never written today (every INSERT omits it), so it is always
// NULL — decide once, together, when a writer appears.
func (s *Service) ListRunApprovals(ctx context.Context, runID string) ([]models.Approval, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, run_id, stage, status, requested_by, decided_by, justification,
		       decision_note, decided_at, timeout_at
		FROM approval WHERE run_id=$1
		ORDER BY timeout_at, id`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []models.Approval{}
	for rows.Next() {
		var a models.Approval
		if err := rows.Scan(&a.ID, &a.RunID, &a.Stage, &a.Status, &a.RequestedBy,
			&a.DecidedBy, &a.Justification, &a.DecisionNote, &a.DecidedAt, &a.TimeoutAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
