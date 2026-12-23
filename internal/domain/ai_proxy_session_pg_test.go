package domain

// PostgreSQL-backed regression tests for the AI-proxy session reservation,
// request resolver, and lifecycle contract. State is staged deterministically
// with direct SQL; these tests use no sleeps or cluster calls.
//
// OPT-IN: ssService refuses any database other than the disposable local
// pacwai_m3_test database. Run with:
//
//	PACWAI_TEST_DB_URL='postgres://pacwai:pacwai@127.0.0.1:55432/pacwai_m3_test?sslmode=disable' \
//	    go test ./internal/domain/ -run TestAIProxySessionPG -p=1 -v

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Qatr-io/pacwai/internal/auth"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

const aipgProxyURL = "http://pacwai.example/api/v1/ai-proxy"
const aipgProviderBaseURL = "https://ai-upstream.example/v1"

type aipgReservationRow struct {
	StartID         string
	TokenHash       string
	ProviderID      string
	ProviderType    string
	ProviderScope   string
	UpstreamBaseURL string
	ExpiresAt       time.Time
}

func TestAIProxySessionPGReservationPersistsSevenFieldsAndResolvesEarly(t *testing.T) {
	svc, pool := ssService(t)
	ctx := context.Background()
	aipgSeedAccess(t, svc, pool)
	provider := aipgCreateProvider(t, svc)
	aipgGrantEndpoint(t, svc, provider.ID, aipgProviderBaseURL)
	aipgSeedSession(t, pool, "aipg-reservation", models.SessionCreated)

	start := aipgReserve(t, svc, "aipg-reservation", provider)
	var row aipgReservationRow
	err := pool.QueryRow(ctx, `
		SELECT ai_start_id, ai_token_hash, ai_provider_id, ai_provider_type,
		       ai_provider_scope, ai_upstream_base_url, ai_start_expires_at
		FROM agent_session WHERE id=$1`, "aipg-reservation").Scan(
		&row.StartID, &row.TokenHash, &row.ProviderID, &row.ProviderType,
		&row.ProviderScope, &row.UpstreamBaseURL, &row.ExpiresAt)
	if err != nil {
		t.Fatalf("read reservation at rest: %v", err)
	}

	if row.StartID != start.ID || row.TokenHash != start.Hash {
		t.Errorf("generation/token pin at rest = (%q, %q), want start (%q, %q)",
			row.StartID, row.TokenHash, start.ID, start.Hash)
	}
	if row.ProviderID != provider.ID || row.ProviderType != provider.ProviderType ||
		row.ProviderScope != start.ProviderScope || row.UpstreamBaseURL != aipgProviderBaseURL {
		t.Errorf("provider pin at rest = (%q, %q, %q, %q), want (%q, %q, %q, %q)",
			row.ProviderID, row.ProviderType, row.ProviderScope, row.UpstreamBaseURL,
			provider.ID, provider.ProviderType, "instance", aipgProviderBaseURL)
	}
	if !row.ExpiresAt.After(time.Now()) {
		t.Errorf("reservation expiry = %s, want a future timestamp", row.ExpiresAt)
	}

	got, err := svc.ResolveAIProxyRequest(ctx, start.Hash)
	if err != nil {
		t.Fatalf("ResolveAIProxyRequest before session start: %v", err)
	}
	if got.BaseURL != aipgProviderBaseURL || got.ProviderType != provider.ProviderType ||
		got.Credential != "aipg-provider-secret" || got.Keyless {
		t.Errorf("early resolution = %+v, want pinned base/type and current non-keyless credential", got)
	}
}

