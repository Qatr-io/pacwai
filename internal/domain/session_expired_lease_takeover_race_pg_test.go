package domain

// Focused PostgreSQL regression coverage for the expired-lease takeover race.
//
// The interleaving is deterministic: the old session's completion UPDATE is
// made to queue on an externally held row lock; the lease is then expired; a
// second start is made to queue its conditional owner fence behind that first
// waiter; only then is the row lock released. PostgreSQL therefore guarantees
// that A commits created -> running before B's fence UPDATE resumes. This uses
// pg_stat_activity as the synchronization barrier, never a sleep-based race.
//
// OPT-IN: skips unless PACWAI_TEST_DB_URL names the disposable database, e.g.
//
//	PACWAI_TEST_DB_URL='postgres://pacwai:pacwai@127.0.0.1:55432/pacwai_m3_test?sslmode=disable' \
//	    go test ./internal/domain/ -run TestExpiredLeaseTakeoverCannotStealRunningSession -p=1 -v

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
	"github.com/Qatr-io/pacwai/internal/runner"
)

type selRaceStartResult struct {
	session *models.AgentSession
	err     error
}

// TestExpiredLeaseTakeoverCannotStealRunningSession pins the fail-closed
// contract for expired-lease takeover: when A's completion commits created ->
// running while B's conditional owner fence is queued, B must not mark A error.
// B must receive a retryable conflict, must not stop or start a pod through the
// runner, and the lease must remain with A.
func TestExpiredLeaseTakeoverCannotStealRunningSession(t *testing.T) {
	svc, pool := ssService(t)
	ssSeedDefaultProvider(t, svc)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	aEnteredRunner := make(chan runner.SessionRequest, 1)
	releaseARunner := make(chan struct{})
	rec := &ssHookRecorder{}
	rec.onStart = func(req runner.SessionRequest) {
		aEnteredRunner <- req
		select {
		case <-releaseARunner:
		case <-ctx.Done():
		}
	}
	svc.SetSessionRunner(rec)

	ssEnablePersistence(t, pool, "1Gi", "50Gi")
	ssSeedSession(t, pool, "sel-race-a", pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))

	// Hold A's session row externally before its real StartAgentSession can
	// perform its completion UPDATE. The fake runner hook prevents A from
	// racing ahead of this lock acquisition.
	lockConn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire session-row barrier connection: %v", err)
	}
	lockReleased := false
	releaseRowLock := func() {
		if lockReleased {
			return
		}
		lockReleased = true
		if _, err := lockConn.Exec(ctx, `ROLLBACK`); err != nil {
			t.Errorf("release session-row barrier: %v", err)
		}
		lockConn.Release()
	}
	defer releaseRowLock()

	if _, err := lockConn.Exec(ctx, `BEGIN`); err != nil {
		t.Fatalf("begin session-row barrier transaction: %v", err)
	}
	if _, err := lockConn.Exec(ctx, `
		SELECT status FROM agent_session WHERE id=$1 FOR UPDATE`, "sel-race-a"); err != nil {
		t.Fatalf("lock A session row: %v", err)
	}

	aReturned := make(chan struct{})
	aResults := make(chan selRaceStartResult, 1)
	go func() {
		defer close(aReturned)
		session, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "sel-race-a")
		aResults <- selRaceStartResult{session: session, err: err}
	}()

	// Let A enter the real start path, then hold it at the completion UPDATE.
	select {
	case <-aEnteredRunner:
	case <-ctx.Done():
		t.Fatalf("wait for A to enter StartSession: %v", ctx.Err())
	}
	close(releaseARunner)
	selWaitForAgentSessionUpdateWaiters(ctx, t, pool, 1, aReturned, false)

	// Expire A's now-stamped lease while A's completion is observably queued.
	// B's transactional fence will encounter that completion before A commits
	// running; if A commits first, the fence must refuse the takeover.
	if _, err := pool.Exec(ctx, `
		UPDATE session_storage_lease
		SET expires_at = now() - interval '1 hour'
		WHERE user_id=$1 AND project_id=$2 AND session_id=$3`,
		pgTestUserAlice, pgTestPrjOne, "sel-race-a"); err != nil {
		t.Fatalf("expire A's lease while completion is queued: %v", err)
	}

	ssSeedSession(t, pool, "sel-race-b", pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))
	bReturned := make(chan struct{})
	bResults := make(chan selRaceStartResult, 1)
	go func() {
		defer close(bReturned)
		session, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "sel-race-b")
		bResults <- selRaceStartResult{session: session, err: err}
	}()

	// Wait until B's conditional fence UPDATE queues behind A. B may instead
	// observe A's committed running status and return before issuing that
	// UPDATE; either database-observable outcome is safe after A is queued first.
	selWaitForAgentSessionUpdateWaiters(ctx, t, pool, 2, bReturned, true)
	releaseRowLock()

	var aResult selRaceStartResult
	select {
	case aResult = <-aResults:
	case <-ctx.Done():
		t.Fatalf("wait for A's queued completion: %v", ctx.Err())
	}
	if aResult.err != nil {
		t.Errorf("StartAgentSession(A) after releasing row lock = %v, want nil", aResult.err)
	}
	if aResult.session != nil && aResult.session.Status != models.SessionRunning {
		t.Errorf("A returned status = %q, want %q", aResult.session.Status, models.SessionRunning)
	}

	var bResult selRaceStartResult
	select {
	case bResult = <-bResults:
	case <-ctx.Done():
		t.Fatalf("wait for B's takeover attempt: %v", ctx.Err())
	}
	if bResult.err == nil {
		t.Errorf("StartAgentSession(B) after A committed running = nil, want retryable *org.Error with kind org.ErrConflict")
	} else {
		var orgErr *org.Error
		if !errors.As(bResult.err, &orgErr) {
			t.Errorf("B takeover error = %T (%v), want *org.Error", bResult.err, bResult.err)
		} else if orgErr.Kind != org.ErrConflict {
			t.Errorf("B takeover error kind = %d, want org.ErrConflict (%d): %v", orgErr.Kind, org.ErrConflict, bResult.err)
		}
	}

	if got := ssStatus(t, pool, "sel-race-a"); got != models.SessionRunning {
		t.Errorf("A status after takeover race = %q, want %q (B must not mark the live owner error)", got, models.SessionRunning)
	}
	if got := ssStatus(t, pool, "sel-race-b"); got != models.SessionCreated {
		t.Errorf("B status after refused takeover = %q, want %q (refusal occurs before runner)", got, models.SessionCreated)
	}
	if n := rec.startCount(); n != 1 {
		t.Errorf("runner StartSession calls = %d, want 1 (only A; B must never reach the runner)", n)
	}
	if stops := rec.stopCalls(); len(stops) != 0 {
		t.Errorf("runner StopSession calls = %v, want none (B must not stop A's live pod)", stops)
	}
	leases := ssLeaseRows(t, pool, pgTestUserAlice, pgTestPrjOne)
	if len(leases) != 1 || leases[0].SessionID != "sel-race-a" {
		t.Errorf("lease rows after takeover race = %+v, want exactly one row still owned by sel-race-a", leases)
	}
}

