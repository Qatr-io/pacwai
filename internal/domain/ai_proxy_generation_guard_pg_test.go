package domain

// PostgreSQL regression coverage for generation-safe AI-proxy lifecycle
// transitions. All database tests use ssService's isolated schema in the
// approved pacwai_m3_test database; no cluster calls are used. The quota race
// is staged with an explicit advisory-lock barrier.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

func TestAIProxyPreReservationErrorMarkGuardsNewerState(t *testing.T) {
	svc, pool := ssService(t)
	provider := aiplxSetup(t, svc, pool)
	ctx := context.Background()

	t.Run("valid created generation is untouched", func(t *testing.T) {
		const sessionID = "aig-mark-created"
		ssSeedSession(t, pool, sessionID, pgTestUserAlice, pgTestPrjOne, false, nil)
		aiplxInstallCreatedGeneration(t, pool, sessionID, provider, "aig-newer-created")

		if err := svc.markAgentSessionError(ctx, pgTestUserAlice, pgTestPrjOne, sessionID); err != nil {
			t.Fatalf("markAgentSessionError: %v", err)
		}
		if got := ssStatus(t, pool, sessionID); got != models.SessionCreated {
			t.Errorf("status = %q, want newer created generation", got)
		}
		aiplxRequireReservation(t, pool, sessionID,
			aiplxNewerGeneration("aig-newer-created", provider), true)
	})

	t.Run("running generation is untouched", func(t *testing.T) {
		const sessionID = "aig-mark-running"
		ssSeedSession(t, pool, sessionID, pgTestUserAlice, pgTestPrjOne, false, nil)
		aiplxInstallRunningGeneration(t, pool, sessionID, provider, "aig-newer-running")

		if err := svc.markAgentSessionError(ctx, pgTestUserAlice, pgTestPrjOne, sessionID); err != nil {
			t.Fatalf("markAgentSessionError: %v", err)
		}
		if got := ssStatus(t, pool, sessionID); got != models.SessionRunning {
			t.Errorf("status = %q, want running generation", got)
		}
		aiplxRequireReservation(t, pool, sessionID,
			aiplxNewerGeneration("aig-newer-running", provider), false)
	})

	t.Run("expired residue is still cleared", func(t *testing.T) {
		const sessionID = "aig-mark-expired"
		ssSeedSession(t, pool, sessionID, pgTestUserAlice, pgTestPrjOne, false, nil)
		aiplxReserve(t, svc, provider, sessionID)
		if _, err := pool.Exec(ctx, `
			UPDATE agent_session SET ai_start_expires_at=now()-interval '1 minute'
			WHERE id=$1`, sessionID); err != nil {
			t.Fatalf("expire reservation: %v", err)
		}

		if err := svc.markAgentSessionError(ctx, pgTestUserAlice, pgTestPrjOne, sessionID); err != nil {
			t.Fatalf("markAgentSessionError: %v", err)
		}
		if got := ssStatus(t, pool, sessionID); got != models.SessionError {
			t.Errorf("status = %q, want error after expired-residue cleanup", got)
		}
		if n := aiplxNullReservationFieldCount(t, pool, sessionID); n != 7 {
			t.Errorf("NULL reservation fields = %d, want 7", n)
		}
	})
}

