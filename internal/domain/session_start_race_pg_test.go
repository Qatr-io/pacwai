package domain

// Focused PostgreSQL regression coverage for the start-vs-stop/delete and
// lease-TTL races of the foundation slice (review follow-up). Every test
// stages its interleaving DETERMINISTICALLY — through a fake-runner hook
// that fires inside the start/teardown window, or through a direct row
// mutation — never through sleep-based races.
//
// The pinned behaviours:
//
//   - the lease stamp (recordSessionStorageLeasePod) checks RowsAffected: a
//     concurrent stop that deleted the pair's lease mid-start makes the
//     stamp match zero rows, and the start must tear the returned pod down
//     instead of leaving a pod with no durable coordinate record;
//   - the completion UPDATE is optimistic (status observed at entry): a row
//     moved mid-start (stopped/deleted) matches zero rows — the start must
//     not resurrect it, must tear the pod down and release the lease only
//     after the teardown confirmed absence;
//   - DeleteProject aborts retryably when an UNEXPIRED lease carries no pod
//     coordinates (a start is in flight), and when a gated coordinate
//     appeared or changed between the stop pass and the final transaction
//     (subset recheck). A confirmed-gone coordinate still named by the
//     retained rows does NOT block; removals are safe; ephemeral coordinates
//     stay best-effort.
//
// Residual race NOT claimed solved here: an ephemeral in-flight start during
// a project deletion is compensated by the same zero-row path, but a process
// crash between the runner's response and the compensation leaves the
// ephemeral pod without a durable record. For persistent starts, the
// acquisition expiry is the per-attempt generation fence on stamp, release
// and completion; acquisitions are serialized by the pair lock and each new
// acquisition writes a later expiry, so a stop+restart ABA cannot reuse the
// old generation.
//
// OPT-IN: skips unless PACWAI_TEST_DB_URL names the disposable database, e.g.
//
//	PACWAI_TEST_DB_URL='postgres://pacwai:pacwai@127.0.0.1:55432/pacwai_m3_test?sslmode=disable' \
//	    go test ./internal/domain/ -run 'TestStopDuringPersistentStart|TestPersistentStartStatusGuard|TestDeleteProjectAbortsWhen' -p=1 -v

import (
	"context"
	"testing"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
	"github.com/Qatr-io/pacwai/internal/runner"
)

// ssHookRecorder extends the recording fake with a StartSession hook. The
// hook runs synchronously inside the start, between the committed lease
// acquisition and the pod stamp — exactly the window a concurrent
// stop/delete hits.
type ssHookRecorder struct {
	ssRecorder
	onStart func(runner.SessionRequest)
}

var _ runner.SessionRunner = (*ssHookRecorder)(nil)

func (r *ssHookRecorder) StartSession(ctx context.Context, req runner.SessionRequest) (string, string, error) {
	if r.onStart != nil {
		r.onStart(req)
	}
	return r.ssRecorder.StartSession(ctx, req)
}

// ssStopHookRecorder extends the recording fake with a StopSession hook that
// fires BEFORE the stop is recorded, so a test can mutate the DB between the
// teardown pass's read and the final transaction's recheck.
type ssStopHookRecorder struct {
	ssRecorder
	onStop func(ns, pod string)
}

var _ runner.SessionRunner = (*ssStopHookRecorder)(nil)

func (r *ssStopHookRecorder) StopSession(ctx context.Context, ns, pod string) error {
	if r.onStop != nil {
		r.onStop(ns, pod)
	}
	return r.ssRecorder.StopSession(ctx, ns, pod)
}

