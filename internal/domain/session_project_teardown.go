// The project-deletion teardown of session pods and storage leases (plan
// "Sessions VS Code — PVC persistant et clonage multi-dépôts", §2
// "Verrou persisté et cycle de vie", project-deletion rule:
// "Suppression de projet : les pods persistants sont arrêtés et leur
// disparition confirmée avant le cascade DB ; en cas d'échec, la
// suppression du projet est interrompue. Les coordonnées des pods
// persistants et des leases sont réunies et dédupliquées, puis les leases
// du projet sont explicitement nettoyés après confirmation. Les pods
// éphémères sans lease conservent leur arrêt best-effort historique : une
// erreur est journalisée sans bloquer la suppression. Les PVC restent
// conservés.").
//
// TWO records name a project's pods and BOTH are read before the cascade:
//
//   - the agent_session rows carry the pod coordinates the lifecycle
//     recorded (the legacy source);
//   - the session_storage_lease rows carry the deterministic
//     crash-recovery coordinates — a session whose row was never updated
//     (crash between lease acquisition and the row write) has exactly one
//     durable record of its pod: the lease (plan §2).
//
// Their union is deduplicated by (namespace, pod): a persistent session in
// its normal state is named by BOTH records, and asking the runner twice
// for the same pod would be pure noise on the one path that decides whether
// a volume may be re-attached.
//
// The gating rule (plan §2, scoped by the @check ruling): a coordinate is
// GATED when it is recorded on a persistent session or on a lease row —
// that pod holds the pair's RWO volume, so its disappearance MUST be
// confirmed before the project cascade, otherwise the deletion aborts with
// the project row, the session rows (the coordinates' other record) and the
// lease row all retained so a retry can finish the job. A row-only
// EPHEMERAL coordinate keeps the historical best-effort behaviour: the stop
// is still attempted with the recorded coordinates, its error is logged and
// the deletion proceeds.
//
// "Confirmed absent" is the existing StopSession contract (see
// session_storage.go): nil means the pod is gone, ANY error means absence
// is unconfirmed (runner.ErrSessionPodBusy is the canonical still-present
// signal). The SessionRunner interface has NO PVC seam at all, so PVC
// retention is structural on this path: nothing below deletes a claim.
package domain

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"

	"github.com/Qatr-io/pacwai/internal/org"
)

// projectSessionPod is one (namespace, pod) pair a project's rows name,
// with the gating decision the runner pass needs.
type projectSessionPod struct {
	namespace string
	pod       string
	// gated marks a coordinate whose pod absence MUST be confirmed before
	// the cascade: it is recorded on a persistent session or on a
	// session_storage_lease row.
	gated bool
}

// key is the dedupe identity of the pair. The NUL separator cannot occur in
// a Kubernetes namespace or pod name, so two distinct pairs can never share
// a key.
func (p projectSessionPod) key() string { return p.namespace + "\x00" + p.pod }

// stopProjectSessionPods stops every pod the project's rows name, BEFORE any
// project, session or lease mutation (plan §2). It never deletes a PVC —
// the runner has no such seam and the claim must outlive the project.
//
// Every coordinate is read and closed up-front so no result set is held open
// while the runner is called. A query or scan failure fails CLOSED: the
// the coordinates are unknown, so the cascade must not run (an aborted
// deletion is retryable, a cascade is not). Gated failures are collected —
// every gated pod is still attempted, so one stuck pod does not hide the
// others — and the FIRST one aborts the whole deletion once the pass is over;
// ephemeral failures are logged and skipped.
//
// The returned set holds the pair keys of the GATED coordinates whose pod
// absence was CONFIRMED by this pass (StopSession nil). The final transaction
// rechecks the state still named by the project's rows/leases against it
// (subset rule): a confirmed-gone coordinate may still be named by the
// retained rows/lease without blocking the deletion, while anything that
// appeared or changed between the passes did not.
func (s *Service) stopProjectSessionPods(ctx context.Context, projectID string) (map[string]bool, error) {
	coords, err := s.projectSessionPodCoordinates(ctx, projectID)
	if err != nil {
		return nil, err
	}
	confirmedGone := map[string]bool{}
	if len(coords) == 0 {
		return confirmedGone, nil
	}
	// No runner wired = no way to confirm any pod gone: fail closed rather
	// than cascade past pods this process cannot even address (the old
	// best-effort helper would have nil-dereferenced here).
	if s.sessionRunner == nil {
		return nil, fmt.Errorf("stop project session pods: no session runner is wired — the %d pod coordinate(s) recorded for project %s cannot be confirmed gone", len(coords), projectID)
	}

	var failed []error
	for _, c := range coords {
		if serr := s.sessionRunner.StopSession(ctx, c.namespace, c.pod); serr != nil {
			if c.gated {
				slog.Error("sessions: persistent/lease-backed pod teardown before project delete is unconfirmed",
					"project_id", projectID, "namespace", c.namespace, "pod", c.pod, "err", serr)
				failed = append(failed, fmt.Errorf("%s/%s: %w", c.namespace, c.pod, serr))
				continue
			}
			// Legacy best-effort (plan §2): logged, never blocking.
			slog.Error("sessions: best-effort pod teardown before project delete failed",
				"project_id", projectID, "namespace", c.namespace, "pod", c.pod, "err", serr)
			continue
		}
		if c.gated {
			confirmedGone[c.key()] = true
		}
		slog.Debug("sessions: pod teardown before project delete confirmed",
			"project_id", projectID, "namespace", c.namespace, "pod", c.pod, "gated", c.gated)
	}
	if len(failed) > 0 {
		// Single-line error for the API surface; every failure above is
		// logged. Nothing was mutated, so the retained rows ARE the retry
		// record (the lease coordinates make the retained PVC recoverable).
		return nil, org.ErrConflictf("stop project session pods: %d persistent/lease-backed pod(s) of project %s could not be confirmed gone (%v) — the project, its session rows and its storage leases are retained so the teardown can be retried",
			len(failed), projectID, failed[0])
	}
	return confirmedGone, nil
}

