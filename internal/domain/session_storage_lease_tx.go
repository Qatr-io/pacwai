package domain

// Transactional lease acquisition helpers. The caller holds the pair
// advisory lock and the project FOR SHARE lock. An obsolete owner (or the
// requested row for a same-owner reattach) is fenced before the lease row is
// locked, matching stop/delete's session-row -> lease ordering.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// acquireSessionStorageLeaseInTx inserts a new lease or recovers an expired
// one. Pod recovery happens in this transaction, after the obsolete owner row
// has been fenced: an unlocked StopSession could race the owner's completion
// and leave it running with its pod already deleted.
//
// The caller bounds the complete transaction with its configured transaction
// timeout (default sessionStorageLeaseTxWindow), including the recovery stop.
// Other starts serialize on the same pair lock; a
// stop failure rolls back the owner fence and leaves the original lease intact.
func (s *Service) acquireSessionStorageLeaseInTx(ctx context.Context, tx pgx.Tx, userID, projectID, sessionID string) error {
	var current sessionStorageLease
	var currentExpired bool
	err := tx.QueryRow(ctx, `
		SELECT `+sessionStorageLeaseColumns+`, expires_at <= now() AS expired
		FROM session_storage_lease WHERE user_id=$1 AND project_id=$2`,
		userID, projectID).
		Scan(&current.SessionID, &current.Namespace, &current.Pod, &current.ExpiresAt, &currentExpired)
	if errors.Is(err, pgx.ErrNoRows) {
		// No lease: take it. Pod coordinates stay empty until the runner
		// responds (recordSessionStorageLeasePod stamps them).
		if _, err := tx.Exec(ctx, `
			INSERT INTO session_storage_lease (user_id, project_id, session_id, namespace, pod, expires_at)
			VALUES ($1,$2,$3,'','', clock_timestamp() + ($4::bigint * interval '1 second'))`,
			userID, projectID, sessionID, int64(sessionStorageLeaseTTL.Seconds())); err != nil {
			return fmt.Errorf("acquire session storage lease: %w", err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("read session storage lease for acquisition: %w", err)
	}
	if !currentExpired {
		return org.ErrConflictf("the persistent storage for this user/project pair is held by session %s (lease valid until %s) — stop it first",
			current.SessionID, current.ExpiresAt.Local().Format(time.RFC3339))
	}

	if current.SessionID != sessionID {
		// Fence the obsolete owner and lock its row in one statement. The
		// status predicate is essential: if the old start commits running
		// while this UPDATE waits, PostgreSQL re-evaluates the predicate on
		// the new row version and affects zero rows. A created owner is moved
		// to error so its optimistic completion also fails. Stopped/error
		// owners keep both status and updated_at: the row lock serializes them
		// past this commit, and their optimistic completion then fails on the
		// status guard and, after handover, the lease-ownership guard.
		tag, err := tx.Exec(ctx, `
			UPDATE agent_session SET status = CASE WHEN status=$2 THEN $5 ELSE status END,
			    updated_at = CASE WHEN status=$2 THEN clock_timestamp() ELSE updated_at END,
			    `+aiProxyReservationClear+`
			WHERE id=$1 AND status IN ($2,$3,$4)`,
			current.SessionID, models.SessionCreated, models.SessionStopped,
			models.SessionError, models.SessionError)
		if err != nil {
			return fmt.Errorf("fence obsolete session on lease takeover: %w", err)
		}
		if tag.RowsAffected() == 0 {
			// Zero can mean a deleted row (safe crash residue) or a running
			// owner (must refuse). Re-read to distinguish them. If the row
			// changed to another non-running status, abort rather than guess;
			// the caller can retry after the transition settles.
			var ownerStatus string
			err := tx.QueryRow(ctx, `SELECT status FROM agent_session WHERE id=$1`, current.SessionID).Scan(&ownerStatus)
			switch {
			case errors.Is(err, pgx.ErrNoRows):
				// Gone with a cascade: not running and unable to complete.
			case err != nil:
				return fmt.Errorf("recheck obsolete session status after fencing: %w", err)
			case ownerStatus == models.SessionRunning:
				return sessionStorageRunningOwnerError(current.SessionID)
			default:
				return org.ErrConflictf("the obsolete session %s changed state while the storage lease was being acquired; retry the start", current.SessionID)
			}
		}
	} else {
		// A same-owner reattach must serialize with that session's own
		// completion before stopping its old pod. Lock the requested row here,
		// rather than at the outer acquisition, so ordinary starts do not wait
		// on an unrelated row lock before reaching the runner.
		var lockedRequestedStatus string
		err = tx.QueryRow(ctx, `SELECT status FROM agent_session WHERE id=$1 FOR UPDATE`, sessionID).Scan(&lockedRequestedStatus)
		if errors.Is(err, pgx.ErrNoRows) {
			return org.ErrNotFoundf("session not found — it was deleted while the storage lease was being recovered")
		}
		if err != nil {
			return fmt.Errorf("lock requested session for same-owner lease recovery: %w", err)
		}
		if lockedRequestedStatus == models.SessionRunning {
			return sessionStorageRunningOwnerError(current.SessionID)
		}
		// Invalidate the old token before the old pod is stopped. The row is
		// locked here, so a completion cannot turn this generation running
		// between the status check and the clear.
		clearTag, clearErr := tx.Exec(ctx, `
			UPDATE agent_session SET `+aiProxyReservationClear+`, updated_at=now()
			WHERE id=$1 AND user_id=$2 AND project_id=$3
			  AND status IN ($4,$5,$6)`,
			sessionID, userID, projectID, models.SessionCreated,
			models.SessionStopped, models.SessionError)
		if clearErr != nil {
			return fmt.Errorf("clear AI proxy reservation on same-owner lease recovery: %w", clearErr)
		}
		if clearTag.RowsAffected() != 1 {
			return org.ErrConflictf("requested session changed during same-owner lease recovery; retry the start")
		}
	}

	// Re-read and lock the lease only after the owner row is fenced. The
	// pair lock prevents another acquisition, while stop/delete/release can
	// still race; any identity, coordinate or expiry change aborts the whole
	// transaction.
	var locked sessionStorageLease
	var lockedExpired bool
	err = tx.QueryRow(ctx, `
		SELECT `+sessionStorageLeaseColumns+`, expires_at <= now() AS expired
		FROM session_storage_lease WHERE user_id=$1 AND project_id=$2
		FOR UPDATE`, userID, projectID).
		Scan(&locked.SessionID, &locked.Namespace, &locked.Pod, &locked.ExpiresAt, &lockedExpired)
	if errors.Is(err, pgx.ErrNoRows) {
		return org.ErrConflictf("the persistent storage lease changed while session %s was being acquired; retry the start", sessionID)
	}
	if err != nil {
		return fmt.Errorf("lock session storage lease for takeover: %w", err)
	}
	if locked.SessionID != current.SessionID ||
		locked.Namespace != current.Namespace || locked.Pod != current.Pod ||
		!locked.ExpiresAt.Equal(current.ExpiresAt) || !lockedExpired {
		return org.ErrConflictf("the persistent storage lease changed while session %s was being acquired; retry the start", sessionID)
	}
	if (locked.Namespace == "") != (locked.Pod == "") {
		return org.ErrConflictf("the persistent storage lease for session %s has incomplete pod coordinates; refusing takeover. Confirm out-of-band that the pod behind the recorded coordinates is gone, then repair both coordinate columns or, only after that confirmation, stop/delete the session or project — those paths release the lease without confirming pod absence", locked.SessionID)
	}

	// StopSession is the runner's only pod-existence seam. It is bounded and
	// runs while the owner row and lease row are locked, so no old completion
	// can turn the owner running between the status fence and this stop.
	if locked.Namespace != "" && locked.Pod != "" {
		if err := s.stopSessionStorageLeasePod(ctx, locked.SessionID, locked.Namespace, locked.Pod); err != nil {
			return err
		}
	}
	// Empty coordinates are the documented blind window: there is no pod
	// address to stop, and takeover remains fail-closed at the RWO attach.

	// Use clock_timestamp() after the bounded stop so the new TTL starts at
	// the actual takeover write, not at the beginning of a transaction that
	// may have spent most of its life waiting for the old pod to disappear.
	tag, err := tx.Exec(ctx, `
		UPDATE session_storage_lease
		SET session_id=$3, namespace='', pod='',
		    expires_at=clock_timestamp() + ($4::bigint * interval '1 second'),
		    updated_at=clock_timestamp()
		WHERE user_id=$1 AND project_id=$2 AND session_id=$5
		  AND expires_at <= now()`,
		userID, projectID, sessionID, int64(sessionStorageLeaseTTL.Seconds()), current.SessionID)
	if err != nil {
		return fmt.Errorf("take over session storage lease: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return org.ErrConflictf("the persistent storage lease changed during takeover; retry the start")
	}
	return nil
}

// stopSessionStorageLeasePod confirms absence through the runner contract.
// Nil means gone; any error leaves the volume possibly attached and therefore
// aborts the takeover. The caller owns the surrounding transaction and its
// row/lease locks.
func (s *Service) stopSessionStorageLeasePod(ctx context.Context, sessionID, namespace, pod string) error {
	if s.sessionRunner == nil {
		return fmt.Errorf("expired session storage lease for session %s names pod %s/%s but no session runner is wired — refusing to take over without confirming its absence", sessionID, namespace, pod)
	}
	teardownWindow := s.sessionPodTeardownTimeout
	if teardownWindow <= 0 {
		teardownWindow = sessionPodTeardownWindow
	}
	stopCtx, cancel := context.WithTimeout(ctx, teardownWindow)
	defer cancel()
	if err := s.sessionRunner.StopSession(stopCtx, namespace, pod); err != nil {
		slog.Warn("sessions: expired lease pod teardown failed",
			"session_id", sessionID, "namespace", namespace, "pod", pod, "err", err)
		return org.ErrConflictf("the persistent storage pair is held by an expired lease of session %s whose pod could not be stopped (%v); retry once the pod is gone", sessionID, err)
	}
	return nil
}

func sessionStorageRunningOwnerError(sessionID string) error {
	return org.ErrConflictf("the persistent storage lease for this pair expired while session %s is still running — refusing to stop its pod or take over the volume; stop the session (which releases the lease) or wait for it to leave the running state", sessionID)
}
