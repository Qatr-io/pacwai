// The persistent-session storage lease and size-resolution helpers (plan
// "Sessions VS Code — PVC persistant et clonage multi-dépôts", §1-§2;
// migration 0017).
//
// One RWO volume per (user, project) pair means exactly ONE session may
// drive the pair's workspace at a time. The session_storage_lease row IS
// that mutex: acquired atomically in PostgreSQL BEFORE the runner is called
// (a second start for the pair is a 409 while the lease is held), released
// only AFTER the pod's disappearance is confirmed (stop/delete/start-failure),
// and never cascaded (the table carries no foreign keys by design).
//
// The SessionRunner interface has NO pod-existence or PVC-read seam (the
// fakes in the suites implement exactly StartSession/StopSession/
// SessionTarget), so the lifecycle encodes "the pod is gone" through the
// existing StopSession contract: nil means the pod is gone (the interface is
// idempotent against a missing pod), ANY error means the pod may still be
// attached. Every check below is conservative in that direction; the exact
// remaining integration gaps are documented at their use sites and reported
// with the slice — they are NOT faked away here.
package domain

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

const (
	// sessionStorageLeaseTTL is the proposed lease lifetime (plan §2: 5
	// minutes). It bounds the startup window, not the session's life: the
	// lease is released explicitly after a confirmed pod teardown, and an
	// expired lease is only reclaimable after the old pod is dealt with (see
	// acquireSessionStorageLease).
	sessionStorageLeaseTTL = 5 * time.Minute

	// sessionStartWindow bounds the runner call, lease stamp and completion
	// UPDATE for a persistent start; all three use this context. It is
	// deliberately LONGER than the k8s runner's own per-pod wait backstop
	// (runner.sessionPodWaitBackstop = 2m) so typed runner errors still win,
	// and SHORTER than the lease TTL so a slow post-runner write cannot
	// silently outlive the startup window (plan §2).
	sessionStartWindow = 3 * time.Minute

	// sessionPodTeardownWindow bounds the takeover's stop-and-confirm wait.
	// A slower RWO detach is retried with the lease retained; it is never
	// treated as confirmed absent. The outer transaction window below also
	// bounds pool acquisition and every database waiter.
	sessionPodTeardownWindow = 30 * time.Second

	// sessionStorageLeaseTxWindow bounds the complete recovery transaction,
	// including pool acquisition and advisory/row/lease waits. In particular,
	// queued starts must not retain pgxpool connections for the runner's full
	// backstop while a Terminating pod blocks the pair.
	sessionStorageLeaseTxWindow = 35 * time.Second

	// sessionStorageLeaseReleaseTimeout bounds best-effort lease cleanup after
	// a start failure. The context is detached from the client so a disconnect
	// cannot strand the pair's mutex until its TTL.
	sessionStorageLeaseReleaseTimeout = 10 * time.Second
)

// sessionStorageLease is one session_storage_lease row: the pair's mutex
// plus the deterministic crash-recovery coordinates (session_id is always
// set; namespace/pod are ” until the runner returns them — the window
// between acquisition and the runner response is the crash window plan §2
// covers).
type sessionStorageLease struct {
	SessionID string
	Namespace string
	Pod       string
	ExpiresAt time.Time
}

const sessionStorageLeaseColumns = `session_id, namespace, pod, expires_at`

