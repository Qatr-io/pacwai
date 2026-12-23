package domain

// Focused PostgreSQL regression coverage for the project-teardown review:
// row/lease coordinate deduplication, the typed retryable abort contract,
// fail-closed nil-runner behavior, and the start-vs-project-deletion race.
//
// The concurrency test uses the existing pair advisory-lock seam as a
// deterministic barrier. While StartAgentSession is blocked on
// pg_advisory_xact_lock(hashtext(user_id), hashtext(project_id)), the test
// commits the project deletion, then releases the pair lock. The stale start
// must not cross the database boundary and acquire a lease for a project that
// no longer exists.
//
// OPT-IN: skips unless PACWAI_TEST_DB_URL names the disposable database, e.g.
//
//	PACWAI_TEST_DB_URL='postgres://pacwai:pacwai@127.0.0.1:55432/pacwai_m3_test?sslmode=disable' \
//	    go test ./internal/domain/ -run 'TestDeleteProjectDeduplicatesIdenticalRowAndLeaseCoordinates|TestDeleteProjectGatedTeardownFailureIsRetryableConflict|TestDeleteProjectWithoutSessionRunnerFailsClosed|TestStartPersistentSessionCannotAcquireLeaseAfterProjectDeleted' -p=1 -v

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
	"github.com/Qatr-io/pacwai/internal/runner"
)

type sptStartResult struct {
	session *models.AgentSession
	err     error
}

// TestDeleteProjectDeduplicatesIdenticalRowAndLeaseCoordinates pins both
// halves of the union rule for an (namespace, pod) named by an ephemeral
// session row AND its lease: the runner is called exactly once, and the lease
// OR-merges the row's ephemeral gate into a gated coordinate. The first phase
// proves the gate (an ephemeral row alone would remain best-effort); the retry
// proves the identical coordinate is still deduplicated on the successful pass.
func TestDeleteProjectDeduplicatesIdenticalRowAndLeaseCoordinates(t *testing.T) {
	svc, pool := ssService(t)
	rec := &sptAttemptRecorder{err: fmt.Errorf("delete pod: %w", runner.ErrSessionPodBusy)}
	svc.SetSessionRunner(rec)
	ctx := context.Background()

	// Deliberately asymmetric sources: the row is ephemeral, while the lease
	// carrying the same coordinates is always gated.
	sptSeedSessionWithPod(t, pool, "spt-race-ses", pgTestUserAlice, pgTestPrjOne,
		models.SessionRunning, "spt-race-ns", "spt-race-pod", false)
	sptSeedLease(t, pool, pgTestUserAlice, pgTestPrjOne, "spt-race-ses",
		"spt-race-ns", "spt-race-pod")

	if err := svc.DeleteProject(ctx, pgTestPrjOne); err == nil {
		t.Fatal("DeleteProject returned nil when the lease-backed copy of an identical row/lease pod could not be stopped; the lease must OR-merge the ephemeral row gate")
	}
	first := rec.attemptCalls()
	if len(first) != 1 || first[0] != [2]string{"spt-race-ns", "spt-race-pod"} {
		t.Fatalf("StopSession attempts while teardown is blocked = %v, want exactly one spt-race-ns/spt-race-pod call", first)
	}
	if n := sptProjectCount(t, pool, pgTestPrjOne); n != 1 {
		t.Errorf("project rows after gated abort = %d, want 1", n)
	}
	if n := sptSessionCount(t, pool, pgTestPrjOne); n != 1 {
		t.Errorf("agent_session rows after gated abort = %d, want 1", n)
	}
	if n := sptLeaseCount(t, pool, pgTestUserAlice, pgTestPrjOne); n != 1 {
		t.Errorf("lease rows after gated abort = %d, want 1", n)
	}

	// Retry with absence confirmed: the same single coordinate must still be
	// attempted exactly once before the project cascade and lease cleanup.
	rec.mu.Lock()
	rec.err = nil
	rec.mu.Unlock()
	if err := svc.DeleteProject(ctx, pgTestPrjOne); err != nil {
		t.Fatalf("retry DeleteProject after confirmed pod absence: %v", err)
	}
	all := rec.attemptCalls()
	if len(all) != 2 {
		t.Fatalf("total StopSession attempts across blocked and successful passes = %d, want 2 (one per pass), got %v", len(all), all)
	}
	second := all[1:]
	sptAssertStopSet(t, second, [2]string{"spt-race-ns", "spt-race-pod"})
	if n := sptProjectCount(t, pool, pgTestPrjOne); n != 0 {
		t.Errorf("project rows after confirmed teardown = %d, want 0", n)
	}
	if n := sptLeaseCount(t, pool, pgTestUserAlice, pgTestPrjOne); n != 0 {
		t.Errorf("lease rows after confirmed teardown = %d, want 0", n)
	}
}