func TestAIProxyLeaseGenerationGuardsStaleStart(t *testing.T) {
	svc, pool := ssService(t)
	ctx := context.Background()
	const sessionID = "aig-lease-generation"
	ssSeedSession(t, pool, sessionID, pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))

	firstExpiry, err := svc.acquireSessionStorageLease(ctx, pgTestUserAlice, pgTestPrjOne, sessionID)
	if err != nil {
		t.Fatalf("acquire first lease: %v", err)
	}
	if firstExpiry.IsZero() {
		t.Fatal("acquisition returned a zero lease generation")
	}

	// Stage the stop+restart ABA without relying on clock resolution: L2 has
	// the same session_id but a different acquisition generation and coordinates.
	secondExpiry := firstExpiry.Add(time.Minute)
	if _, err := pool.Exec(ctx, `DELETE FROM session_storage_lease WHERE user_id=$1 AND project_id=$2`,
		pgTestUserAlice, pgTestPrjOne); err != nil {
		t.Fatalf("delete first lease: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO session_storage_lease (user_id,project_id,session_id,namespace,pod,expires_at)
		VALUES ($1,$2,$3,'new-ns','new-pod',$4)`,
		pgTestUserAlice, pgTestPrjOne, sessionID, secondExpiry); err != nil {
		t.Fatalf("install replacement lease: %v", err)
	}

	if err := svc.releaseSessionStorageLease(ctx, pgTestUserAlice, pgTestPrjOne, sessionID, firstExpiry); err != nil {
		t.Fatalf("stale release: %v", err)
	}
	leases := ssLeaseRows(t, pool, pgTestUserAlice, pgTestPrjOne)
	if len(leases) != 1 || !leases[0].ExpiresAt.Equal(secondExpiry) || leases[0].Namespace != "new-ns" || leases[0].Pod != "new-pod" {
		t.Fatalf("stale release changed replacement lease: %+v", leases)
	}

	pgRequireErrKind(t, svc.recordSessionStorageLeasePod(ctx, pgTestUserAlice, pgTestPrjOne,
		sessionID, "stale-ns", "stale-pod", firstExpiry), org.ErrConflict, "stale lease pod stamp")
	leases = ssLeaseRows(t, pool, pgTestUserAlice, pgTestPrjOne)
	if len(leases) != 1 || leases[0].Namespace != "new-ns" || leases[0].Pod != "new-pod" {
		t.Fatalf("stale stamp changed replacement lease: %+v", leases)
	}

	if err := svc.recordSessionStorageLeasePod(ctx, pgTestUserAlice, pgTestPrjOne,
		sessionID, "current-ns", "current-pod", secondExpiry); err != nil {
		t.Fatalf("current lease pod stamp: %v", err)
	}
	if err := svc.releaseSessionStorageLease(ctx, pgTestUserAlice, pgTestPrjOne, sessionID, secondExpiry); err != nil {
		t.Fatalf("current release: %v", err)
	}
	if n := sptLeaseCount(t, pool, pgTestUserAlice, pgTestPrjOne); n != 0 {
		t.Errorf("lease rows after current release = %d, want 0", n)
	}
}

type aiGenerationStartResult struct {
	session *models.AgentSession
	err     error
}

// TestAIProxyReservationFailureReleasesAcquiredLease drives the public start
// path through a deterministic quota race. The test holds the user quota
// advisory lock, so the start has already acquired its persistent lease and is
// blocked immediately before reservation. Three running rows are then committed
// before the lock is released; the reservation must fail and release exactly
// that lease generation without calling the runner.
func TestAIProxyReservationFailureReleasesAcquiredLease(t *testing.T) {
	svc, pool := ssService(t)
	ssEnablePersistence(t, pool, "1Gi", "50Gi")
	_ = aiplxSetup(t, svc, pool)
	rec := ssWire(t, svc)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	const sessionID = "aig-reservation-release"
	ssSeedSession(t, pool, sessionID, pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))

	lockConn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire quota-lock connection: %v", err)
	}
	defer lockConn.Release()
	lockTx, err := lockConn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin quota lock: %v", err)
	}
	defer func() { _ = lockTx.Rollback(context.WithoutCancel(context.Background())) }()
	if _, err := lockTx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, pgTestUserAlice); err != nil {
		t.Fatalf("hold user quota lock: %v", err)
	}

	results := make(chan aiGenerationStartResult, 1)
	go func() {
		session, startErr := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, sessionID)
		results <- aiGenerationStartResult{session: session, err: startErr}
	}()

	// The lease row proves that the start passed its preliminary quota check and
	// acquired L1. The externally held user lock keeps it before reservation.
	waitDeadline := time.Now().Add(10 * time.Second)
	for {
		var count int
		if err := pool.QueryRow(ctx, `
			SELECT count(*) FROM session_storage_lease
			WHERE user_id=$1 AND project_id=$2 AND session_id=$3`,
			pgTestUserAlice, pgTestPrjOne, sessionID).Scan(&count); err != nil {
			t.Fatalf("wait for acquired lease: %v", err)
		}
		if count == 1 {
			break
		}
		if time.Now().After(waitDeadline) {
			t.Fatal("start did not acquire the persistent lease before the quota barrier")
		}
		time.Sleep(10 * time.Millisecond)
	}

	for i := 0; i < maxActiveSessionsPerUser; i++ {
		blockerID := fmt.Sprintf("aig-quota-blocker-%d", i)
		ssSeedSession(t, pool, blockerID, pgTestUserAlice, pgTestPrjOne, false, nil)
		if _, err := pool.Exec(ctx, `UPDATE agent_session SET status='running' WHERE id=$1`, blockerID); err != nil {
			t.Fatalf("stage quota blocker %s: %v", blockerID, err)
		}
	}
	if err := lockTx.Commit(ctx); err != nil {
		t.Fatalf("release quota lock: %v", err)
	}

	var result aiGenerationStartResult
	select {
	case result = <-results:
	case <-ctx.Done():
		t.Fatalf("start did not finish after quota barrier: %v", ctx.Err())
	}
	if result.session != nil {
		t.Errorf("StartAgentSession returned session %+v, want nil", result.session)
	}
	pgRequireErrKind(t, result.err, org.ErrConflict, "quota conflict after lease acquisition")
	if n := rec.startCount(); n != 0 {
		t.Errorf("runner StartSession calls = %d, want 0", n)
	}
	if n := sptLeaseCount(t, pool, pgTestUserAlice, pgTestPrjOne); n != 0 {
		t.Errorf("lease rows after definite reservation failure = %d, want 0", n)
	}
}
