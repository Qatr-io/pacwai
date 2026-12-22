package domain

// Postgres-backed tests for project deletion with persistent sessions
// (plan: "Sessions VS Code — PVC persistant et clonage multi-dépôts",
// §2 "Verrou persisté et cycle de vie", project-deletion rule:
// "Suppression de projet : les pods persistants sont arrêtés et leur
// disparition confirmée avant le cascade DB ; en cas d'échec, la
// suppression du projet est interrompue. Les PVC restent conservés."
// (@check ruling: the interruption clause is read as SCOPED to
// persistent/lease-backed pods — see assumption 3 below.)
//
// Contract pinned here, through PUBLIC domain behaviour (DeleteProject)
// plus direct SQL for at-rest state (house pattern):
//   - DeleteProject stops EVERY session pod of the project using the
//     coordinates recorded on the agent_session rows;
//   - it also stops pods keyed off session_storage_lease coordinates when
//     the session row has none (crash window: lease acquired, row never
//     updated — the lease is the only durable record of the pod);
//   - when a persistent/lease-backed pod's StopSession fails (the fake's
//     representation of "the pod is still present / teardown
//     unconfirmed"), project deletion ABORTS before the DB cascade: the
//     project row, the session rows (the only record of the coordinates)
//     and the lease row are all retained so a retry can finish the job;
//   - on successful teardown (every StopSession confirmed), deletion
//     proceeds and the project's lease rows are cleaned up — scoped to
//     that project only (another project's lease for the same user
//     survives);
//   - the ephemeral legacy behaviour is preserved: sessions with recorded
//     coordinates are stopped by those coordinates, sessions without are
//     skipped, and no lease is ever involved. An ephemeral StopSession
//     failure is best-effort — the stop is still attempted with the
//     recorded coordinates, but the deletion proceeds and never aborts.
//
// ASSUMPTIONS (stated explicitly, per the task):
//  1. Pod absence via the StopSession error contract. The SessionRunner
//     interface has NO pod-existence/termination seam, so "the pod's
//     disappearance is confirmed" is encoded through the existing
//     StopSession contract: nil means the pod is gone (the interface is
//     idempotent against a missing pod), while ANY error means the pod is
//     still present or its absence could not be confirmed —
//     runner.ErrSessionPodBusy ("session pod still terminating", the
//     typed retryable form) is the canonical still-present signal. A fake
//     returning nil therefore represents "pod absence confirmed"; a fake
//     returning an error represents "pod still present". If the runner
//     interface later grows a pod-existence seam, this fake must
//     implement it with a default of "pod gone".
//  2. PVC retention. SessionRunner has no PVC-deletion seam at all, so
//     project deletion cannot delete a PVC through the runner interface —
//     retention is structural at this layer (plan §1: runner RBAC is
//     get/create/update on PVCs only, never delete; plan §2: teardown
//     never removes the PVC). The recording fake can only assert calls
//     the interface can express; if a PVC seam is ever added, this fake
//     must record it and every test here must assert zero calls.
//  3. The abort rule is SCOPED to persistent/lease-backed pods (@check
//     ruling on plan §2): a StopSession error aborts the deletion before
//     the cascade only when the pod is backed by the persistent-storage/
//     lease machinery (TestDeleteProjectAbortsWhenPodTeardownFails). An
//     ephemeral row-only session keeps the legacy best-effort teardown:
//     StopSession is still attempted with the recorded coordinates, its
//     error never aborts the deletion, and no lease is ever involved
//     (TestDeleteProjectProceedsWhenEphemeralPodTeardownFails).
//
// OPT-IN: skips unless PACWAI_TEST_DB_URL is set to the disposable
// database, e.g.
//
//	PACWAI_TEST_DB_URL='postgres://pacwai:pacwai@127.0.0.1:55432/pacwai_m3_test?sslmode=disable' \
//	    go test ./internal/domain/ -run 'TestDeleteProject' -p=1 -v
//
// Fixtures come from the existing suites: ssService (→ newProviderPGService,
// a freshly migrated per-test schema dropped on cleanup) and ssWire/
// ssRecorder/ssSeedSession/ssLeaseRows from session_storage_pg_test.go.
// Lease rows are staged with direct SQL (house pattern): the domain start
// path does not acquire leases yet, and this file pins the PROJECT-DELETION
// teardown contract in isolation from it.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/runner"
)

// ---------- helpers (spt = session project teardown) ----------