// acquireSessionStorageLease takes the pair's mutex for sessionID BEFORE
// the runner is called (plan §2: atomic acquisition, 409 while held). It
// returns the expiry written by this acquisition, which is the generation
// marker used by guarded releases: a late release cannot delete a newer lease
// for the same user/project/session pair.
//
//   - no lease row        → insert it (empty pod coordinates until the
//     runner responds; the session row carries them from then on);
//   - active lease        → org conflict 409 (the mutex is the mutex);
//   - EXPIRED lease       → takeover only after the obsolete owner is fenced
//     and the old pod's absence is confirmed through StopSession. A stop
//     failure refuses the takeover (retryable 409): an unconfirmed pod may
//     still hold the RWO volume. Empty coordinates are the documented blind
//     window; a half-stamped pair is refused. The obsolete created row is
//     marked error, while stopped/error owners keep their status.
//     INTEGRATION GAP (reported, not faked): with no pod-existence seam on
//     SessionRunner, a pod created inside the blind window cannot be detected
//     here — it would surface as an RWO attach conflict when the replacement
//     pod is created, never as silent double-attachment.
//
// The complete transaction is bounded by the Service's transaction timeout
// (default sessionStorageLeaseTxWindow). The pair advisory lock is keyed by
// (user, project), so concurrent starts serialize: exactly one wins, the
// losers read the winner's active lease and get the 409. The timeout covers
// pool acquisition and every lock wait as well as the bounded recovery stop,
// preventing queued starts from retaining pgxpool connections indefinitely.
func (s *Service) acquireSessionStorageLease(ctx context.Context, userID, projectID, sessionID string) (expiry time.Time, err error) {
	// Register this before Begin so pool-acquisition timeouts are covered too.
	// Existing domain errors (notably an unconfirmed pod teardown) keep their
	// more specific conflict and message.
	defer func() {
		var domainErr *org.Error
		if errors.As(err, &domainErr) {
			return
		}
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			slog.Warn("sessions: session storage lease acquisition timed out",
				"user_id", userID, "project_id", projectID, "session_id", sessionID, "err", err)
			err = org.ErrConflictf("the start timed out acquiring the persistent storage lease — retry the start")
		case errors.Is(err, context.Canceled):
			slog.Warn("sessions: session storage lease acquisition canceled",
				"user_id", userID, "project_id", projectID, "session_id", sessionID, "err", err)
			err = org.ErrConflictf("the persistent storage lease acquisition was canceled")
		}
	}()
	txWindow := s.sessionStorageLeaseTxTimeout
	if txWindow <= 0 {
		txWindow = sessionStorageLeaseTxWindow
	}
	txCtx, cancel := context.WithTimeout(ctx, txWindow)
	defer cancel()
	tx, err := s.pool.Begin(txCtx)
	if err != nil {
		return expiry, fmt.Errorf("begin session storage lease tx: %w", err)
	}
	defer func() {
		// The context may already be cancelled when this runs; the rollback
		// must still reach the server to release the locks (house pattern).
		_ = tx.Rollback(context.WithoutCancel(ctx))
	}()
	// The canonical two-int4 advisory lock keyed by (user, project) uses
	// hashtext of each id, so no string is concatenated and no NUL byte can
	// ride the key. A hashtext collision only serializes unrelated pairs.
	if _, err := tx.Exec(txCtx, `SELECT pg_advisory_xact_lock(hashtext($1), hashtext($2))`,
		userID, projectID); err != nil {
		return expiry, fmt.Errorf("lock session storage lease pair: %w", err)
	}
	// Project row lock (FOR SHARE), taken AFTER the pair lock. It serializes
	// this acquisition against delete's final project FOR UPDATE: a project
	// deleted while this start waited either commits before the rechecks or
	// waits for this transaction and then observes the fresh lease. The
	// delete side never takes the pair advisory lock and never calls the
	// runner inside its transaction. The start side may hold project FOR
	// SHARE during the bounded recovery stop; the transaction window bounds
	// that wait, but does not eliminate delete-side blocking.
	var projectAlive int
	if err := tx.QueryRow(txCtx, `SELECT 1 FROM project WHERE id=$1 FOR SHARE`, projectID).Scan(&projectAlive); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return expiry, org.ErrNotFoundf("project not found — it was deleted while the start waited for the storage pair")
		}
		return expiry, fmt.Errorf("lock project row for lease acquisition: %w", err)
	}
	// Recheck that the session still exists UNDER the pair lock. A project
	// deleted while this start waited on the mutex cascade-deletes the
	// session row (agent_session.project_id is NOT NULL ... ON DELETE
	// CASCADE), so a missing row here is exactly the start-vs-deletion race:
	// without this recheck the stale start would insert a lease for a project
	// that no longer exists and call the runner for a deleted session. The
	// read runs in its own read-committed snapshot (taken once the lock is
	// held), so it observes the deletion that committed before the lock was
	// released. Checking the SESSION row also covers the reverse case (the
	// session deleted mid-start), which must never acquire the pair's mutex
	// either — a lease held by a nonexistent session would wedge the pair.
	var requestedStatus string
	if err := tx.QueryRow(txCtx, `SELECT status FROM agent_session WHERE id=$1 AND user_id=$2 AND project_id=$3`,
		sessionID, userID, projectID).Scan(&requestedStatus); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return expiry, org.ErrNotFoundf("session not found — it or its project was deleted while the start waited for the storage pair")
		}
		return expiry, fmt.Errorf("recheck session before lease acquisition: %w", err)
	}
	if requestedStatus == models.SessionRunning {
		return expiry, org.ErrConflictf("session %s is already running", sessionID)
	}
	// The lease helper re-reads and locks the lease only after any obsolete
	// owner row is fenced. A same-owner reattach locks that row in the helper;
	// otherwise only the obsolete owner is locked. Lock ordering is therefore
	// pair -> project -> session being recovered -> lease, matching stop/delete's
	// row -> lease order and avoiding a row/lease deadlock.
	if err := s.acquireSessionStorageLeaseInTx(txCtx, tx, userID, projectID, sessionID); err != nil {
		return expiry, err
	}
	// Read the generation in the same transaction as the insert/takeover.
	// recordSessionStorageLeasePod deliberately does not rewrite expires_at,
	// so this value remains stable for the lifetime of this lease.
	if err := tx.QueryRow(txCtx, `
		SELECT expires_at FROM session_storage_lease
		WHERE user_id=$1 AND project_id=$2 AND session_id=$3`,
		userID, projectID, sessionID).Scan(&expiry); err != nil {
		return expiry, fmt.Errorf("read acquired session storage lease generation: %w", err)
	}
	if err := tx.Commit(txCtx); err != nil {
		// COMMIT has an ambiguous outcome: the server may have applied it even
		// when the client receives an error. Keep the transaction bounded, log
		// the cause, and never claim that the lease was rolled back.
		slog.Error("sessions: session storage lease commit outcome unknown",
			"user_id", userID, "project_id", projectID, "session_id", sessionID, "err", err)
		return expiry, org.ErrConflictf("the session storage lease commit outcome is unknown for session %s — no new pod was started by this attempt, but an obsolete pod may already have been stopped; the lease may have committed to this session with empty coordinates. Check the lease and confirm any pod is gone before stopping/deleting the session, or wait for the TTL; same-owner recovery then applies", sessionID)
	}
	return expiry, nil
}

