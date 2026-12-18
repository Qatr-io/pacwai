// S5-b' report path: the timeline and artifact writes the sandboxed agent
// pod makes through the internal endpoints (design §6 — the pod holds only
// a run-scoped GSA token). Kind validation is the handler's job; the engine
// remains the writer of record for stage artifacts.
package domain

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/Qatr-io/pacwai/internal/org"
)

// ReportRunEvent appends one timeline entry to a run — the S5-b' report
// path used by the agent pod (internal endpoints, GSA-scoped).
//
// Deliberately NOT status-guarded, unlike ReportRunArtifact (which only
// writes runs still 'running'): a pod whose run was stopped or already
// resolved may keep appending log/stage_output entries until its token
// expires (deadline + 5m). That is intentional — post-stop logs are
// diagnostically useful for exactly the stop scenario, the window is
// bounded by the token TTL, events cannot alter run state (output/status
// are guarded elsewhere), and the pod's kind allowlist excludes every
// engine-owned kind, so the timeline stays trustworthy.
func (s *Service) ReportRunEvent(ctx context.Context, runID, kind string, payload map[string]any) error {
	// Existence check first: the FK would also reject an unknown run, but
	// an explicit 404 beats an FK-violation 500.
	var one int
	err := s.pool.QueryRow(ctx, `SELECT 1 FROM run WHERE id=$1`, runID).Scan(&one)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return org.ErrNotFoundf("run not found")
		}
		return err
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO run_event (run_id, kind, payload) VALUES ($1,$2,$3::jsonb)`,
		runID, kind, data)
	return err
}

// ReportRunArtifact stores the pod-reported artifact on a live run. The
// engine's success path rewrites the same value (idempotent); the status
// guard rejects writes to runs a human stopped or that already resolved.
func (s *Service) ReportRunArtifact(ctx context.Context, runID string, out map[string]any) error {
	data, err := json.Marshal(out)
	if err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE run SET output=$2 WHERE id=$1 AND status='running'`, runID, data)
	if err != nil {
		return err
	}
	if tag.RowsAffected() > 0 {
		return nil
	}
	// No row updated: distinguish a missing run from one that is simply no
	// longer running.
	var status string
	err = s.pool.QueryRow(ctx, `SELECT status FROM run WHERE id=$1`, runID).Scan(&status)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return org.ErrNotFoundf("run not found")
		}
		return err
	}
	return org.ErrConflictf("run is not running (status %s)", status)
}
