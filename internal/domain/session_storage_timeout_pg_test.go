package domain

// PostgreSQL regression coverage for the bounded lease-recovery path. The
// service-scoped timeout fields let these tests choose which deadline fires
// without process-global mutation. All tests remain opt-in through ssService.
//
// The ambiguous Commit branch and pool.Begin acquisition timeout need fault
// injection beyond *pgxpool.Pool's public surface. They remain a documented
// manual incident-test gap; the lock-wait and both recovery windows are
// exercised below without simulating a cluster or terminating a backend.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

type timeoutStopAttempt struct {
	namespace string
	pod       string
	deadline  time.Time
}

// timeoutStopRecorder records the deadline observed by the inline StopSession
// call, then waits for cancellation. It records attempts separately from
// ssRecorder.stopCalls, which intentionally records only successful stops.
type timeoutStopRecorder struct {
	ssRecorder
	lastAttempt timeoutStopAttempt
}

func (r *timeoutStopRecorder) StopSession(ctx context.Context, namespace, pod string) error {
	deadline, _ := ctx.Deadline()
	r.lastAttempt = timeoutStopAttempt{namespace: namespace, pod: pod, deadline: deadline}
	<-ctx.Done()
	return ctx.Err()
}

type timeoutSessionState struct {
	status    string
	updatedAt time.Time
}

func readTimeoutSessionState(t *testing.T, pool *pgxpool.Pool, sessionID string) timeoutSessionState {
	t.Helper()
	sess, err := scanAgentSession(pool.QueryRow(context.Background(), `
		SELECT id, user_id, project_id, agent_id, title, ref, status, saved,
		       persistent_storage, storage_size, k8s_namespace, k8s_pod, created_at, updated_at
		FROM agent_session WHERE id=$1`, sessionID))
	if err != nil {
		t.Fatalf("read session state for %s: %v", sessionID, err)
	}
	updatedAt, ok := sess.UpdatedAt.(time.Time)
	if !ok {
		t.Fatalf("session %s updated_at has type %T, want time.Time", sessionID, sess.UpdatedAt)
	}
	return timeoutSessionState{status: sess.Status, updatedAt: updatedAt}
}

func timeoutSessionStatesEqual(a, b timeoutSessionState) bool {
	return a.status == b.status && a.updatedAt.Equal(b.updatedAt)
}

// TestSessionStorageLeaseTimeoutsRollbackRecovery pins both timeout layers and
// the dead-transaction-context rollback. The fake records the deadline rather
// than asserting a wall-clock duration: a missing service window leaves the
// parent's three-second deadline visible and fails the assertion.
func TestSessionStorageLeaseTimeoutsRollbackRecovery(t *testing.T) {
	tests := []struct {
		name           string
		txWindow       time.Duration
		teardownWindow time.Duration
	}{
		{name: "transaction window fires", txWindow: 300 * time.Millisecond, teardownWindow: 5 * time.Second},
		{name: "teardown window fires", txWindow: 5 * time.Second, teardownWindow: 300 * time.Millisecond},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc, pool := ssService(t)
			svc.sessionStorageLeaseTxTimeout = tt.txWindow
			svc.sessionPodTeardownTimeout = tt.teardownWindow
			rec := &timeoutStopRecorder{}
			svc.SetSessionRunner(rec)

			const oldSessionID = "ses-timeout-old"
			const newSessionID = "ses-timeout-new"
			ssSeedSession(t, pool, oldSessionID, pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))
			ssSeedSession(t, pool, newSessionID, pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))
			if _, err := pool.Exec(context.Background(), `
				UPDATE agent_session SET updated_at='2020-01-01T00:00:00Z' WHERE id=$1`, oldSessionID); err != nil {
				t.Fatalf("set obsolete owner timestamp: %v", err)
			}
			if _, err := pool.Exec(context.Background(), `
				INSERT INTO session_storage_lease
					(user_id, project_id, session_id, namespace, pod, expires_at, updated_at)
				VALUES ($1,$2,$3,'ss-old-ns','ss-old-pod',now()-interval '1 hour','2020-01-01T00:00:00Z')`,
				pgTestUserAlice, pgTestPrjOne, oldSessionID); err != nil {
				t.Fatalf("insert expired lease for timeout test: %v", err)
			}
			beforeLeases := ssLeaseRows(t, pool, pgTestUserAlice, pgTestPrjOne)
			if len(beforeLeases) != 1 {
				t.Fatalf("lease rows before recovery = %+v, want one", beforeLeases)
			}
			beforeLease := beforeLeases[0]
			beforeOld := readTimeoutSessionState(t, pool, oldSessionID)
			beforeNew := readTimeoutSessionState(t, pool, newSessionID)

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			startedAt := time.Now()
			_, err := svc.acquireSessionStorageLease(ctx, pgTestUserAlice, pgTestPrjOne, newSessionID)
			pgRequireErrKind(t, err, org.ErrConflict, "bounded lease recovery")

			attempt := rec.lastAttempt
			if attempt.deadline.IsZero() {
				t.Fatal("StopSession was not reached or had no deadline")
			}
			if attempt.namespace != "ss-old-ns" || attempt.pod != "ss-old-pod" {
				t.Errorf("StopSession attempt = %+v, want old coordinates", attempt)
			}
			// A missing internal window exposes the parent's three-second
			// deadline. The configured 300 ms window must be clearly shorter.
			if remaining := attempt.deadline.Sub(startedAt); remaining <= 0 || remaining > 2*time.Second {
				t.Errorf("StopSession deadline = %s from acquisition start, want the short configured window", remaining)
			}

			afterLeases := ssLeaseRows(t, pool, pgTestUserAlice, pgTestPrjOne)
			if len(afterLeases) != 1 {
				t.Fatalf("lease rows after recovery = %+v, want one", afterLeases)
			}
			afterLease := afterLeases[0]
			if beforeLease.SessionID != afterLease.SessionID ||
				beforeLease.Namespace != afterLease.Namespace || beforeLease.Pod != afterLease.Pod ||
				!beforeLease.ExpiresAt.Equal(afterLease.ExpiresAt) || !beforeLease.UpdatedAt.Equal(afterLease.UpdatedAt) {
				t.Errorf("lease changed after cancelled takeover: before=%+v after=%+v", beforeLease, afterLease)
			}
			afterOld := readTimeoutSessionState(t, pool, oldSessionID)
			if !timeoutSessionStatesEqual(beforeOld, afterOld) {
				t.Errorf("obsolete owner changed after rollback: before=%+v after=%+v", beforeOld, afterOld)
			}
			afterNew := readTimeoutSessionState(t, pool, newSessionID)
			if !timeoutSessionStatesEqual(beforeNew, afterNew) {
				t.Errorf("requested owner changed after rollback: before=%+v after=%+v", beforeNew, afterNew)
			}
			if n := rec.startCount(); n != 0 {
				t.Errorf("runner StartSession calls = %d, want 0", n)
			}
		})
	}
}