// sptSeedSessionWithPod inserts an agent_session row directly WITH pod
// coordinates (house pattern: the domain is bypassed on purpose to stage
// rows the current public API cannot produce yet — e.g. a running session
// whose start path has not landed).
func sptSeedSessionWithPod(t *testing.T, pool *pgxpool.Pool, id, userID, projectID, status, ns, pod string, persistent bool) {
	t.Helper()
	var err error
	if persistent {
		_, err = pool.Exec(context.Background(), `
			INSERT INTO agent_session (id, user_id, project_id, title, status, persistent_storage, storage_size, k8s_namespace, k8s_pod)
			VALUES ($1,$2,$3,'spt-seeded',$4,$5,'5Gi',$6,$7)`, id, userID, projectID, status, persistent, ns, pod)
	} else {
		_, err = pool.Exec(context.Background(), `
			INSERT INTO agent_session (id, user_id, project_id, title, status, k8s_namespace, k8s_pod)
			VALUES ($1,$2,$3,'spt-seeded',$4,$5,$6)`, id, userID, projectID, status, ns, pod)
	}
	if err != nil {
		t.Fatalf("seed agent_session %s with pod coordinates: %v", id, err)
	}
}

// sptSeedLease inserts a session_storage_lease row with the deterministic
// crash-recovery coordinates (same statement shape as the sibling storage
// suite).
func sptSeedLease(t *testing.T, pool *pgxpool.Pool, userID, projectID, sessionID, ns, pod string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO session_storage_lease (user_id, project_id, session_id, namespace, pod, expires_at)
		VALUES ($1,$2,$3,$4,$5, now() + interval '5 minutes')`,
		userID, projectID, sessionID, ns, pod); err != nil {
		t.Fatalf("insert session_storage_lease row for (%s,%s): %v — does the lease table exist?", userID, projectID, err)
	}
}

func sptCount(t *testing.T, pool *pgxpool.Pool, query string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("count query %q: %v", query, err)
	}
	return n
}

// sptProjectCount counts project rows by id (1 = still present, 0 = deleted).
func sptProjectCount(t *testing.T, pool *pgxpool.Pool, id string) int {
	t.Helper()
	return sptCount(t, pool, `SELECT count(*) FROM project WHERE id=$1`, id)
}

// sptSessionCount counts agent_session rows of a project (the cascade
// target: >0 means the DB cascade has NOT run yet).
func sptSessionCount(t *testing.T, pool *pgxpool.Pool, projectID string) int {
	t.Helper()
	return sptCount(t, pool, `SELECT count(*) FROM agent_session WHERE project_id=$1`, projectID)
}

// sptLeaseCount counts session_storage_lease rows of a (user, project) pair.
func sptLeaseCount(t *testing.T, pool *pgxpool.Pool, userID, projectID string) int {
	t.Helper()
	return sptCount(t, pool, `SELECT count(*) FROM session_storage_lease WHERE user_id=$1 AND project_id=$2`, userID, projectID)
}

// sptStopContains reports whether the recorded StopSession calls include
// the (namespace, pod) pair.
func sptStopContains(stops [][2]string, ns, pod string) bool {
	for _, s := range stops {
		if s[0] == ns && s[1] == pod {
			return true
		}
	}
	return false
}

// sptAssertStopSet asserts the recorded StopSession calls are exactly the
// given set (same length, same pairs — order-insensitive).
func sptAssertStopSet(t *testing.T, stops [][2]string, want ...[2]string) {
	t.Helper()
	if len(stops) != len(want) {
		t.Errorf("runner StopSession calls = %v, want exactly %v", stops, want)
		return
	}
	for _, w := range want {
		if !sptStopContains(stops, w[0], w[1]) {
			t.Errorf("runner StopSession calls = %v, missing expected stop %q/%q", stops, w[0], w[1])
		}
	}
	for _, s := range stops {
		if !sptStopContains(want, s[0], s[1]) {
			t.Errorf("runner received unexpected StopSession call %q/%q (foreign pod — teardown must stay project-scoped)", s[0], s[1])
		}
	}
}

// sptAttemptRecorder is a minimal SessionRunner fake that records EVERY
// StopSession attempt — successful or failing — and answers with the
// configured error. The sibling ssRecorder (session_storage_pg_test.go)
// only records CONFIRMED-GONE stops (its StopSession returns before the
// append when stopErr is set), so a best-effort teardown test that must
// pin the ATTEMPTED coordinates cannot observe them through it. The error
// contract is unchanged: a non-nil err means "the pod is still present"
// (assumption 1 above).
type sptAttemptRecorder struct {
	mu       sync.Mutex
	attempts [][2]string
	err      error
}

var _ runner.SessionRunner = (*sptAttemptRecorder)(nil)

func (r *sptAttemptRecorder) StartSession(context.Context, runner.SessionRequest) (string, string, error) {
	return "", "", nil
}

func (r *sptAttemptRecorder) StopSession(_ context.Context, ns, pod string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.attempts = append(r.attempts, [2]string{ns, pod})
	return r.err
}

func (r *sptAttemptRecorder) SessionTarget(context.Context, string, string) (runner.SessionTarget, error) {
	return runner.SessionTarget{}, runner.ErrSessionTargetNotReady
}

func (r *sptAttemptRecorder) attemptCalls() [][2]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][2]string(nil), r.attempts...)
}

// ---------- recorded coordinates (legacy stop path, now strict) ----------

// TestDeleteProjectStopsEveryRecordedSessionPod pins the core teardown
// rule and its scoping: deleting a project stops EVERY session pod whose
// coordinates are recorded on its session rows (ephemeral AND persistent),
// and never touches another project's pods. Deletion then proceeds (the
// fake confirms every pod gone). This is the legacy stop path and must
// stay green through the persistent-storage changes.
func TestDeleteProjectStopsEveryRecordedSessionPod(t *testing.T) {
	svc, pool := ssService(t)
	rec := ssWire(t, svc)
	ctx := context.Background()

	// prj-one: two sessions WITH recorded coordinates (one ephemeral, one
	// persistent) plus one never-started session without coordinates.
	sptSeedSessionWithPod(t, pool, "spt-ses-1", pgTestUserAlice, pgTestPrjOne, models.SessionRunning, "spt-ns-1", "spt-pod-1", false)
	sptSeedSessionWithPod(t, pool, "spt-ses-2", pgTestUserAlice, pgTestPrjOne, models.SessionRunning, "spt-ns-2", "spt-pod-2", true)
	ssSeedSession(t, pool, "spt-ses-3", pgTestUserAlice, pgTestPrjOne, false, nil)
	// prj-two: a session with coordinates that MUST NOT be stopped.
	sptSeedSessionWithPod(t, pool, "spt-ses-4", pgTestUserAlice, pgTestPrjTwo, models.SessionRunning, "spt-ns-4", "spt-pod-4", false)

	if err := svc.DeleteProject(ctx, pgTestPrjOne); err != nil {
		t.Fatalf("DeleteProject: %v", err)
	}

	sptAssertStopSet(t, rec.stopCalls(),
		[2]string{"spt-ns-1", "spt-pod-1"},
		[2]string{"spt-ns-2", "spt-pod-2"},
	)

	if n := sptProjectCount(t, pool, pgTestPrjOne); n != 0 {
		t.Errorf("project %s rows = %d after DeleteProject, want 0", pgTestPrjOne, n)
	}
	if n := sptSessionCount(t, pool, pgTestPrjOne); n != 0 {
		t.Errorf("agent_session rows of %s = %d after DeleteProject, want 0 (FK cascade)", pgTestPrjOne, n)
	}
	if n := sptProjectCount(t, pool, pgTestPrjTwo); n != 1 {
		t.Errorf("project %s rows = %d, want 1 (deletion must stay project-scoped)", pgTestPrjTwo, n)
	}
	if n := sptSessionCount(t, pool, pgTestPrjTwo); n != 1 {
		t.Errorf("agent_session rows of %s = %d, want 1 (untouched)", pgTestPrjTwo, n)
	}
}

// ---------- lease coordinates (crash window) ----------

// TestDeleteProjectUsesLeaseCoordinatesWhenSessionRowHasNone pins the
// crash-window rule (plan §2): if the session row never recorded pod
// coordinates (crash between lease acquisition and the row update), the
// lease row is the only durable record of the pod — project deletion must
// stop the pod through the LEASE coordinates, in addition to every row-
// recorded pod, before the cascade.
func TestDeleteProjectUsesLeaseCoordinatesWhenSessionRowHasNone(t *testing.T) {
	svc, pool := ssService(t)
	rec := ssWire(t, svc)
	ctx := context.Background()

	// Session A: coordinates recorded on the row (legacy path).
	sptSeedSessionWithPod(t, pool, "spt-ses-a", pgTestUserAlice, pgTestPrjOne, models.SessionRunning, "spt-row-ns", "spt-row-pod", false)
	// Session B: persistent session in the crash window — the lease holds
	// the deterministic coordinates, the row has none.
	ssSeedSession(t, pool, "spt-ses-b", pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))
	sptSeedLease(t, pool, pgTestUserAlice, pgTestPrjOne, "spt-ses-b", "spt-lease-ns", "spt-lease-pod")

	if err := svc.DeleteProject(ctx, pgTestPrjOne); err != nil {
		t.Fatalf("DeleteProject with a lease-only session: %v", err)
	}

	stops := rec.stopCalls()
	if !sptStopContains(stops, "spt-row-ns", "spt-row-pod") {
		t.Errorf("runner StopSession calls = %v, want the row-recorded coordinates (spt-row-ns/spt-row-pod)", stops)
	}
	if !sptStopContains(stops, "spt-lease-ns", "spt-lease-pod") {
		t.Errorf("runner StopSession calls = %v, want the LEASE coordinates (spt-lease-ns/spt-lease-pod) — the session row has none and the lease is the only record of the pod", stops)
	}

	if n := sptProjectCount(t, pool, pgTestPrjOne); n != 0 {
		t.Errorf("project %s rows = %d after DeleteProject, want 0", pgTestPrjOne, n)
	}
	if n := sptSessionCount(t, pool, pgTestPrjOne); n != 0 {
		t.Errorf("agent_session rows of %s = %d after DeleteProject, want 0 (FK cascade)", pgTestPrjOne, n)
	}
}

// ---------- abort on unconfirmed pod absence (persistent/lease-backed) ----------

// TestDeleteProjectAbortsWhenPodTeardownFails pins the safety rule
// (plan §2): when a pod's teardown cannot be confirmed (StopSession error
// = pod still present per the fake's error contract), project deletion
// ABORTS before the DB cascade and retains the lease — the project row,
// the session rows (the coordinates' other record) and the lease row all
// survive so a retry can finish. Once the pod is confirmed gone, the
// retry completes: deletion proceeds and the lease is released.
//
// PVC retention (assumption 2 above): the fake has no PVC seam, so
// DeleteProject cannot delete a PVC through the runner interface; the
// retained lease coordinates are what makes the retained PVC recoverable.
func TestDeleteProjectAbortsWhenPodTeardownFails(t *testing.T) {
	svc, pool := ssService(t)
	rec := ssWire(t, svc)
	ctx := context.Background()

	// A running persistent session: row coordinates AND its lease (the
	// realistic state — both records name the same pod).
	sptSeedSessionWithPod(t, pool, "spt-ses-stuck", pgTestUserAlice, pgTestPrjOne, models.SessionRunning, "spt-stuck-ns", "spt-stuck-pod", true)
	sptSeedLease(t, pool, pgTestUserAlice, pgTestPrjOne, "spt-ses-stuck", "spt-stuck-ns", "spt-stuck-pod")

	assertRetained := func(label string) {
		t.Helper()
		if n := sptProjectCount(t, pool, pgTestPrjOne); n != 1 {
			t.Errorf("%s: project %s rows = %d, want 1 (deletion must abort before the DB cascade)", label, pgTestPrjOne, n)
		}
		if n := sptSessionCount(t, pool, pgTestPrjOne); n != 1 {
			t.Errorf("%s: agent_session rows = %d, want 1 (the cascade would destroy the pod coordinates)", label, n)
		}
		leases := ssLeaseRows(t, pool, pgTestUserAlice, pgTestPrjOne)
		if len(leases) != 1 || leases[0].SessionID != "spt-ses-stuck" ||
			leases[0].Namespace != "spt-stuck-ns" || leases[0].Pod != "spt-stuck-pod" {
			t.Errorf("%s: lease rows = %+v, want the lease retained with its original coordinates", label, leases)
		}
	}

	// Phase A: a generic StopSession error aborts the deletion.
	rec.mu.Lock()
	rec.stopErr = errors.New("pod stuck terminating")
	rec.mu.Unlock()
	if err := svc.DeleteProject(ctx, pgTestPrjOne); err == nil {
		t.Fatal("DeleteProject with a failing pod teardown returned nil, want an error (deletion must abort before the DB cascade)")
	}
	assertRetained("generic StopSession error")

	// Phase B: the typed still-present signal (runner.ErrSessionPodBusy,
	// the fake's representation of "the pod is still present") aborts too.
	rec.mu.Lock()
	rec.stopErr = fmt.Errorf("delete pod spt-stuck-pod: %w", runner.ErrSessionPodBusy)
	rec.mu.Unlock()
	if err := svc.DeleteProject(ctx, pgTestPrjOne); err == nil {
		t.Fatal("DeleteProject with ErrSessionPodBusy (pod still present) returned nil, want an error")
	}
	assertRetained("ErrSessionPodBusy")

	// Phase C: with the pod confirmed gone, the retry completes — the
	// retained state is usable: deletion proceeds and the lease is
	// released after the confirmed absence.
	rec.mu.Lock()
	rec.stopErr = nil
	rec.mu.Unlock()
	if err := svc.DeleteProject(ctx, pgTestPrjOne); err != nil {
		t.Fatalf("retry DeleteProject after pod confirmation: %v", err)
	}
	if n := sptProjectCount(t, pool, pgTestPrjOne); n != 0 {
		t.Errorf("project %s rows = %d after the successful retry, want 0", pgTestPrjOne, n)
	}
	if n := sptSessionCount(t, pool, pgTestPrjOne); n != 0 {
		t.Errorf("agent_session rows = %d after the successful retry, want 0 (FK cascade)", n)
	}
	if n := sptLeaseCount(t, pool, pgTestUserAlice, pgTestPrjOne); n != 0 {
		t.Errorf("lease rows = %d after the successful retry, want 0 (released after confirmed pod absence)", n)
	}
}

// ---------- ephemeral teardown failure stays best-effort ----------

// TestDeleteProjectProceedsWhenEphemeralPodTeardownFails pins the INVERSE
// of the abort rule (@check ruling on plan §2: abort-on-teardown-error is
// scoped to persistent/lease-backed pods; ephemeral row-only pods stay
// best-effort to preserve legacy behaviour). An ephemeral StopSession
// error is still attempted with the coordinates recorded on the session
// row, but the deletion PROCEEDS: the project row and its agent_session
// rows are deleted (FK cascade), and no lease is ever touched —
// ephemeral sessions never hold one. GREEN today — it must stay green.
func TestDeleteProjectProceedsWhenEphemeralPodTeardownFails(t *testing.T) {
	svc, pool := ssService(t)
	rec := &sptAttemptRecorder{err: errors.New("pod stuck terminating")}
	svc.SetSessionRunner(rec)
	ctx := context.Background()

	// A running ephemeral session with recorded coordinates; no lease and
	// no storage anywhere (pure legacy shape).
	sptSeedSessionWithPod(t, pool, "spt-ses-eph-fail", pgTestUserAlice, pgTestPrjOne, models.SessionRunning, "spt-ef-ns", "spt-ef-pod", false)

	if err := svc.DeleteProject(ctx, pgTestPrjOne); err != nil {
		t.Fatalf("DeleteProject with a failing ephemeral pod teardown: %v (an ephemeral teardown failure must stay best-effort and never abort the deletion)", err)
	}

	// Best-effort still means "attempt": the stop went to the runner with
	// the RECORDED coordinates, then the error was swallowed.
	if !sptStopContains(rec.attemptCalls(), "spt-ef-ns", "spt-ef-pod") {
		t.Errorf("runner StopSession attempts = %v, want the row-recorded coordinates (spt-ef-ns/spt-ef-pod) — an ephemeral teardown failure must still attempt the stop with the recorded coordinates", rec.attemptCalls())
	}

	// The deletion proceeds: the project row and the FK cascade ran.
	if n := sptProjectCount(t, pool, pgTestPrjOne); n != 0 {
		t.Errorf("project %s rows = %d after DeleteProject, want 0 (an ephemeral teardown failure must not block the cascade)", pgTestPrjOne, n)
	}
	if n := sptSessionCount(t, pool, pgTestPrjOne); n != 0 {
		t.Errorf("agent_session rows of %s = %d after DeleteProject, want 0 (FK cascade)", pgTestPrjOne, n)
	}
	// No lease is ever involved on the ephemeral path.
	if n := sptLeaseCount(t, pool, pgTestUserAlice, pgTestPrjOne); n != 0 {
		t.Errorf("lease rows = %d, want 0 (ephemeral sessions never hold a lease)", n)
	}
}

// ---------- lease cleanup after confirmed teardown ----------

// TestDeleteProjectCleansUpProjectLeasesAfterConfirmedTeardown pins the
// release rule (plan §2: "la libération est explicitement ordonnée après
// confirmation de la disparition du pod"): once every pod is confirmed
// gone (fake StopSession returns nil — assumption 1), deletion proceeds
// and the project's lease rows are cleaned up — and ONLY that project's:
// another project's lease for the same user must survive, with its pods
// untouched.
func TestDeleteProjectCleansUpProjectLeasesAfterConfirmedTeardown(t *testing.T) {
	svc, pool := ssService(t)
	rec := ssWire(t, svc)
	ctx := context.Background()

	// prj-one: running persistent session + its lease.
	sptSeedSessionWithPod(t, pool, "spt-ses-p1", pgTestUserAlice, pgTestPrjOne, models.SessionRunning, "spt-p1-ns", "spt-p1-pod", true)
	sptSeedLease(t, pool, pgTestUserAlice, pgTestPrjOne, "spt-ses-p1", "spt-p1-ns", "spt-p1-pod")
	// prj-two: same user, a lease with distinct coordinates that MUST
	// survive prj-one's deletion.
	sptSeedLease(t, pool, pgTestUserAlice, pgTestPrjTwo, "spt-ses-p2", "spt-p2-ns", "spt-p2-pod")

	if err := svc.DeleteProject(ctx, pgTestPrjOne); err != nil {
		t.Fatalf("DeleteProject: %v", err)
	}

	if n := sptLeaseCount(t, pool, pgTestUserAlice, pgTestPrjOne); n != 0 {
		t.Errorf("lease rows for (%s,%s) = %d after confirmed teardown + deletion, want 0 (explicit release, never a cascade)", pgTestUserAlice, pgTestPrjOne, n)
	}
	other := ssLeaseRows(t, pool, pgTestUserAlice, pgTestPrjTwo)
	if len(other) != 1 || other[0].SessionID != "spt-ses-p2" || other[0].Namespace != "spt-p2-ns" || other[0].Pod != "spt-p2-pod" {
		t.Errorf("lease rows for (%s,%s) = %+v, want the OTHER project's lease retained unchanged", pgTestUserAlice, pgTestPrjTwo, other)
	}
	if sptStopContains(rec.stopCalls(), "spt-p2-ns", "spt-p2-pod") {
		t.Errorf("runner StopSession calls = %v, want no stop of the other project's lease pod (teardown must stay project-scoped)", rec.stopCalls())
	}
	if n := sptProjectCount(t, pool, pgTestPrjOne); n != 0 {
		t.Errorf("project %s rows = %d, want 0", pgTestPrjOne, n)
	}
	if n := sptSessionCount(t, pool, pgTestPrjOne); n != 0 {
		t.Errorf("agent_session rows of %s = %d, want 0 (FK cascade)", pgTestPrjOne, n)
	}
}

// ---------- ephemeral legacy preservation ----------

// TestDeleteProjectEphemeralLegacyBehaviorPreserved is the non-regression
// baseline (plan §2 non-rétroaction: sessions without PVC keep their
// existing behaviour): an ephemeral project tears down exactly the pods
// whose coordinates are recorded on the rows, never-started sessions are
// skipped, no lease is ever consulted or created, and the deletion
// proceeds. GREEN today — it must stay green.
func TestDeleteProjectEphemeralLegacyBehaviorPreserved(t *testing.T) {
	svc, pool := ssService(t)
	rec := ssWire(t, svc)
	ctx := context.Background()

	sptSeedSessionWithPod(t, pool, "spt-eph-1", pgTestUserAlice, pgTestPrjOne, models.SessionRunning, "spt-ens", "spt-epod", false)
	ssSeedSession(t, pool, "spt-eph-2", pgTestUserAlice, pgTestPrjOne, false, nil)

	if err := svc.DeleteProject(ctx, pgTestPrjOne); err != nil {
		t.Fatalf("DeleteProject(ephemeral project): %v", err)
	}

	sptAssertStopSet(t, rec.stopCalls(), [2]string{"spt-ens", "spt-epod"})

	if n := sptProjectCount(t, pool, pgTestPrjOne); n != 0 {
		t.Errorf("project %s rows = %d, want 0", pgTestPrjOne, n)
	}
	if n := sptSessionCount(t, pool, pgTestPrjOne); n != 0 {
		t.Errorf("agent_session rows of %s = %d, want 0 (FK cascade)", pgTestPrjOne, n)
	}
	if n := sptLeaseCount(t, pool, pgTestUserAlice, pgTestPrjOne); n != 0 {
		t.Errorf("lease rows = %d, want 0 (ephemeral sessions never hold a lease)", n)
	}
}
