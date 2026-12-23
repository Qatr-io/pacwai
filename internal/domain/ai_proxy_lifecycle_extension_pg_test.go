package domain

// Focused PostgreSQL lifecycle coverage for AI-proxy reservations. Like the
// existing AI-proxy suite, every test uses ssService's isolated schema in the
// approved local pacwai_m3_test database. interleavings are staged with the
// synchronous ssHookRecorder or direct SQL; there are no sleeps or cluster calls.
//
// OPT-IN:
//
//	PACWAI_TEST_DB_URL='postgres://pacwai:pacwai@127.0.0.1:55432/pacwai_m3_test?sslmode=disable' \
//	    go test ./internal/domain -run '^TestAIProxyLifecycle' -p=1 -v

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Qatr-io/pacwai/internal/auth"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
	"github.com/Qatr-io/pacwai/internal/runner"
)

const (
	aiplxProxyURL       = "http://pacwai.example/api/v1/ai-proxy"
	aiplxProviderBase   = "https://ai-proxy-lifecycle.example/v1"
	aiplxProviderSecret = "ai-proxy-lifecycle-provider-secret"
)

type aiplxStartResult struct {
	session *models.AgentSession
	err     error
}

// TestAIProxyLifecyclePublicStartRunnerFailureCompensatesReservation pins the
// public failure path: when the proxy runner returns no pod, the committed
// generation is moved to error and all seven reservation columns are cleared.
func TestAIProxyLifecyclePublicStartRunnerFailureCompensatesReservation(t *testing.T) {
	svc, pool := ssService(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	aiplxSetup(t, svc, pool)
	ssSeedSession(t, pool, "aiplx-runner-failure", pgTestUserAlice, pgTestPrjOne, false, nil)
	runnerErr := errors.New("aiplx injected runner failure")
	rec := &ssHookRecorder{}
	rec.startErr = runnerErr
	svc.SetSessionRunner(rec)

	session, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "aiplx-runner-failure")
	if session != nil {
		t.Errorf("StartAgentSession returned session %+v, want nil after runner failure", session)
	}
	if !errors.Is(err, runnerErr) {
		t.Errorf("StartAgentSession error = %v, want wrapped %v", err, runnerErr)
	}
	if got := ssStatus(t, pool, "aiplx-runner-failure"); got != models.SessionError {
		t.Errorf("status after runner failure = %q, want %q", got, models.SessionError)
	}
	if n := aiplxNullReservationFieldCount(t, pool, "aiplx-runner-failure"); n != 7 {
		t.Errorf("NULL reservation fields after compensation = %d, want 7", n)
	}
}

// TestAIProxyLifecycleMidRunnerStopKeepsNewerGeneration proves that a public
// stop inside the runner makes the old completion match zero rows. The old
// start must tear down its returned pod but leave the replacement generation
// installed (and must not expose the revoked token).
func TestAIProxyLifecycleMidRunnerStopKeepsNewerGeneration(t *testing.T) {
	svc, pool := ssService(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	provider := aiplxSetup(t, svc, pool)
	const sessionID = "aiplx-mid-runner-stop"
	ssSeedSession(t, pool, sessionID, pgTestUserAlice, pgTestPrjOne, false, nil)

	var request runner.SessionRequest
	rec := &ssHookRecorder{}
	rec.onStart = func(req runner.SessionRequest) {
		request = req
		if _, err := svc.StopAgentSession(context.Background(), pgTestUserAlice, pgTestPrjOne, sessionID); err != nil {
			t.Errorf("mid-runner StopAgentSession: %v", err)
		}
		aiplxInstallCreatedGeneration(t, pool, sessionID, provider, "aiplx-newer-created-generation")
	}
	svc.SetSessionRunner(rec)

	session, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, sessionID)
	if session != nil {
		t.Errorf("StartAgentSession returned session %+v, want nil after zero-row completion", session)
	}
	pgRequireErrKind(t, err, org.ErrConflict, "mid-runner stop completion guard")
	if request.AIProxyToken == "" {
		t.Error("runner received an empty AI proxy token")
	} else {
		_, resolveErr := svc.ResolveAIProxyRequest(ctx, auth.HashAIToken(request.AIProxyToken))
		aipgRequireNotFound(t, resolveErr, "revoked older generation after mid-runner stop")
	}

	stops := rec.stopCalls()
	if len(stops) != 1 || stops[0] != [2]string{"ss-ns", "ss-pod-" + sessionID} {
		t.Errorf("runner StopSession calls = %v, want exactly the returned ss-ns/ss-pod-%s", stops, sessionID)
	}
	if got := ssStatus(t, pool, sessionID); got != models.SessionCreated {
		t.Errorf("status after stale completion = %q, want newer generation's %q", got, models.SessionCreated)
	}
	aiplxRequireReservation(t, pool, sessionID,
		aiplxNewerGeneration("aiplx-newer-created-generation", provider), true)
}