// TestStopDuringPersistentStartTearsDownPod pins the rowcount compensation
// for the crash-window race: a concurrent stop deletes the pair's lease
// WHILE the start's runner call is in flight. The lease stamp then matches
// zero rows — the pod would have no durable coordinate record — so the start
// must tear the returned pod down and fail, never record a running session.
func TestStopDuringPersistentStartTearsDownPod(t *testing.T) {
	svc, pool := ssService(t)
	ssSeedDefaultProvider(t, svc)
	rec := &ssHookRecorder{}
	rec.onStart = func(req runner.SessionRequest) {
		// Simulate the concurrent stop's lease release landing between the
		// acquisition (committed) and the runner's response.
		if _, err := pool.Exec(context.Background(), `
			DELETE FROM session_storage_lease WHERE user_id=$1 AND project_id=$2 AND session_id=$3`,
			pgTestUserAlice, pgTestPrjOne, req.SessionID); err != nil {
			t.Errorf("hook: delete lease mid-start: %v", err)
		}
	}
	svc.SetSessionRunner(rec)
	ctx := context.Background()

	ssEnablePersistence(t, pool, "1Gi", "50Gi")
	ssSeedSession(t, pool, "ses-race-a", pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))

	sess, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "ses-race-a")
	if sess != nil {
		t.Errorf("StartAgentSession with the lease deleted mid-flight returned session %+v, want nil", sess)
	}
	pgRequireErrKind(t, err, org.ErrConflict, "start with lease deleted mid-flight")

	// The returned pod was torn down (orphan compensation), and the guarded
	// release could not evict anything (the lease was already gone).
	wantPod := "ss-pod-ses-race-a"
	if stops := rec.stopCalls(); !sptStopContains(stops, "ss-ns", wantPod) {
		t.Errorf("runner StopSession calls = %v, want the orphaned pod ss-ns/%s", stops, wantPod)
	}
	if n := sptLeaseCount(t, pool, pgTestUserAlice, pgTestPrjOne); n != 0 {
		t.Errorf("lease rows after refused start = %d, want 0", n)
	}
	if got := ssStatus(t, pool, "ses-race-a"); got == models.SessionRunning {
		t.Errorf("session status = %q, want NOT running (the start must not resurrect a session stopped mid-flight)", got)
	}
}

// TestPersistentStartStatusGuardRejectsMidStartStateChange pins the
// optimistic completion UPDATE: the row's status moves while the start's
// runner call is in flight (a concurrent stop), so the completion UPDATE's
// status guard matches zero rows instead of resurrecting the session as
// running. The returned pod is torn down, the lease is released only after
// the confirmed absence, and the refusal is a retryable conflict.
func TestPersistentStartStatusGuardRejectsMidStartStateChange(t *testing.T) {
	svc, pool := ssService(t)
	ssSeedDefaultProvider(t, svc)
	rec := &ssHookRecorder{}
	rec.onStart = func(req runner.SessionRequest) {
		// Simulate the concurrent stop's row move. The stop's own lease
		// release is deliberately NOT staged: this isolates the completion
		// UPDATE's status guard — the lease stamp still succeeds.
		if _, err := pool.Exec(context.Background(), `
			UPDATE agent_session SET status=$2 WHERE id=$1`,
			req.SessionID, models.SessionStopped); err != nil {
			t.Errorf("hook: move session status mid-start: %v", err)
		}
	}
	svc.SetSessionRunner(rec)
	ctx := context.Background()

	ssEnablePersistence(t, pool, "1Gi", "50Gi")
	ssSeedSession(t, pool, "ses-race-b", pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))

	sess, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "ses-race-b")
	if sess != nil {
		t.Errorf("StartAgentSession with the row status moved mid-flight returned session %+v, want nil", sess)
	}
	pgRequireErrKind(t, err, org.ErrConflict, "start with row status moved mid-flight")

	wantPod := "ss-pod-ses-race-b"
	if stops := rec.stopCalls(); !sptStopContains(stops, "ss-ns", wantPod) {
		t.Errorf("runner StopSession calls = %v, want the orphaned pod ss-ns/%s", stops, wantPod)
	}
	if n := sptLeaseCount(t, pool, pgTestUserAlice, pgTestPrjOne); n != 0 {
		t.Errorf("lease rows after refused start = %d, want 0 (release after confirmed absence)", n)
	}
	if got := ssStatus(t, pool, "ses-race-b"); got != models.SessionStopped {
		t.Errorf("session status = %q, want %q (the mid-start stop wins; the start must not resurrect)", got, models.SessionStopped)
	}
}