// releaseSessionStorageLease releases the pair's mutex — ONLY after the pod
// teardown succeeded (plan §2: release is explicitly ordered after the
// confirmed disappearance, never a cascade). expiresAt is the generation
// captured by acquisition. Both session_id and expires_at must match: the
// session_id guard fences cross-session takeover, while the expiry guard also
// fences a stop+restart that installs a newer lease for the SAME session.
func (s *Service) releaseSessionStorageLease(ctx context.Context, userID, projectID, sessionID string, expiresAt time.Time) error {
	if expiresAt.IsZero() {
		return fmt.Errorf("release session storage lease: acquisition generation is missing")
	}
	if _, err := s.pool.Exec(ctx, `
		DELETE FROM session_storage_lease
		WHERE user_id=$1 AND project_id=$2 AND session_id=$3 AND expires_at=$4`,
		userID, projectID, sessionID, expiresAt); err != nil {
		return fmt.Errorf("release session storage lease: %w", err)
	}
	return nil
}

// recordSessionStorageLeasePod stamps the runner's pod coordinates onto the
// lease (the crash-recovery record: a crash after the runner responds but
// before the session row update stays recoverable from the lease alone).
// Guarded by both session_id and the acquisition expiry, like the release. A
// stale start therefore cannot stamp a newer same-session lease. The stamp is
// a SEPARATE committed write from the session row's completion UPDATE on
// purpose: merging them would lose the crash-recovery record if the process
// dies between them.
func (s *Service) recordSessionStorageLeasePod(ctx context.Context, userID, projectID, sessionID, namespace, pod string, expiresAt time.Time) error {
	if expiresAt.IsZero() {
		return fmt.Errorf("record session storage lease pod: acquisition generation is missing")
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE session_storage_lease
		SET namespace=$4, pod=$5, updated_at=now()
		WHERE user_id=$1 AND project_id=$2 AND session_id=$3 AND expires_at=$6`,
		userID, projectID, sessionID, namespace, pod, expiresAt)
	if err != nil {
		return fmt.Errorf("record pod coordinates on session storage lease: %w", err)
	}
	if tag.RowsAffected() == 0 {
		// The lease no longer names this session: it was released or taken
		// over between acquisition and the runner's response (or the pair was
		// deleted). Without the stamp the pod below has no durable coordinate
		// record, so the caller's orphan path must tear it down (its guarded
		// release then cannot evict a new holder — the session_id and expires_at
		// guards make it a no-op in that case).
		return org.ErrConflictf("session storage lease no longer names session %s — it was released or taken over while the pod launched; the start cannot proceed", sessionID)
	}
	return nil
}

// lookupSessionStorageLease returns the pair's lease ONLY when it names
// sessionID (the crash-window coordinate source for stop/delete): a lease
// held by ANOTHER session is never this session's to read or release.
func (s *Service) lookupSessionStorageLease(ctx context.Context, userID, projectID, sessionID string) (*sessionStorageLease, bool, error) {
	var lease sessionStorageLease
	err := s.pool.QueryRow(ctx, `
		SELECT `+sessionStorageLeaseColumns+`
		FROM session_storage_lease WHERE user_id=$1 AND project_id=$2`,
		userID, projectID).
		Scan(&lease.SessionID, &lease.Namespace, &lease.Pod, &lease.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("look up session storage lease: %w", err)
	}
	if lease.SessionID != sessionID {
		return nil, false, nil
	}
	return &lease, true, nil
}

// retainedSessionStorageSize returns the domain's best-known effective PVC
// size for the pair: the largest recorded persistent storage_size among the
// pair's sessions that RAN persistently (stopped or running). A 'created' or
// 'error' row's size is a creation-time request that never proved a volume
// exists, so it does not count. Quantities are compared as resource.Quantity
// values, never as strings (plan §1). A malformed record is skipped with a
// log — the runner's typed shrink rejection against the real PVC remains the
// authoritative backstop.
//
// INTEGRATION GAP (reported, not faked): the session row is the only size
// record the domain has (no PVC metadata table by design — plan §1), and a
// deleted session's record vanishes with the row while its PVC is retained.
// An omitted size on such a pair therefore resolves to the admin minimum and
// a lower retained claim surfaces as the runner's typed shrink 409 — visible
// and conservative, never a silent mutation.
func (s *Service) retainedSessionStorageSize(ctx context.Context, userID, projectID string) (*resource.Quantity, string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT storage_size FROM agent_session
		WHERE user_id=$1 AND project_id=$2 AND persistent_storage
		  AND storage_size IS NOT NULL AND status IN ($3,$4)`,
		userID, projectID, models.SessionStopped, models.SessionRunning)
	if err != nil {
		return nil, "", fmt.Errorf("query retained session storage size: %w", err)
	}
	defer rows.Close()
	var (
		best    *resource.Quantity
		bestStr string
	)
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, "", err
		}
		q, err := resource.ParseQuantity(raw)
		if err != nil || q.Sign() <= 0 {
			slog.Warn("sessions: skipping malformed retained storage_size record",
				"user_id", userID, "project_id", projectID, "storage_size", raw, "err", err)
			continue
		}
		if best == nil || q.Cmp(*best) > 0 {
			copied := q
			best = &copied
			bestStr = q.String()
		}
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	return best, bestStr, nil
}