// TestAIProxyLifecycleStaleCompletionCannotOverwriteRunningTakeover pins the
// generation fence on the completion UPDATE: a reattached/replaced running
// generation is not overwritten by the obsolete runner's late completion.
func TestAIProxyLifecycleStaleCompletionCannotOverwriteRunningTakeover(t *testing.T) {
	svc, pool := ssService(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	provider := aiplxSetup(t, svc, pool)
	const sessionID = "aiplx-running-takeover"
	ssSeedSession(t, pool, sessionID, pgTestUserAlice, pgTestPrjOne, false, nil)

	var request runner.SessionRequest
	rec := &ssHookRecorder{}
	rec.onStart = func(req runner.SessionRequest) {
		request = req
		aiplxInstallRunningGeneration(t, pool, sessionID, provider, "aiplx-takeover-running-generation")
	}
	svc.SetSessionRunner(rec)

	session, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, sessionID)
	if session != nil {
		t.Errorf("StartAgentSession returned session %+v, want nil after stale completion", session)
	}
	pgRequireErrKind(t, err, org.ErrConflict, "stale completion against running takeover")
	if request.AIProxyToken == "" {
		t.Error("runner received an empty AI proxy token")
	} else {
		_, resolveErr := svc.ResolveAIProxyRequest(ctx, auth.HashAIToken(request.AIProxyToken))
		aipgRequireNotFound(t, resolveErr, "stale token after running takeover")
	}

	stops := rec.stopCalls()
	if len(stops) != 1 || stops[0] != [2]string{"ss-ns", "ss-pod-" + sessionID} {
		t.Errorf("runner StopSession calls = %v, want only the stale returned pod", stops)
	}
	if got := ssStatus(t, pool, sessionID); got != models.SessionRunning {
		t.Errorf("status after stale completion = %q, want running takeover", got)
	}
	aiplxRequireReservation(t, pool, sessionID,
		aiplxNewerGeneration("aiplx-takeover-running-generation", provider), false)
	var namespace, pod string
	if err := pool.QueryRow(ctx, `
		SELECT k8s_namespace, k8s_pod FROM agent_session WHERE id=$1`, sessionID).Scan(&namespace, &pod); err != nil {
		t.Fatalf("read takeover pod coordinates: %v", err)
	}
	if namespace != "aiplx-takeover-ns" || pod != "aiplx-takeover-pod" {
		t.Errorf("takeover pod coordinates = %q/%q, want aiplx-takeover-ns/aiplx-takeover-pod", namespace, pod)
	}
}