// TestDeleteProjectGatedTeardownFailureIsRetryableConflict pins the public
// error contract for a gated teardown abort: it is a retryable domain conflict
// (409), not an untyped error that the API layer renders as a 500. The retained
// rows make the operation retryable; the typed kind makes that retry contract
// visible to callers.
func TestDeleteProjectGatedTeardownFailureIsRetryableConflict(t *testing.T) {
	svc, pool := ssService(t)
	rec := &sptAttemptRecorder{err: fmt.Errorf("delete pod: %w", runner.ErrSessionPodBusy)}
	svc.SetSessionRunner(rec)
	ctx := context.Background()

	sptSeedSessionWithPod(t, pool, "spt-conflict-ses", pgTestUserAlice, pgTestPrjOne,
		models.SessionRunning, "spt-conflict-ns", "spt-conflict-pod", true)
	sptSeedLease(t, pool, pgTestUserAlice, pgTestPrjOne, "spt-conflict-ses",
		"spt-conflict-ns", "spt-conflict-pod")

	err := svc.DeleteProject(ctx, pgTestPrjOne)
	pgRequireErrKind(t, err, org.ErrConflict, "gated project teardown abort")
	if n := sptProjectCount(t, pool, pgTestPrjOne); n != 1 {
		t.Errorf("project rows after typed conflict = %d, want 1", n)
	}
}

// TestDeleteProjectWithoutSessionRunnerFailsClosed pins the nil-runner rule
// already stated by the teardown contract: when durable coordinates exist but
// this process cannot address the runner, deletion must not cascade past an
// unconfirmed pod.
func TestDeleteProjectWithoutSessionRunnerFailsClosed(t *testing.T) {
	svc, pool := ssService(t)
	svc.SetSessionRunner(nil)
	ctx := context.Background()

	sptSeedSessionWithPod(t, pool, "spt-nil-ses", pgTestUserAlice, pgTestPrjOne,
		models.SessionRunning, "spt-nil-ns", "spt-nil-pod", true)
	sptSeedLease(t, pool, pgTestUserAlice, pgTestPrjOne, "spt-nil-ses",
		"spt-nil-ns", "spt-nil-pod")

	if err := svc.DeleteProject(ctx, pgTestPrjOne); err == nil {
		t.Fatal("DeleteProject with recorded coordinates and a nil session runner returned nil; it must fail closed before the cascade")
	}
	if n := sptProjectCount(t, pool, pgTestPrjOne); n != 1 {
		t.Errorf("project rows after nil-runner abort = %d, want 1", n)
	}
	if n := sptLeaseCount(t, pool, pgTestUserAlice, pgTestPrjOne); n != 1 {
		t.Errorf("lease rows after nil-runner abort = %d, want 1", n)
	}
}