// resolvePersistentStorageSize decides the size a persistent start hands the
// runner and the effective size the session row records after it succeeds
// (plan §1):
//
//   - explicit stored size → must lie inside [min_storage_size, max_storage_size]
//     (409 carrying the admin bounds) and must not be below the pair's
//     retained size (409 carrying the retained size — the runner re-checks
//     against the real PVC and its typed rejection is translated too);
//   - omitted with a retained record → "" (the runner reuses the claim's
//     real size, even if the admin bounds changed since) and the retained
//     size is recorded as the best-known effective size;
//   - omitted without one (a NEW volume) → the admin minimum — never a
//     fixed global default (the runner has no size policy of its own).
//
// The stored size was validated as a quantity (422) by the caller.
func (s *Service) resolvePersistentStorageSize(ctx context.Context, userID, projectID string, stored *string, settings *models.InstanceSessionStorageSettings) (requestSize, effectiveSize string, err error) {
	if settings.MinStorageSize == nil || settings.MaxStorageSize == nil {
		return "", "", fmt.Errorf("instance session-storage settings are enabled without bounds")
	}
	minQ, err := resource.ParseQuantity(*settings.MinStorageSize)
	if err != nil {
		return "", "", fmt.Errorf("parse instance min_storage_size: %w", err)
	}
	maxQ, err := resource.ParseQuantity(*settings.MaxStorageSize)
	if err != nil {
		return "", "", fmt.Errorf("parse instance max_storage_size: %w", err)
	}
	retainedQ, retainedStr, err := s.retainedSessionStorageSize(ctx, userID, projectID)
	if err != nil {
		return "", "", err
	}
	if stored != nil && *stored != "" {
		q, err := resource.ParseQuantity(*stored)
		if err != nil || q.Sign() <= 0 {
			return "", "", org.ErrInvalidf("storage_size %q is not a valid positive Kubernetes storage quantity", *stored)
		}
		if q.Cmp(minQ) < 0 || q.Cmp(maxQ) > 0 {
			return "", "", org.ErrConflictf("storage_size %s is outside the instance range [min_storage_size=%s, max_storage_size=%s]",
				q.String(), minQ.String(), maxQ.String())
		}
		if retainedQ != nil && q.Cmp(*retainedQ) < 0 {
			return "", "", org.ErrConflictf("storage_size %s is below the retained PVC size %s — a persistent volume is never shrunk; restart with storage_size omitted to reuse the retained size",
				q.String(), retainedStr)
		}
		return q.String(), q.String(), nil
	}
	if retainedQ != nil {
		// Omitted on a retained claim: reuse the real size (the runner's
		// omitted-size path — no Update, no shrink, bounds-independent).
		return "", retainedStr, nil
	}
	// Omitted on a NEW claim: the admin minimum.
	return minQ.String(), minQ.String(), nil
}