// TestAIProxyLifecycleExpiredReservationCannotAuthorizeEarlyAccess proves that
// creation-window expiry is enforced on every request, not merely ignored as
// stale residue.
func TestAIProxyLifecycleExpiredReservationCannotAuthorizeEarlyAccess(t *testing.T) {
	svc, pool := ssService(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	provider := aiplxSetup(t, svc, pool)
	const sessionID = "aiplx-expired-early-access"
	ssSeedSession(t, pool, sessionID, pgTestUserAlice, pgTestPrjOne, false, nil)
	start := aiplxReserve(t, svc, provider, sessionID)

	if _, err := pool.Exec(ctx, `
		UPDATE agent_session
		SET ai_start_expires_at = now() - interval '1 minute'
		WHERE id=$1`, sessionID); err != nil {
		t.Fatalf("expire reservation: %v", err)
	}
	_, err := svc.ResolveAIProxyRequest(ctx, start.Hash)
	aipgRequireNotFound(t, err, "expired created reservation")
}

// TestAIProxyLifecycleConcurrentReservationsEnforceUserQuota starts two
// distinct sessions at the last quota slot concurrently. The per-user advisory
// quota lock must allow exactly one reservation/runner call, regardless of
// which goroutine reaches PostgreSQL first.
func TestAIProxyLifecycleConcurrentReservationsEnforceUserQuota(t *testing.T) {
	svc, pool := ssService(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	provider := aiplxSetup(t, svc, pool)
	for _, id := range []string{"aiplx-quota-existing-1", "aiplx-quota-existing-2"} {
		ssSeedSession(t, pool, id, pgTestUserAlice, pgTestPrjOne, false, nil)
		aiplxReserve(t, svc, provider, id)
	}
	const candidateA = "aiplx-quota-concurrent-a"
	const candidateB = "aiplx-quota-concurrent-b"
	ssSeedSession(t, pool, candidateA, pgTestUserAlice, pgTestPrjOne, false, nil)
	ssSeedSession(t, pool, candidateB, pgTestUserAlice, pgTestPrjOne, false, nil)

	rec := ssWire(t, svc)
	results := make([]aiplxStartResult, 2)
	var wg sync.WaitGroup
	for i, id := range []string{candidateA, candidateB} {
		wg.Add(1)
		go func(index int, sessionID string) {
			defer wg.Done()
			session, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, sessionID)
			results[index] = aiplxStartResult{session: session, err: err}
		}(i, id)
	}
	wg.Wait()

	successes := 0
	conflicts := 0
	for _, result := range results {
		switch {
		case result.err == nil:
			successes++
			if result.session == nil || result.session.Status != models.SessionRunning {
				t.Errorf("successful concurrent start returned %+v, want running session", result.session)
			}
		default:
			var orgErr *org.Error
			if errors.As(result.err, &orgErr) && orgErr.Kind == org.ErrConflict {
				conflicts++
			} else {
				t.Errorf("concurrent reservation error = %v, want nil or org.ErrConflict", result.err)
			}
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("concurrent quota outcomes: successes=%d conflicts=%d, want exactly one of each", successes, conflicts)
	}
	if n := rec.startCount(); n != 1 {
		t.Errorf("runner StartSession calls = %d, want 1 (quota refusal must precede the runner)", n)
	}
	if n := aiplxActiveReservationCount(t, pool); n != maxActiveSessionsPerUser {
		t.Errorf("active sessions after concurrent starts = %d, want quota %d", n, maxActiveSessionsPerUser)
	}
}

// TestAIProxyLifecycleCredentialStatesFailClosedAndRotate pins the raw
// credential boundary through the public resolver: corrupt ciphertext is
// denied as a control-plane infrastructure failure, a valid rotation is
// accepted, and a cleared override remains a domain denial.
func TestAIProxyLifecycleCredentialStatesFailClosedAndRotate(t *testing.T) {
	svc, pool := ssService(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	provider := aiplxSetup(t, svc, pool)
	const sessionID = "aiplx-credential-states"
	ssSeedSession(t, pool, sessionID, pgTestUserAlice, pgTestPrjOne, false, nil)
	start := aiplxReserve(t, svc, provider, sessionID)

	psxCorruptProviderKeyAtRest(t, pool, provider.ID)
	_, err := svc.ResolveAIProxyRequest(ctx, start.Hash)
	if err == nil {
		t.Fatal("corrupt provider credential: expected an infrastructure error, got nil")
	}
	var corruptDomainErr *org.Error
	if errors.As(err, &corruptDomainErr) {
		t.Fatalf("corrupt provider credential must be infrastructure, not a client domain error: %v", err)
	}

	const rotated = "aiplx-rotated-provider-secret"
	if _, err := svc.PatchModelProviderInScope(ctx, provider.ID, nil, nil, nil, aiplxPtr(rotated), nil); err != nil {
		t.Fatalf("rotate provider credential: %v", err)
	}
	got, err := svc.ResolveAIProxyRequest(ctx, start.Hash)
	if err != nil {
		t.Fatalf("ResolveAIProxyRequest after valid rotation: %v", err)
	}
	if got.Credential != rotated || got.Keyless {
		t.Errorf("resolution after rotation = (%q, keyless=%t), want current rotated credential", got.Credential, got.Keyless)
	}

	if _, err := svc.UpsertModelProviderKeyOverride(ctx, provider.ID, models.ProviderScope{}, nil, true); err != nil {
		t.Fatalf("clear provider credential: %v", err)
	}
	_, err = svc.ResolveAIProxyRequest(ctx, start.Hash)
	pgRequireErrKind(t, err, org.ErrConflict, "cleared provider credential")
}

func aiplxSetup(t *testing.T, svc *Service, pool *pgxpool.Pool) *models.ModelProvider {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO workspace_member (workspace_id, user_id, role)
		VALUES ($1,$2,'admin')`, pgTestWsAlpha, pgTestUserAlice); err != nil {
		t.Fatalf("seed workspace membership: %v", err)
	}
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO project_member (project_id, user_id, role)
		VALUES ($1,$2,'maintainer')`, pgTestPrjOne, pgTestUserAlice); err != nil {
		t.Fatalf("seed project membership: %v", err)
	}
	if err := svc.SetAIProxyConfig(true, aiplxProxyURL); err != nil {
		t.Fatalf("SetAIProxyConfig: %v", err)
	}
	provider := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{}, CreateModelProviderInput{
		Name: "AI proxy lifecycle", Slug: "ai-proxy-lifecycle", ProviderType: models.ProviderTypeOpenAI,
		BaseURL: aiplxProviderBase, APIKey: aiplxProviderSecret, IsDefault: true,
	})
	psxSetCatalog(t, svc, provider.ID, "aiplx-model")
	if _, err := svc.PutInstanceAIEndpoints(context.Background(), []models.AIAgentEndpoint{{
		ProviderID: provider.ID,
		BaseURL:    aiplxProviderBase,
	}}); err != nil {
		t.Fatalf("PutInstanceAIEndpoints: %v", err)
	}
	return provider
}

func aiplxReserve(t *testing.T, svc *Service, provider *models.ModelProvider, sessionID string) *aiProxyStart {
	t.Helper()
	start, err := svc.reserveAIProxyStart(context.Background(), pgTestUserAlice, pgTestPrjOne, sessionID,
		provider, aiplxProviderBase, "instance", false)
	if err != nil {
		t.Fatalf("reserveAIProxyStart(%s): %v", sessionID, err)
	}
	return start
}

func aiplxNewerGeneration(id string, provider *models.ModelProvider) *aiProxyStart {
	return &aiProxyStart{
		ID: id, Hash: auth.HashAIToken(id + "-token"),
		ProviderID: provider.ID, ProviderType: provider.ProviderType,
		ProviderScope: "instance", UpstreamBaseURL: aiplxProviderBase,
	}
}

func aiplxInstallCreatedGeneration(t *testing.T, pool *pgxpool.Pool, sessionID string, provider *models.ModelProvider, id string) {
	t.Helper()
	newer := aiplxNewerGeneration(id, provider)
	if _, err := pool.Exec(context.Background(), `
		UPDATE agent_session
		SET status='created', k8s_namespace=NULL, k8s_pod=NULL,
		    ai_start_id=$4, ai_token_hash=$5, ai_provider_id=$6,
		    ai_provider_type=$7, ai_provider_scope=$8, ai_upstream_base_url=$9,
		    ai_start_expires_at=now() + interval '5 minutes', updated_at=now()
		WHERE id=$1 AND user_id=$2 AND project_id=$3`,
		sessionID, pgTestUserAlice, pgTestPrjOne,
		newer.ID, newer.Hash, newer.ProviderID, newer.ProviderType,
		newer.ProviderScope, newer.UpstreamBaseURL); err != nil {
		t.Fatalf("install created generation %s: %v", id, err)
	}
}

func aiplxInstallRunningGeneration(t *testing.T, pool *pgxpool.Pool, sessionID string, provider *models.ModelProvider, id string) {
	t.Helper()
	newer := aiplxNewerGeneration(id, provider)
	if _, err := pool.Exec(context.Background(), `
		UPDATE agent_session
		SET status='running', k8s_namespace='aiplx-takeover-ns', k8s_pod='aiplx-takeover-pod',
		    ai_start_id=$4, ai_token_hash=$5, ai_provider_id=$6,
		    ai_provider_type=$7, ai_provider_scope=$8, ai_upstream_base_url=$9,
		    ai_start_expires_at=NULL, updated_at=now()
		WHERE id=$1 AND user_id=$2 AND project_id=$3`,
		sessionID, pgTestUserAlice, pgTestPrjOne,
		newer.ID, newer.Hash, newer.ProviderID, newer.ProviderType,
		newer.ProviderScope, newer.UpstreamBaseURL); err != nil {
		t.Fatalf("install running generation %s: %v", id, err)
	}
}

func aiplxRequireReservation(t *testing.T, pool *pgxpool.Pool, sessionID string, want *aiProxyStart, wantExpiry bool) {
	t.Helper()
	var got aiProxyStart
	var expiresAt *time.Time
	if err := pool.QueryRow(context.Background(), `
		SELECT ai_start_id, ai_token_hash, ai_provider_id, ai_provider_type,
		       ai_provider_scope, ai_upstream_base_url, ai_start_expires_at
		FROM agent_session WHERE id=$1`, sessionID).Scan(
		&got.ID, &got.Hash, &got.ProviderID, &got.ProviderType,
		&got.ProviderScope, &got.UpstreamBaseURL, &expiresAt); err != nil {
		t.Fatalf("read reservation for %s: %v", sessionID, err)
	}
	if got.ID != want.ID || got.Hash != want.Hash || got.ProviderID != want.ProviderID ||
		got.ProviderType != want.ProviderType || got.ProviderScope != want.ProviderScope ||
		got.UpstreamBaseURL != want.UpstreamBaseURL {
		t.Errorf("reservation at rest = %+v, want %+v", got, *want)
	}
	if wantExpiry != (expiresAt != nil) {
		t.Errorf("reservation expiry present = %t, want %t (value=%v)", expiresAt != nil, wantExpiry, expiresAt)
	}
}

func aiplxNullReservationFieldCount(t *testing.T, pool *pgxpool.Pool, sessionID string) int {
	t.Helper()
	var count int
	if err := pool.QueryRow(context.Background(), `
		SELECT (
		  ai_start_id IS NULL)::int + (ai_token_hash IS NULL)::int +
		  (ai_provider_id IS NULL)::int + (ai_provider_type IS NULL)::int +
		  (ai_provider_scope IS NULL)::int + (ai_upstream_base_url IS NULL)::int +
		  (ai_start_expires_at IS NULL)::int
		FROM agent_session WHERE id=$1`, sessionID).Scan(&count); err != nil {
		t.Fatalf("read reservation null count for %s: %v", sessionID, err)
	}
	return count
}

func aiplxActiveReservationCount(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var count int
	if err := pool.QueryRow(context.Background(), `
		SELECT count(*) FROM agent_session
		WHERE user_id=$1 AND (
		  status='running'
		  OR (
		    status='created'
		    AND ai_start_id IS NOT NULL AND ai_start_id <> ''
		    AND ai_token_hash IS NOT NULL AND ai_token_hash <> ''
		    AND ai_provider_id IS NOT NULL AND ai_provider_id <> ''
		    AND ai_provider_type IS NOT NULL AND ai_provider_type <> ''
		    AND ai_provider_scope IS NOT NULL AND ai_provider_scope <> ''
		    AND ai_upstream_base_url IS NOT NULL AND ai_upstream_base_url <> ''
		    AND ai_start_expires_at IS NOT NULL AND ai_start_expires_at > now()
		  )
		)`, pgTestUserAlice).Scan(&count); err != nil {
		t.Fatalf("count active AI proxy sessions: %v", err)
	}
	return count
}

func aiplxPtr(s string) *string { return &s }
