package domain

// PostgreSQL coverage for the same-owner expired-lease path. These tests call
// the acquisition seam directly where necessary so they can inspect the lease
// before StartSession stamps the replacement pod coordinates.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

type sameOwnerLeaseRecorder struct {
	ssRecorder
	stopDelay time.Duration
	onStop    func()
}

func (r *sameOwnerLeaseRecorder) StopSession(ctx context.Context, ns, pod string) error {
	if r.stopDelay > 0 {
		timer := time.NewTimer(r.stopDelay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	err := r.ssRecorder.StopSession(ctx, ns, pod)
	if r.onStop != nil {
		r.onStop()
	}
	return err
}

func TestSameOwnerExpiredLeaseReattachRecoversResidue(t *testing.T) {
	svc, pool := ssService(t)
	rec := &sameOwnerLeaseRecorder{stopDelay: 250 * time.Millisecond}
	var stopDBTime time.Time
	rec.onStop = func() {
		if err := pool.QueryRow(context.Background(), `SELECT clock_timestamp()`).Scan(&stopDBTime); err != nil {
			t.Errorf("read DB clock after fake stop: %v", err)
		}
	}
	svc.SetSessionRunner(rec)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	const sessionID = "ses-same-owner-reattach"
	ssEnablePersistence(t, pool, "1Gi", "50Gi")
	ssSeedSession(t, pool, sessionID, pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))
	if _, err := pool.Exec(ctx, `
		INSERT INTO session_storage_lease (user_id, project_id, session_id, namespace, pod, expires_at)
		VALUES ($1,$2,$3,'ss-old-ns','ss-old-pod', now() - interval '1 hour')`,
		pgTestUserAlice, pgTestPrjOne, sessionID); err != nil {
		t.Fatalf("insert same-owner expired lease: %v", err)
	}

	if _, err := svc.acquireSessionStorageLease(ctx, pgTestUserAlice, pgTestPrjOne, sessionID); err != nil {
		t.Fatalf("acquire same-owner expired lease: %v", err)
	}
	leases := ssLeaseRows(t, pool, pgTestUserAlice, pgTestPrjOne)
	if len(leases) != 1 {
		t.Fatalf("lease rows = %+v, want exactly one", leases)
	}
	lease := leases[0]
	if lease.SessionID != sessionID || lease.Namespace != "" || lease.Pod != "" {
		t.Errorf("lease after same-owner recovery = %+v, want %s with empty coordinates", lease, sessionID)
	}
	// The TTL is stamped after the bounded stop with clock_timestamp, not
	// from the beginning of the transaction. Use the DB clock at fake-stop
	// completion so app/DB skew and commit latency cannot weaken the check.
	// The 250 ms delay still makes a now()-based regression observable.
	if stopDBTime.IsZero() {
		t.Fatal("fake stop did not record the DB clock")
	}
	if lease.ExpiresAt.Before(stopDBTime.Add(sessionStorageLeaseTTL - 100*time.Millisecond)) {
		t.Errorf("lease expiry = %s, want approximately TTL after DB stop completion at %s", lease.ExpiresAt, stopDBTime)
	}
	if lease.ExpiresAt.After(stopDBTime.Add(sessionStorageLeaseTTL + time.Second)) {
		t.Errorf("lease expiry = %s, want approximately TTL after DB stop completion at %s", lease.ExpiresAt, stopDBTime)
	}
	if got := ssStatus(t, pool, sessionID); got != models.SessionCreated {
		t.Errorf("same-owner row status = %q, want unchanged %q", got, models.SessionCreated)
	}
	if stops := rec.stopCalls(); len(stops) != 1 || stops[0] != [2]string{"ss-old-ns", "ss-old-pod"} {
		t.Errorf("runner StopSession calls = %v, want only ss-old-ns/ss-old-pod", stops)
	}
	if n := rec.startCount(); n != 0 {
		t.Errorf("runner StartSession calls during acquisition = %d, want 0", n)
	}
}

func TestSameOwnerExpiredLeaseRunningRefused(t *testing.T) {
	svc, pool := ssService(t)
	rec := ssWire(t, svc)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	const sessionID = "ses-same-owner-running"
	ssSeedSession(t, pool, sessionID, pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))
	if _, err := pool.Exec(ctx, `UPDATE agent_session SET status=$2 WHERE id=$1`, sessionID, models.SessionRunning); err != nil {
		t.Fatalf("mark same-owner session running: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO session_storage_lease (user_id, project_id, session_id, namespace, pod, expires_at)
		VALUES ($1,$2,$3,'ss-old-ns','ss-old-pod', now() - interval '1 hour')`,
		pgTestUserAlice, pgTestPrjOne, sessionID); err != nil {
		t.Fatalf("insert same-owner running lease: %v", err)
	}

	// Call the transactional helper directly: the outer acquisition has its
	// own running-session guard, while this pins the helper's defensive
	// same-owner branch as well.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin same-owner helper transaction: %v", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1), hashtext($2))`, pgTestUserAlice, pgTestPrjOne); err != nil {
		t.Fatalf("lock pair for same-owner helper: %v", err)
	}
	var projectAlive int
	if err := tx.QueryRow(ctx, `SELECT 1 FROM project WHERE id=$1 FOR SHARE`, pgTestPrjOne).Scan(&projectAlive); err != nil {
		t.Fatalf("lock project for same-owner helper: %v", err)
	}
	err = svc.acquireSessionStorageLeaseInTx(ctx, tx, pgTestUserAlice, pgTestPrjOne, sessionID)
	pgRequireErrKind(t, err, org.ErrConflict, "same-owner running lease refusal")
	if stops := rec.stopCalls(); len(stops) != 0 {
		t.Errorf("runner StopSession calls = %v, want none for a running owner", stops)
	}
	if got := ssStatus(t, pool, sessionID); got != models.SessionRunning {
		t.Errorf("same-owner status = %q, want running", got)
	}
	leases := ssLeaseRows(t, pool, pgTestUserAlice, pgTestPrjOne)
	if len(leases) != 1 || leases[0].SessionID != sessionID || leases[0].Namespace != "ss-old-ns" || leases[0].Pod != "ss-old-pod" {
		t.Errorf("lease after refused same-owner takeover = %+v, want original coordinates", leases)
	}
}

func TestSameOwnerExpiredLeaseRejectsHalfStampedCoordinates(t *testing.T) {
	svc, pool := ssService(t)
	rec := ssWire(t, svc)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	const sessionID = "ses-same-owner-half-stamped"
	ssSeedSession(t, pool, sessionID, pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))
	if _, err := pool.Exec(ctx, `
		INSERT INTO session_storage_lease (user_id, project_id, session_id, namespace, pod, expires_at)
		VALUES ($1,$2,$3,'ss-old-ns','', now() - interval '1 hour')`,
		pgTestUserAlice, pgTestPrjOne, sessionID); err != nil {
		t.Fatalf("insert half-stamped lease: %v", err)
	}

	_, err := svc.acquireSessionStorageLease(ctx, pgTestUserAlice, pgTestPrjOne, sessionID)
	pgRequireErrKind(t, err, org.ErrConflict, "half-stamped lease refusal")
	if !strings.Contains(err.Error(), "out-of-band") || !strings.Contains(err.Error(), "without confirming pod absence") {
		t.Errorf("half-stamped refusal = %q, want out-of-band confirmation and no implicit release", err)
	}
	if stops := rec.stopCalls(); len(stops) != 0 {
		t.Errorf("runner StopSession calls = %v, want none for incomplete coordinates", stops)
	}
	if got := ssStatus(t, pool, sessionID); got != models.SessionCreated {
		t.Errorf("session status after refused takeover = %q, want created", got)
	}
	leases := ssLeaseRows(t, pool, pgTestUserAlice, pgTestPrjOne)
	if len(leases) != 1 || leases[0].Namespace != "ss-old-ns" || leases[0].Pod != "" {
		t.Errorf("lease after refused half-stamped takeover = %+v, want original coordinates", leases)
	}
}