// projectSessionPodCoordinates returns the union of the project's row and
// lease pod coordinates, deduplicated by (namespace, pod). A pair named by
// both records is gated (a lease-backed pod is gated even when its session
// row is ephemeral — the lease is the pair's mutex and its pod holds the
// volume).
func (s *Service) projectSessionPodCoordinates(ctx context.Context, projectID string) ([]projectSessionPod, error) {
	rowCoords, err := s.sessionRowPodCoordinates(ctx, projectID)
	if err != nil {
		return nil, err
	}
	leaseCoords, err := s.leasePodCoordinates(ctx, projectID)
	if err != nil {
		return nil, err
	}
	out := make([]projectSessionPod, 0, len(rowCoords)+len(leaseCoords))
	index := make(map[string]int, len(rowCoords)+len(leaseCoords))
	add := func(c projectSessionPod) {
		if c.namespace == "" || c.pod == "" {
			// Nothing addressable: a lease acquired but not yet answered by
			// the runner carries empty coordinates (plan §2 crash window).
			return
		}
		if i, ok := index[c.key()]; ok {
			out[i].gated = out[i].gated || c.gated
			return
		}
		index[c.key()] = len(out)
		out = append(out, c)
	}
	for _, c := range rowCoords {
		add(c)
	}
	for _, c := range leaseCoords {
		add(c)
	}
	return out, nil
}

// sessionRowPodCoordinates reads the pod coordinates recorded on the
// project's agent_session rows, each gated by the row's own
// persistent_storage flag. Rows without both coordinates are skipped (a
// session that never started). A scan error fails closed: the caller cannot
// know whether a pod is named behind the unreadable row.
func (s *Service) sessionRowPodCoordinates(ctx context.Context, projectID string) ([]projectSessionPod, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT k8s_namespace, k8s_pod, persistent_storage
		FROM agent_session
		WHERE project_id=$1
		ORDER BY id`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list project session pod coordinates: %w", err)
	}
	defer rows.Close()
	out := []projectSessionPod{}
	for rows.Next() {
		var ns, pod *string
		var persistent bool
		if err := rows.Scan(&ns, &pod, &persistent); err != nil {
			return nil, fmt.Errorf("scan project session pod coordinates: %w", err)
		}
		if ns == nil || pod == nil {
			continue
		}
		out = append(out, projectSessionPod{namespace: *ns, pod: *pod, gated: persistent})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate project session pod coordinates: %w", err)
	}
	return out, nil
}

// leasePodCoordinates reads EVERY session_storage_lease coordinate of the
// project — all users, since the pair's mutex is per (user, project) and a
// project deletion must not leave another user's pod running. Lease
// coordinates are always gated: the lease outlives the session row and its
// pod holds the pair's volume.
func (s *Service) leasePodCoordinates(ctx context.Context, projectID string) ([]projectSessionPod, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT namespace, pod
		FROM session_storage_lease
		WHERE project_id=$1
		ORDER BY user_id`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list project session storage lease coordinates: %w", err)
	}
	defer rows.Close()
	out := []projectSessionPod{}
	for rows.Next() {
		var ns, pod string
		if err := rows.Scan(&ns, &pod); err != nil {
			return nil, fmt.Errorf("scan project session storage lease coordinates: %w", err)
		}
		out = append(out, projectSessionPod{namespace: ns, pod: pod, gated: true})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate project session storage lease coordinates: %w", err)
	}
	return out, nil
}