// TestStartPersistentSessionCannotAcquireLeaseAfterProjectDeleted is the
// deterministic start-vs-deletion race.
//
// The test connection holds the existing pair advisory lock, so a persistent
// start is known to be waiting at the exact acquisition seam (verified through
// pg_locks, not a sleep). The project is then deleted while the start remains
// blocked. Releasing the pair lock exposes the start/delete race: acquisition
// takes the project row FOR SHARE after the pair lock and rechecks that both
// the project and session still exist. DeleteProject takes the project row FOR
// UPDATE in its final transaction, so the stale start must either observe the
// cascade and refuse, or commit its lease before deletion rechecks it.
func TestStartPersistentSessionCannotAcquireLeaseAfterProjectDeleted(t *testing.T) {
	svc, pool := ssService(t)
	ssSeedDefaultProvider(t, svc)
	rec := ssWire(t, svc)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	ssEnablePersistence(t, pool, "1Gi", "50Gi")
	ssSeedSession(t, pool, "spt-stale-start", pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))

	lockConn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire pair-lock barrier connection: %v", err)
	}
	lockReleased := false
	releasePairLock := func() {
		if lockReleased {
			return
		}
		lockReleased = true
		if _, err := lockConn.Exec(ctx, `SELECT pg_advisory_unlock(hashtext($1), hashtext($2))`,
			pgTestUserAlice, pgTestPrjOne); err != nil {
			t.Errorf("release pair advisory lock: %v", err)
		}
		lockConn.Release()
	}
	defer releasePairLock()

	if _, err := lockConn.Exec(ctx, `SELECT pg_advisory_lock(hashtext($1), hashtext($2))`,
		pgTestUserAlice, pgTestPrjOne); err != nil {
		t.Fatalf("hold pair advisory lock: %v", err)
	}

	returned := make(chan struct{})
	started := make(chan sptStartResult, 1)
	go func() {
		defer close(returned)
		session, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "spt-stale-start")
		started <- sptStartResult{session: session, err: err}
	}()

	sptWaitForPairAdvisoryLockWait(ctx, t, pool, pgTestUserAlice, pgTestPrjOne, returned)

	// The project deletion completes while the stale start is still blocked on
	// the pair mutex. A created session with no active lease or pod coordinates
	// is safe to delete; the race guard belongs on the late lease acquisition.
	if err := svc.DeleteProject(ctx, pgTestPrjOne); err != nil {
		t.Fatalf("DeleteProject while persistent start waits on pair lock: %v", err)
	}
	if n := sptProjectCount(t, pool, pgTestPrjOne); n != 0 {
		t.Fatalf("project rows before releasing stale start = %d, want 0", n)
	}

	// Now the blocked start wins the pair lock. It must observe that the project
	// is gone and must not create a lease or pod.
	releasePairLock()
	var result sptStartResult
	select {
	case result = <-started:
	case <-ctx.Done():
		t.Fatalf("wait for stale persistent start: %v", ctx.Err())
	}
	if result.err == nil {
		t.Error("stale StartAgentSession after project deletion returned nil, want a domain error")
	} else {
		t.Logf("stale start was correctly rejected: %T: %v", result.err, result.err)
	}
	if n := rec.startCount(); n != 0 {
		t.Errorf("runner StartSession calls after project deletion = %d, want 0 (stale start crossed the acquisition seam)", n)
	}
	if n := sptLeaseCount(t, pool, pgTestUserAlice, pgTestPrjOne); n != 0 {
		t.Errorf("session_storage_lease rows for deleted project = %d, want 0 (stale start acquired a lease after deletion)", n)
	}
	if n := sptSessionCount(t, pool, pgTestPrjOne); n != 0 {
		t.Errorf("agent_session rows for deleted project = %d, want 0", n)
	}
}

// sptWaitForPairAdvisoryLockWait polls PostgreSQL's lock view until the
// caller's StartAgentSession is observably waiting on the exact pair key. This
// is synchronization through database state, not a timing assumption.
func sptWaitForPairAdvisoryLockWait(ctx context.Context, t *testing.T, pool *pgxpool.Pool, userID, projectID string, returned <-chan struct{}) {
	t.Helper()
	const query = `
		SELECT count(*)
		FROM pg_locks
		WHERE locktype = 'advisory'
		  AND NOT granted
		  AND classid = hashtext($1)::oid
		  AND objid = hashtext($2)::oid
		  AND objsubid = 2`
	deadline := time.Now().Add(5 * time.Second)
	for {
		var waiting int
		if err := pool.QueryRow(ctx, query, userID, projectID).Scan(&waiting); err != nil {
			t.Fatalf("query pg_locks for pair advisory-lock waiter: %v", err)
		}
		if waiting > 0 {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatal("StartAgentSession did not reach the pair advisory lock within 5s; cannot deterministically stage the deletion race")
		}
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-returned:
			timer.Stop()
			t.Fatal("StartAgentSession returned before reaching the pair advisory lock; cannot deterministically stage the deletion race")
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			t.Fatalf("wait for StartAgentSession to reach pair advisory lock: %v", ctx.Err())
		}
	}
}