func TestAIProxySessionPGResolverRunningRequiresCoordinatesAndNullExpiry(t *testing.T) {
	svc, pool := ssService(t)
	ctx := context.Background()
	aipgSeedAccess(t, svc, pool)
	provider := aipgCreateProvider(t, svc)
	aipgGrantEndpoint(t, svc, provider.ID, aipgProviderBaseURL)
	aipgSeedSession(t, pool, "aipg-running", models.SessionCreated)
	start := aipgReserve(t, svc, "aipg-running", provider)

	t.Run("running with pod coordinates and null expiry succeeds", func(t *testing.T) {
		aipgSetRunning(t, pool, start, true, true, false)
		got, err := svc.ResolveAIProxyRequest(ctx, start.Hash)
		if err != nil {
			t.Fatalf("ResolveAIProxyRequest: %v", err)
		}
		if got.BaseURL != aipgProviderBaseURL {
			t.Errorf("resolved base URL = %q, want %q", got.BaseURL, aipgProviderBaseURL)
		}
	})
	t.Run("running with non-null expiry fails", func(t *testing.T) {
		aipgSetRunning(t, pool, start, true, true, true)
		_, err := svc.ResolveAIProxyRequest(ctx, start.Hash)
		aipgRequireNotFound(t, err, "running reservation with expiry")
	})
	t.Run("running without namespace fails", func(t *testing.T) {
		aipgSetRunning(t, pool, start, false, true, false)
		_, err := svc.ResolveAIProxyRequest(ctx, start.Hash)
		aipgRequireNotFound(t, err, "running reservation without namespace")
	})
	t.Run("running without pod fails", func(t *testing.T) {
		aipgSetRunning(t, pool, start, true, false, false)
		_, err := svc.ResolveAIProxyRequest(ctx, start.Hash)
		aipgRequireNotFound(t, err, "running reservation without pod")
	})
}

func TestAIProxySessionPGResolverRejectsExpiredCreatedStoppedErrorAndWrongToken(t *testing.T) {
	svc, pool := ssService(t)
	ctx := context.Background()
	aipgSeedAccess(t, svc, pool)
	provider := aipgCreateProvider(t, svc)
	aipgGrantEndpoint(t, svc, provider.ID, aipgProviderBaseURL)

	tests := []struct {
		name   string
		status string
		expire bool
		token  bool
	}{
		{name: "created but expired", status: models.SessionCreated, expire: true},
		{name: "stopped", status: models.SessionStopped},
		{name: "error", status: models.SessionError},
		{name: "wrong token", status: models.SessionCreated, token: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id := "aipg-" + tt.status + "-" + map[bool]string{true: "invalid", false: "valid"}[tt.expire]
			aipgSeedSession(t, pool, id, models.SessionCreated)
			start := aipgReserve(t, svc, id, provider)
			if tt.expire {
				if _, err := pool.Exec(ctx, `
					UPDATE agent_session
					SET ai_start_expires_at=now() - interval '1 minute'
					WHERE id=$1`, id); err != nil {
					t.Fatalf("expire reservation: %v", err)
				}
			} else if tt.status != models.SessionCreated {
				if _, err := pool.Exec(ctx, `
					UPDATE agent_session SET status=$2 WHERE id=$1`, id, tt.status); err != nil {
					t.Fatalf("move reservation to %s: %v", tt.status, err)
				}
			}
			tokenHash := start.Hash
			if tt.token {
				tokenHash = auth.HashAIToken("wrong-token")
			}
			_, err := svc.ResolveAIProxyRequest(ctx, tokenHash)
			aipgRequireNotFound(t, err, tt.name)
		})
	}
}

