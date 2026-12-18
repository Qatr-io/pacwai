// S5-c1 run-row view for the K8s runner: the four persistence calls the
// runner makes (namespace naming input, pod coordinates, reported
// artifact). They live on domain.Service because the run row is domain-
// owned; the runner consumes them through the small runner.RunStore
// interface, so the dependency points at the contract, not the package.
package domain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/Qatr-io/pacwai/internal/org"
	"github.com/Qatr-io/pacwai/internal/runner"
)

// Compile-time assertion: main.go injects *Service as the K8s runner's
// RunStore; this fails the build the moment the contract drifts.
var _ runner.RunStore = (*Service)(nil)

// GetRunWorkspaceSlug resolves the run's workspace slug (run → seed →
// project → workspace) — the input the K8s runner namespaces on.
func (s *Service) GetRunWorkspaceSlug(ctx context.Context, runID string) (string, error) {
	var slug string
	err := s.pool.QueryRow(ctx, `
		SELECT w.slug FROM run r
		JOIN seed sd    ON r.seed_id = sd.id
		JOIN project p  ON sd.project_id = p.id
		JOIN workspace w ON p.workspace_id = w.id
		WHERE r.id=$1`, runID).Scan(&slug)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", org.ErrNotFoundf("run not found")
		}
		return "", err
	}
	return slug, nil
}

// SetRunPod records the pod coordinates on the run row — the restart
// contract: everything Poll needs survives a control-plane restart here.
func (s *Service) SetRunPod(ctx context.Context, runID, namespace, pod string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE run SET k8s_namespace=$2, k8s_pod=$3 WHERE id=$1`,
		runID, namespace, pod)
	return err
}

// GetRunPod reads the pod coordinates back. NULL columns (a run the K8s
// runner never started — e.g. a mock-mode row) are a conflict, not a
// not-found: the row exists, the coordinates simply were not recorded.
func (s *Service) GetRunPod(ctx context.Context, runID string) (string, string, error) {
	var namespace, pod *string
	err := s.pool.QueryRow(ctx, `
		SELECT k8s_namespace, k8s_pod FROM run WHERE id=$1`, runID).
		Scan(&namespace, &pod)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", org.ErrNotFoundf("run not found")
		}
		return "", "", err
	}
	if namespace == nil || pod == nil {
		return "", "", org.ErrConflictf("run %q has no pod recorded", runID)
	}
	return *namespace, *pod, nil
}

// GetRunOutput reads the artifact stored on the run (run.output, written
// by ReportRunArtifact through the pod's GSA path and re-written
// idempotently by the engine's success path). A NULL column — the pod
// succeeded without reporting — yields (nil, nil): the engine's
// validateArtifact is what fails such a run.
func (s *Service) GetRunOutput(ctx context.Context, runID string) (map[string]any, error) {
	var data []byte
	err := s.pool.QueryRow(ctx, `SELECT output FROM run WHERE id=$1`, runID).Scan(&data)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("run not found")
		}
		return nil, err
	}
	if data == nil {
		return nil, nil
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("decode output of run %q: %w", runID, err)
	}
	return out, nil
}