// TestDeleteProjectAbortsWhenInFlightStartHoldsEmptyCoordinateLease pins the
// delete-side in-flight guard: an UNEXPIRED lease without pod coordinates
// means a persistent start is between acquisition and the runner's response.
// Cascading now would delete the session row out from under that start, so
// the deletion aborts retryably with everything retained.
func TestDeleteProjectAbortsWhenInFlightStartHoldsEmptyCoordinateLease(t *testing.T) {
	svc, pool := ssService(t)
	ssWire(t, svc)
	ctx := context.Background()

	ssSeedSession(t, pool, "ses-inflight", pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))
	if _, err := pool.Exec(ctx, `
		INSERT INTO session_storage_lease (user_id, project_id, session_id, namespace, pod, expires_at)
		VALUES ($1,$2,$3,'','', now() + interval '5 minutes')`,
		pgTestUserAlice, pgTestPrjOne, "ses-inflight"); err != nil {
		t.Fatalf("insert in-flight empty-coordinate lease: %v", err)
	}

	err := svc.DeleteProject(ctx, pgTestPrjOne)
	pgRequireErrKind(t, err, org.ErrConflict, "delete with in-flight empty-coordinate lease")

	if n := sptProjectCount(t, pool, pgTestPrjOne); n != 1 {
		t.Errorf("project rows after aborted delete = %d, want 1", n)
	}
	if n := sptSessionCount(t, pool, pgTestPrjOne); n != 1 {
		t.Errorf("agent_session rows after aborted delete = %d, want 1", n)
	}
	if n := sptLeaseCount(t, pool, pgTestUserAlice, pgTestPrjOne); n != 1 {
		t.Errorf("lease rows after aborted delete = %d, want 1", n)
	}
}

// TestDeleteProjectAbortsWhenGatedCoordinateAppearsDuringStopPass pins the
// subset recheck: a gated pod coordinate that appeared (or changed) BETWEEN
// the stop pass and the final transaction was never confirmed gone, so the
// deletion aborts retryably instead of cascading past it. With the hook
// cleared, the retry stops the new coordinate, confirms it, and completes —
// the retained rows ARE the retry record.
func TestDeleteProjectAbortsWhenGatedCoordinateAppearsDuringStopPass(t *testing.T) {
	svc, pool := ssService(t)
	rec := &ssStopHookRecorder{}
	hooked := false
	rec.onStop = func(ns, pod string) {
		if hooked {
			return
		}
		hooked = true
		// Simulate a start progressing between the passes: a NEW lease with
		// fresh coordinates appears after the stop pass read the state.
		if _, err := pool.Exec(context.Background(), `
			INSERT INTO session_storage_lease (user_id, project_id, session_id, namespace, pod, expires_at)
			VALUES ($1,$2,$3,'ss-new-ns','ss-new-pod', now() + interval '5 minutes')`,
			pgTestUserAlice, pgTestPrjOne, "ses-inflight"); err != nil {
			t.Errorf("hook: insert new-coordinate lease: %v", err)
		}
	}
	svc.SetSessionRunner(rec)
	ctx := context.Background()

	sptSeedSessionWithPod(t, pool, "ses-orig", pgTestUserAlice, pgTestPrjOne, models.SessionRunning, "ss-orig-ns", "ss-orig-pod", true)

	err := svc.DeleteProject(ctx, pgTestPrjOne)
	pgRequireErrKind(t, err, org.ErrConflict, "delete with coordinate appearing during the stop pass")
	if n := sptProjectCount(t, pool, pgTestPrjOne); n != 1 {
		t.Errorf("project rows after aborted delete = %d, want 1", n)
	}
	if n := sptSessionCount(t, pool, pgTestPrjOne); n != 1 {
		t.Errorf("agent_session rows after aborted delete = %d, want 1", n)
	}

	// Retry with the hook cleared: the stop pass now confirms BOTH the
	// original and the appeared coordinate, the subset recheck passes and the
	// cascade completes.
	rec.onStop = nil
	if err := svc.DeleteProject(ctx, pgTestPrjOne); err != nil {
		t.Fatalf("retry DeleteProject after the in-flight start settled: %v", err)
	}
	if n := sptProjectCount(t, pool, pgTestPrjOne); n != 0 {
		t.Errorf("project rows after retried delete = %d, want 0", n)
	}
	if n := sptSessionCount(t, pool, pgTestPrjOne); n != 0 {
		t.Errorf("agent_session rows after retried delete = %d, want 0", n)
	}
	if n := sptLeaseCount(t, pool, pgTestUserAlice, pgTestPrjOne); n != 0 {
		t.Errorf("lease rows after retried delete = %d, want 0", n)
	}
	// First pass: the original coordinate (hook inserted the new lease
	// mid-stop). Retry: original + new.
	sptAssertStopSet(t, rec.stopCalls(),
		[2]string{"ss-orig-ns", "ss-orig-pod"},
		[2]string{"ss-orig-ns", "ss-orig-pod"},
		[2]string{"ss-new-ns", "ss-new-pod"})
}
