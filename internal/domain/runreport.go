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
	"github.com/Qatr-io/pacwai/internal/secretscan"
)

// scanEventPayload applies the secret table to a pod-reported event
// payload (S8 review M-1). The timeline read surface (GET
// /runs/{id}/events) serves these payloads to every project viewer, and
// the pod's ONLY credential is the run-scoped GSA token in its env — a
// chatty agent that dumps its environment would otherwise persist that
// token into run_event and hand it to the console. Every string at any
// depth (object keys included) is scanned; a finding rejects the event
// with the redacted ScanError message (422 via writeErr).
//
// Fail-closed on the LINE, not the run: a secret-carrying artifact diff
// fails the stage (scanRunArtifact), but a log line must never be able
// to — the rejected entry is simply not stored, the pod keeps running
// (its report gets a 422; the stub swallows it, the real agent decides
// in S7). Pure function: no DB, no pool.
func scanEventPayload(payload map[string]any) error {
	var findings []secretscan.Finding
	var walk func(v any)
	walk = func(v any) {
		switch t := v.(type) {
		case string:
			findings = append(findings, secretscan.ScanText(t)...)
		case map[string]any:
			for k, x := range t {
				findings = append(findings, secretscan.ScanText(k)...)
				walk(x)
			}
		case []any:
			for _, x := range t {
				walk(x)
			}
		}
	}
	walk(payload)
	if len(findings) > 0 {
		return org.ErrInvalidf("event payload rejected: %s",
			(&secretscan.ScanError{Findings: findings}).Error())
	}
	return nil
}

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
//
// The payload is secret-scanned before insert (scanEventPayload): this
// write path predates the S8 timeline read surface, which made untrusted
// pod content API-readable — the scan closes the leak at the source.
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
	if err := scanEventPayload(payload); err != nil {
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