func TestAIProxySessionPGResolverRejectsProviderPinAndPolicyChanges(t *testing.T) {
	svc, pool := ssService(t)
	ctx := context.Background()
	aipgSeedAccess(t, svc, pool)
	provider := aipgCreateProvider(t, svc)
	aipgGrantEndpoint(t, svc, provider.ID, aipgProviderBaseURL)
	aipgSeedSession(t, pool, "aipg-change", models.SessionCreated)
	start := aipgReserve(t, svc, "aipg-change", provider)

	t.Run("provider base URL pin changes", func(t *testing.T) {
		changed := "https://changed-upstream.example/v1"
		if _, err := svc.PatchModelProviderInScope(ctx, provider.ID, nil, &changed, nil, nil, nil); err != nil {
			t.Fatalf("patch provider base URL: %v", err)
		}
		t.Cleanup(func() {
			restore := aipgProviderBaseURL
			if _, err := svc.PatchModelProviderInScope(context.Background(), provider.ID, nil, &restore, nil, nil, nil); err != nil {
				t.Errorf("restore provider base URL: %v", err)
			}
		})
		_, err := svc.ResolveAIProxyRequest(ctx, start.Hash)
		aipgRequireNotFound(t, err, "changed provider base URL")
	})

	t.Run("provider scope pin changes", func(t *testing.T) {
		if _, err := pool.Exec(ctx, `
			UPDATE model_provider SET workspace_id=$2 WHERE id=$1`, provider.ID, pgTestWsAlpha); err != nil {
			t.Fatalf("change provider scope: %v", err)
		}
		t.Cleanup(func() {
			if _, err := pool.Exec(context.Background(), `
				UPDATE model_provider SET workspace_id=NULL WHERE id=$1`, provider.ID); err != nil {
				t.Errorf("restore provider scope: %v", err)
			}
		})
		_, err := svc.ResolveAIProxyRequest(ctx, start.Hash)
		aipgRequireNotFound(t, err, "changed provider scope")
	})

	t.Run("endpoint policy changes", func(t *testing.T) {
		if _, err := svc.PutInstanceAIEndpoints(ctx, []models.AIAgentEndpoint{{
			ProviderID: provider.ID,
			BaseURL:    "https://revoked-upstream.example/v1",
		}}); err != nil {
			t.Fatalf("replace endpoint policy: %v", err)
		}
		t.Cleanup(func() {
			if _, err := svc.PutInstanceAIEndpoints(context.Background(), []models.AIAgentEndpoint{{
				ProviderID: provider.ID,
				BaseURL:    aipgProviderBaseURL,
			}}); err != nil {
				t.Errorf("restore endpoint policy: %v", err)
			}
		})
		_, err := svc.ResolveAIProxyRequest(ctx, start.Hash)
		aipgRequireNotFound(t, err, "changed endpoint policy")
	})

	t.Run("credential rotation uses the current credential", func(t *testing.T) {
		// Credentials are deliberately not generation pins: every request must
		// reload the current raw winning row and use its current plaintext. A
		// rotation is therefore allowed; an explicit revocation is not.
		if _, err := svc.PatchModelProviderInScope(ctx, provider.ID, nil, nil, nil, aipgPtr("aipg-replacement-secret"), nil); err != nil {
			t.Fatalf("rotate provider credential: %v", err)
		}
		got, err := svc.ResolveAIProxyRequest(ctx, start.Hash)
		if err != nil {
			t.Fatalf("ResolveAIProxyRequest after credential rotation: %v", err)
		}
		if got.Credential != "aipg-replacement-secret" || got.Keyless {
			t.Errorf("resolution after rotation = (%q, keyless=%t), want current replacement credential", got.Credential, got.Keyless)
		}
	})
	t.Run("cleared credential is refused", func(t *testing.T) {
		if _, err := svc.UpsertModelProviderKeyOverride(ctx, provider.ID, models.ProviderScope{}, nil, true); err != nil {
			t.Fatalf("clear provider credential: %v", err)
		}
		_, err := svc.ResolveAIProxyRequest(ctx, start.Hash)
		pgRequireErrKind(t, err, org.ErrConflict, "cleared provider credential")
	})
}

func TestAIProxySessionPGFailCannotClearRunningOrNewerGeneration(t *testing.T) {
	svc, pool := ssService(t)
	ctx := context.Background()
	aipgSeedAccess(t, svc, pool)
	provider := aipgCreateProvider(t, svc)
	aipgSeedSession(t, pool, "aipg-compensation", models.SessionCreated)
	start := aipgReserve(t, svc, "aipg-compensation", provider)
	newer := &aiProxyStart{
		ID: start.ID + "-newer", Hash: start.Hash,
		ProviderID: start.ProviderID, ProviderType: start.ProviderType,
		ProviderScope: start.ProviderScope, UpstreamBaseURL: start.UpstreamBaseURL,
	}
	stale := &aiProxyStart{ID: start.ID + "-stale"}

	t.Run("running row", func(t *testing.T) {
		if _, err := pool.Exec(ctx, `
			UPDATE agent_session
			SET status='running', k8s_namespace='aipg-ns', k8s_pod='aipg-pod',
			    ai_start_id=$2, ai_start_expires_at=NULL
			WHERE id=$1`, "aipg-compensation", newer.ID); err != nil {
			t.Fatalf("move reservation to running: %v", err)
		}
		if err := svc.failAIProxyStart(ctx, pgTestUserAlice, pgTestPrjOne, "aipg-compensation", stale); err != nil {
			t.Fatalf("failAIProxyStart against running row: %v", err)
		}
		if status := ssStatus(t, pool, "aipg-compensation"); status != models.SessionRunning {
			t.Errorf("status after stale compensation = %q, want %q", status, models.SessionRunning)
		}
		aipgRequireReservationUnchanged(t, pool, "aipg-compensation", newer)
	})

	t.Run("newer created generation", func(t *testing.T) {
		if _, err := pool.Exec(ctx, `
			UPDATE agent_session
			SET status='created', k8s_namespace=NULL, k8s_pod=NULL,
			    ai_start_id=$2, ai_start_expires_at=now() + interval '5 minutes'
			WHERE id=$1`, "aipg-compensation", newer.ID); err != nil {
			t.Fatalf("install newer generation: %v", err)
		}
		if err := svc.failAIProxyStart(ctx, pgTestUserAlice, pgTestPrjOne, "aipg-compensation", stale); err != nil {
			t.Fatalf("failAIProxyStart against newer generation: %v", err)
		}
		if status := ssStatus(t, pool, "aipg-compensation"); status != models.SessionCreated {
			t.Errorf("status after stale compensation = %q, want %q", status, models.SessionCreated)
		}
		aipgRequireReservationUnchanged(t, pool, "aipg-compensation", newer)
	})
}