// selWaitForAgentSessionUpdateWaiters polls PostgreSQL until the requested
// number of agent_session UPDATEs is observably waiting on a row lock. When
// allowEarlyReturn is true, a start that refuses before its UPDATE is queued is
// also a valid outcome; otherwise an early return is a staging failure. This is
// database-state synchronization, not a timing heuristic.
func selWaitForAgentSessionUpdateWaiters(ctx context.Context, t *testing.T, pool *pgxpool.Pool, want int, returned <-chan struct{}, allowEarlyReturn bool) {
	t.Helper()
	const query = `
		SELECT count(*)
		FROM pg_stat_activity
		WHERE datname = current_database()
		  AND backend_type = 'client backend'
		  AND query ~ '^[[:space:]]*UPDATE agent_session SET status[[:space:]]*='
		  AND wait_event_type = 'Lock'`
	deadline := time.Now().Add(5 * time.Second)
	for {
		if allowEarlyReturn {
			select {
			case <-returned:
				return
			default:
			}
		}
		var waiting int
		if err := pool.QueryRow(ctx, query).Scan(&waiting); err != nil {
			t.Fatalf("query pg_stat_activity for queued agent_session UPDATE: %v", err)
		}
		if waiting >= want {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("only %d queued agent_session UPDATE(s), want %d; cannot deterministically stage the takeover race", waiting, want)
		}
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-returned:
			timer.Stop()
			if allowEarlyReturn {
				return
			}
			t.Fatal("StartAgentSession returned before its UPDATE queued; cannot deterministically stage the takeover race")
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			t.Fatalf("wait for queued agent_session UPDATE: %v", ctx.Err())
		}
	}
}