// deleteProjectWithLeaseCleanup removes the project row — the FK cascade
// takes its agent_session rows with it — and explicitly releases the
// project's session_storage_lease rows, in ONE transaction.
//
// The lease table carries NO foreign keys by design (migration 0017:
// release is an ordered, confirmed operation, never a cascade side effect),
// so the cleanup is explicit and scoped to project_id — every user, and
// only that project: another project's lease for the same user survives.
// Sharing the transaction with the DELETE is what makes the pair atomic: a
// not-found project rolls back and keeps its leases, and a failed delete
// never half-cleans them.
//
// The transaction opens by locking the project row (FOR UPDATE) — the
// complement to the start side's pair-lock → project FOR SHARE ordering.
// Every concurrent persistent acquisition either committed before this lock
// (its fresh lease is rechecked below) or waits for this transaction (after
// the commit its FOR SHARE finds no project row and 404s). The delete side
// never takes the pair advisory lock and never calls the runner inside its
// transaction. The start side may hold project FOR SHARE during its bounded
// recovery stop; sessionStorageLeaseTxWindow bounds that wait, but does not
// eliminate delete-side blocking.
//
// confirmedGone holds the pair keys of the GATED coordinates the stop pass
// confirmed absent. Two rechecks guard the cascade (both in DB time):
//
//   - an UNEXPIRED lease with empty coordinates means a start is in flight
//     between acquisition and the runner's response (the start window is
//     bounded below the TTL): deleting now would cascade the session row
//     out from under it — abort retryably;
//   - SUBSET rule: every gated coordinate still named by the project's
//     leases or persistent session rows must be in confirmedGone. Anything
//     that appeared or changed between the passes (a start progressed) was
//     never confirmed — abort retryably. Removals are safe (a stopped
//     session cleared its coordinates), and a confirmed-gone coordinate may
//     still be named by the retained rows without blocking. Ephemeral
//     coordinates stay outside the rule (best-effort semantics).
func (s *Service) deleteProjectWithLeaseCleanup(ctx context.Context, projectID string, confirmedGone map[string]bool) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin project delete: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var projectAlive int
	if err := tx.QueryRow(ctx, `SELECT 1 FROM project WHERE id=$1 FOR UPDATE`, projectID).Scan(&projectAlive); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return org.ErrNotFoundf("project not found")
		}
		return fmt.Errorf("lock project row for delete: %w", err)
	}

	// In-flight start guard: an unexpired lease without both pod coordinates.
	var inFlight int
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FROM session_storage_lease
		WHERE project_id=$1 AND (namespace='' OR pod='') AND expires_at > now()`,
		projectID).Scan(&inFlight); err != nil {
		return fmt.Errorf("recheck in-flight storage leases: %w", err)
	}
	if inFlight > 0 {
		return org.ErrConflictf("a persistent session start is in flight for project %s (an unexpired storage lease carries no pod coordinates yet) — the deletion is aborted and retried once the start settles or its lease is reclaimed", projectID)
	}

	// Subset recheck of the gated coordinates still named at this moment.
	rows, err := tx.Query(ctx, `
		SELECT namespace, pod FROM session_storage_lease
		WHERE project_id=$1 AND namespace<>'' AND pod<>''
		UNION
		SELECT k8s_namespace, k8s_pod FROM agent_session
		WHERE project_id=$1 AND persistent_storage AND k8s_namespace IS NOT NULL AND k8s_pod IS NOT NULL`,
		projectID)
	if err != nil {
		return fmt.Errorf("recheck gated pod coordinates: %w", err)
	}
	var unexpected string
	for rows.Next() {
		var ns, pod string
		if err := rows.Scan(&ns, &pod); err != nil {
			rows.Close()
			return fmt.Errorf("scan rechecked pod coordinate: %w", err)
		}
		if !confirmedGone[projectSessionPod{namespace: ns, pod: pod}.key()] {
			unexpected = ns + "/" + pod
			break
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate rechecked pod coordinates: %w", err)
	}
	rows.Close()
	if unexpected != "" {
		return org.ErrConflictf("pod coordinate %s of project %s appeared or changed after the stop pass and was never confirmed gone — the deletion is aborted and the project, its session rows and its storage leases are retained so the teardown can be retried",
			unexpected, projectID)
	}

	tag, err := tx.Exec(ctx, `DELETE FROM project WHERE id=$1`, projectID)
	if err != nil {
		return fmt.Errorf("delete project: %w", err)
	}
	if tag.RowsAffected() == 0 {
		// Unreachable after the FOR UPDATE above found the row; kept so a
		// concurrent delete can never half-clean (the rollback keeps the
		// lease rows intact).
		return org.ErrNotFoundf("project not found")
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM session_storage_lease WHERE project_id=$1`, projectID); err != nil {
		return fmt.Errorf("clean up project session storage leases: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit project delete: %w", err)
	}
	return nil
}