func TestAIProxySessionPGStopClearsAllSevenReservationFields(t *testing.T) {
	svc, pool := ssService(t)
	ctx := context.Background()
	aipgSeedAccess(t, svc, pool)
	provider := aipgCreateProvider(t, svc)
	aipgSeedSession(t, pool, "aipg-stop", models.SessionCreated)
	aipgReserve(t, svc, "aipg-stop", provider)
	ssWire(t, svc)

	if _, err := svc.StopAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "aipg-stop"); err != nil {
		t.Fatalf("StopAgentSession: %v", err)
	}
	var count int
	if err := pool.QueryRow(ctx, `
		SELECT (
		  ai_start_id IS NULL)::int + (ai_token_hash IS NULL)::int +
		  (ai_provider_id IS NULL)::int + (ai_provider_type IS NULL)::int +
		  (ai_provider_scope IS NULL)::int + (ai_upstream_base_url IS NULL)::int +
		  (ai_start_expires_at IS NULL)::int
		FROM agent_session WHERE id=$1`, "aipg-stop").Scan(&count); err != nil {
		t.Fatalf("read cleared reservation: %v", err)
	}
	if count != 7 {
		t.Errorf("NULL reservation fields after stop = %d, want 7", count)
	}
	if status := ssStatus(t, pool, "aipg-stop"); status != models.SessionStopped {
		t.Errorf("status after stop = %q, want %q", status, models.SessionStopped)
	}
}

func TestAIProxySessionPGQuotaExcludesResidueAndCountsValidReservations(t *testing.T) {
	svc, pool := ssService(t)
	ctx := context.Background()
	aipgSeedAccess(t, svc, pool)
	provider := aipgCreateProvider(t, svc)

	aipgSeedResidue(t, pool, "aipg-residue-expired", models.SessionCreated, true)
	aipgSeedResidue(t, pool, "aipg-residue-error", models.SessionError, false)
	aipgSeedResidue(t, pool, "aipg-residue-stopped", models.SessionStopped, false)

	aipgSeedSession(t, pool, "aipg-quota-1", models.SessionCreated)
	aipgReserve(t, svc, "aipg-quota-1", provider)
	aipgSeedSession(t, pool, "aipg-quota-2", models.SessionCreated)
	aipgReserve(t, svc, "aipg-quota-2", provider)
	aipgSeedSession(t, pool, "aipg-quota-3", models.SessionCreated)
	aipgReserve(t, svc, "aipg-quota-3", provider)

	aipgSeedSession(t, pool, "aipg-quota-4", models.SessionCreated)
	_, err := svc.reserveAIProxyStart(ctx, pgTestUserAlice, pgTestPrjOne, "aipg-quota-4",
		provider, aipgProviderBaseURL, "instance", false)
	pgRequireErrKind(t, err, org.ErrConflict, "fourth valid AI proxy reservation")
}

func aipgSeedAccess(t *testing.T, svc *Service, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO workspace_member (workspace_id, user_id, role)
		VALUES ($1,$2,'admin'), ($3,$4,'admin')`,
		pgTestWsAlpha, pgTestUserAlice, pgTestWsBeta, pgTestUserAlice); err != nil {
		t.Fatalf("seed workspace memberships: %v", err)
	}
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO project_member (project_id, user_id, role)
		VALUES ($1,$2,'maintainer'), ($3,$4,'maintainer')`,
		pgTestPrjOne, pgTestUserAlice, pgTestPrjTwo, pgTestUserAlice); err != nil {
		t.Fatalf("seed project memberships: %v", err)
	}
	if err := svc.SetAIProxyConfig(true, aipgProxyURL); err != nil {
		t.Fatalf("SetAIProxyConfig: %v", err)
	}
}