// resolveCreationStorageSize validates a session-creation storage request
// against the instance policy (plan §1), BEFORE the row is written:
//
//   - a non-null size without persistent storage is 422 (an ephemeral
//     session has no volume to size);
//   - persistent creation while persistence is disabled is 409;
//   - an explicit size is normalized through resource.Quantity (422 on a
//     malformed/non-positive value) and must lie inside the admin interval
//     (409 carrying the bounds); an omitted size stays NULL — the start
//     resolves it (admin minimum for a new claim).
func (s *Service) resolveCreationStorageSize(ctx context.Context, persistent bool, size *string) (*string, error) {
	if size == nil {
		if !persistent {
			return nil, nil
		}
		// Persistent with an omitted size: the disabled gate still applies —
		// creation is refused 409 before the insert.
		if err := s.requirePersistentStorageEnabled(ctx); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if !persistent {
		return nil, org.ErrInvalidf("storage_size requires persistent_storage=true — an ephemeral session has no volume to size")
	}
	settings, err := s.GetInstanceSessionStorageSettings(ctx)
	if err != nil {
		return nil, err
	}
	if !settings.Enabled {
		return nil, persistentStorageDisabledError()
	}
	normalized, err := normalizeStorageQuantity("storage_size", *size)
	if err != nil {
		return nil, err
	}
	if settings.MinStorageSize == nil || settings.MaxStorageSize == nil {
		return nil, fmt.Errorf("instance session-storage settings are enabled without bounds")
	}
	q, err := resource.ParseQuantity(normalized)
	if err != nil {
		return nil, fmt.Errorf("parse normalized storage_size: %w", err)
	}
	minQ, err := resource.ParseQuantity(*settings.MinStorageSize)
	if err != nil {
		return nil, fmt.Errorf("parse instance min_storage_size: %w", err)
	}
	maxQ, err := resource.ParseQuantity(*settings.MaxStorageSize)
	if err != nil {
		return nil, fmt.Errorf("parse instance max_storage_size: %w", err)
	}
	if q.Cmp(minQ) < 0 || q.Cmp(maxQ) > 0 {
		return nil, org.ErrConflictf("storage_size %s is outside the instance range [min_storage_size=%s, max_storage_size=%s]",
			normalized, minQ.String(), maxQ.String())
	}
	return &normalized, nil
}

// requirePersistentStorageEnabled is the persistent-start gate shared by
// creation and start: persistence disabled (the initial state of a missing
// row, and the stored shape after a deactivation) refuses EVERY persistent
// start — new claim or reattach — with a 409, before any runner, PVC or
// lease access (plan §1).
func (s *Service) requirePersistentStorageEnabled(ctx context.Context) error {
	settings, err := s.GetInstanceSessionStorageSettings(ctx)
	if err != nil {
		return err
	}
	if !settings.Enabled {
		return persistentStorageDisabledError()
	}
	return nil
}

func persistentStorageDisabledError() error {
	return org.ErrConflictf("persistent storage is disabled by the instance admin — persistent sessions (including reattaching a retained volume) cannot start until an instance admin enables it with explicit size bounds")
}