func TestAcquireSessionStorageLeaseLockTimeoutIsConflict(t *testing.T) {
	svc, pool := ssService(t)
	ctx := context.Background()
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin advisory-lock blocker: %v", err)
	}
	defer func() { _ = blocker.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := blocker.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1), hashtext($2))`,
		pgTestUserAlice, pgTestPrjOne); err != nil {
		t.Fatalf("hold pair advisory lock: %v", err)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	_, err = svc.acquireSessionStorageLease(waitCtx, pgTestUserAlice, pgTestPrjOne, "ses-lock-timeout")
	pgRequireErrKind(t, err, org.ErrConflict, "advisory lock timeout")
	if !strings.Contains(err.Error(), "retry the start") {
		t.Errorf("lock timeout error = %q, want retryable conflict message", err)
	}
}

func TestExpiredLeaseTakeoverPreservesStoppedOwnerTimestamp(t *testing.T) {
	svc, pool := ssService(t)
	rec := ssWire(t, svc)
	ctx := context.Background()
	const oldSessionID = "ses-stopped-owner"
	const newSessionID = "ses-stopped-owner-new"
	ssSeedSession(t, pool, oldSessionID, pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))
	ssSeedSession(t, pool, newSessionID, pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))
	if _, err := pool.Exec(ctx, `
		UPDATE agent_session SET status=$2, updated_at='2020-01-01T00:00:00Z' WHERE id=$1`,
		oldSessionID, models.SessionStopped); err != nil {
		t.Fatalf("stage stopped obsolete owner: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO session_storage_lease
			(user_id, project_id, session_id, namespace, pod, expires_at, updated_at)
		VALUES ($1,$2,$3,'ss-old-ns','ss-old-pod',now()-interval '1 hour','2020-01-01T00:00:00Z')`,
		pgTestUserAlice, pgTestPrjOne, oldSessionID); err != nil {
		t.Fatalf("insert stopped-owner lease: %v", err)
	}
	before := readTimeoutSessionState(t, pool, oldSessionID)

	if _, err := svc.acquireSessionStorageLease(ctx, pgTestUserAlice, pgTestPrjOne, newSessionID); err != nil {
		t.Fatalf("take over expired lease from stopped owner: %v", err)
	}
	after := readTimeoutSessionState(t, pool, oldSessionID)
	if !timeoutSessionStatesEqual(before, after) {
		t.Errorf("stopped owner changed during takeover: before=%+v after=%+v", before, after)
	}
	if after.status != models.SessionStopped {
		t.Errorf("stopped owner status = %q, want %q", after.status, models.SessionStopped)
	}
	leases := ssLeaseRows(t, pool, pgTestUserAlice, pgTestPrjOne)
	if len(leases) != 1 {
		t.Fatalf("lease rows after stopped-owner takeover = %+v, want one", leases)
	}
	lease := leases[0]
	if lease.SessionID != newSessionID || lease.Namespace != "" || lease.Pod != "" {
		t.Errorf("lease after stopped-owner takeover = %+v, want new owner with empty coordinates", lease)
	}
	if stops := rec.stopCalls(); len(stops) != 1 || stops[0] != [2]string{"ss-old-ns", "ss-old-pod"} {
		t.Errorf("runner StopSession calls = %v, want only the obsolete pod", stops)
	}
}