func aipgCreateProvider(t *testing.T, svc *Service) *models.ModelProvider {
	t.Helper()
	provider := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{}, CreateModelProviderInput{
		Name: "AI proxy regression", Slug: "ai-proxy-regression", ProviderType: models.ProviderTypeOpenAI,
		BaseURL: aipgProviderBaseURL, APIKey: "aipg-provider-secret",
	})
	if provider.ID == "" {
		t.Fatal("created provider has no ID")
	}
	return provider
}

func aipgGrantEndpoint(t *testing.T, svc *Service, providerID, baseURL string) {
	t.Helper()
	if _, err := svc.PutInstanceAIEndpoints(context.Background(), []models.AIAgentEndpoint{{
		ProviderID: providerID,
		BaseURL:    baseURL,
	}}); err != nil {
		t.Fatalf("grant AI endpoint: %v", err)
	}
}

func aipgSeedSession(t *testing.T, pool *pgxpool.Pool, id, status string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO agent_session (id,user_id,project_id,title,status)
		VALUES ($1,$2,$3,$4,$5)`, id, pgTestUserAlice, pgTestPrjOne, "AI proxy regression", status); err != nil {
		t.Fatalf("seed session %s: %v", id, err)
	}
}

func aipgReserve(t *testing.T, svc *Service, sessionID string, provider *models.ModelProvider) *aiProxyStart {
	t.Helper()
	start, err := svc.reserveAIProxyStart(context.Background(), pgTestUserAlice, pgTestPrjOne, sessionID,
		provider, aipgProviderBaseURL, "instance", false)
	if err != nil {
		t.Fatalf("reserveAIProxyStart(%s): %v", sessionID, err)
	}
	return start
}

func aipgSetRunning(t *testing.T, pool *pgxpool.Pool, start *aiProxyStart, namespace, pod, keepExpiry bool) {
	t.Helper()
	namespaceValue := "NULL"
	if namespace {
		namespaceValue = "'aipg-ns'"
	}
	podValue := "NULL"
	if pod {
		podValue = "'aipg-pod'"
	}
	expiry := "NULL"
	if keepExpiry {
		expiry = "now() + interval '5 minutes'"
	}
	query := `
		UPDATE agent_session
		SET status='running', k8s_namespace=` + namespaceValue + `, k8s_pod=` + podValue + `,
		    ai_start_expires_at=` + expiry + `
		WHERE ai_start_id=$1`
	if _, err := pool.Exec(context.Background(), query, start.ID); err != nil {
		t.Fatalf("stage running reservation: %v", err)
	}
}

func aipgSeedResidue(t *testing.T, pool *pgxpool.Pool, id, status string, expired bool) {
	t.Helper()
	expires := "NULL"
	if expired {
		expires = "now() - interval '1 minute'"
	}
	query := `
		INSERT INTO agent_session (
		  id,user_id,project_id,title,status,
		  ai_start_id,ai_token_hash,ai_provider_id,ai_provider_type,
		  ai_provider_scope,ai_upstream_base_url,ai_start_expires_at
		) VALUES (
		  $1,$2,$3,'stale residue',$4,
		  $5,$6,'aipg-residue-provider','openai','instance',$7,` + expires + `
		)`
	if _, err := pool.Exec(context.Background(), query, id, pgTestUserAlice, pgTestPrjOne, status,
		"residue-"+id, "residue-token-"+id, aipgProviderBaseURL); err != nil {
		t.Fatalf("seed %s reservation residue: %v", status, err)
	}
}

func aipgRequireReservationUnchanged(t *testing.T, pool *pgxpool.Pool, sessionID string, want *aiProxyStart) {
	t.Helper()
	var got aiProxyStart
	if err := pool.QueryRow(context.Background(), `
		SELECT ai_start_id,ai_token_hash,ai_provider_id,ai_provider_type,
		       ai_provider_scope,ai_upstream_base_url
		FROM agent_session WHERE id=$1`, sessionID).Scan(
		&got.ID, &got.Hash, &got.ProviderID, &got.ProviderType,
		&got.ProviderScope, &got.UpstreamBaseURL); err != nil {
		t.Fatalf("read unchanged reservation: %v", err)
	}
	if got != *want {
		t.Errorf("reservation changed after stale compensation: got=%+v want=%+v", got, *want)
	}
}

func aipgRequireNotFound(t *testing.T, err error, label string) {
	t.Helper()
	pgRequireErrKind(t, err, org.ErrNotFound, label)
}

func aipgPtr(s string) *string { return &s }
