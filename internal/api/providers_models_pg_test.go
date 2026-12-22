// Postgres-backed HTTP fixture for the provider model catalog endpoint
// PUT /api/v1/model-providers/{id}/models (handlers_providers.go).
//
// These tests are OPT-IN: they skip unless PACWAI_TEST_DB_URL is set to a DSN
// for a disposable test database, e.g.
//
//	PACWAI_TEST_DB_URL='postgres://pacwai:pacwai@127.0.0.1:55432/pacwai_m3_test?sslmode=disable' \
//	    go test ./internal/api/ -run TestPutModelProviderModelsAuthorization -p=1 -v
//
// Fixture design mirrors internal/domain/providers_pg_test.go: every test
// gets its own freshly migrated, uniquely named schema (search_path =
// <schema>, public) inside the DSN's database, seeded with real
// users/workspace/team/project/membership rows and dropped with CASCADE on
// cleanup. The application database is never touched: all objects are created
// inside the per-test schema and removed afterwards. The citext extension
// required by migration 0001 must exist in the target database (pre-install
// it once: CREATE EXTENSION IF NOT EXISTS citext).
package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Qatr-io/pacwai/internal/auth"
	"github.com/Qatr-io/pacwai/internal/config"
	"github.com/Qatr-io/pacwai/internal/domain"
	"github.com/Qatr-io/pacwai/internal/migrate"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// putModelsPGTestSecret is a fake instance secret: it signs the test session
// JWTs and derives the AES key for the domain service (>= 32 chars, as
// crypto.KeyFromSecret requires).
const putModelsPGTestSecret = "pacwai-api-put-models-pg-test-secret-key-0123456789"

// Fixture row IDs (seeded per test schema by seedPutModelsPGFixtures):
//
//   - alice: instance admin (org_role admin) — no workspace membership;
//   - bob:   plain member — ws-alpha member, no project role;
//   - carol: ws-alpha member AND prj-one maintainer;
//   - dave:  ws-alpha admin (no instance role).
const (
	apiPGUserAlice = "usr-alice"
	apiPGUserBob   = "usr-bob"
	apiPGUserCarol = "usr-carol"
	apiPGUserDave  = "usr-dave"
	apiPGWorkspace = "ws-alpha"
	apiPGProject   = "prj-one"
)

// putModelsPGFixture is a fully wired API stack on an isolated, migrated
// Postgres schema: real org/domain services, real session-JWT authentication,
// and the production chi router from Handler.Routes().
type putModelsPGFixture struct {
	pool   *pgxpool.Pool
	dom    *domain.Service
	router http.Handler
	tokens map[string]string // user ID -> login session JWT

	inst          *models.ModelProvider // instance scope
	wsProv        *models.ModelProvider // ws-alpha scope
	prjProv       *models.ModelProvider // prj-one scope
	alicePersonal *models.ModelProvider
	bobPersonal   *models.ModelProvider
}

// newPutModelsPGFixture builds the fixture; it skips the test when
// PACWAI_TEST_DB_URL is unset.
func newPutModelsPGFixture(t *testing.T) *putModelsPGFixture {
	t.Helper()
	dsn := os.Getenv("PACWAI_TEST_DB_URL")
	if dsn == "" {
		t.Skip("PACWAI_TEST_DB_URL not set; skipping Postgres-backed provider catalog HTTP tests")
	}
	ctx := context.Background()

	schema := fmt.Sprintf("apiprov_%d_%d", os.Getpid(), time.Now().UnixNano())
	schemaSQL := pgx.Identifier{schema}.Sanitize()
	// citext (migration 0001) resolves via public; all unqualified objects
	// land in the per-test schema.
	searchPath := schemaSQL + ", public"

	// Bootstrap connection: create the schema before any pool exists.
	boot, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to PACWAI_TEST_DB_URL: %v", err)
	}
	if _, err := boot.Exec(ctx, "CREATE SCHEMA "+schemaSQL); err != nil {
		boot.Close(ctx)
		t.Fatalf("create test schema %s: %v", schema, err)
	}
	boot.Close(ctx)

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse PACWAI_TEST_DB_URL: %v", err)
	}
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET search_path TO "+searchPath)
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("open test pool: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		conn, err := pgx.Connect(ctx, dsn)
		if err != nil {
			t.Errorf("reconnect to drop test schema %s: %v", schema, err)
			return
		}
		defer conn.Close(ctx)
		if _, err := conn.Exec(ctx, "DROP SCHEMA IF EXISTS "+schemaSQL+" CASCADE"); err != nil {
			t.Errorf("drop test schema %s: %v", schema, err)
		}
	})

	if err := migrate.Run(ctx, pool); err != nil {
		t.Fatalf("run migrations in test schema %s: %v", schema, err)
	}
	seedPutModelsPGFixtures(ctx, t, pool)

	// Wire the stack exactly like cmd/pacwai/main.go, so the test exercises
	// the production middleware chain (session auth -> loadActor -> routes).
	orgSvc := org.New(pool)
	dom, err := domain.New(pool, putModelsPGTestSecret)
	if err != nil {
		t.Fatalf("build domain service: %v", err)
	}
	sessions := auth.NewSessions(putModelsPGTestSecret, time.Hour)
	authenticator := auth.NewAuthenticator(sessions, orgSvc.LookupPAT)
	handler := New(pool, orgSvc, dom, authenticator, sessions, &config.Config{SecretKey: putModelsPGTestSecret})

	fx := &putModelsPGFixture{pool: pool, dom: dom, router: handler.Routes(), tokens: map[string]string{}}
	for _, user := range []string{apiPGUserAlice, apiPGUserBob, apiPGUserCarol, apiPGUserDave} {
		tok, _, err := sessions.Issue(user)
		if err != nil {
			t.Fatalf("issue session for %s: %v", user, err)
		}
		fx.tokens[user] = tok
	}

	fx.inst = fx.createProvider(t, apiPGUserAlice, models.ProviderScope{}, "api-inst")
	fx.wsProv = fx.createProvider(t, apiPGUserAlice, models.ProviderScope{WorkspaceID: apiPGString(apiPGWorkspace)}, "api-ws")
	fx.prjProv = fx.createProvider(t, apiPGUserAlice, models.ProviderScope{ProjectID: apiPGString(apiPGProject)}, "api-prj")
	fx.alicePersonal = fx.createProvider(t, apiPGUserAlice, models.ProviderScope{OwnerUserID: apiPGString(apiPGUserAlice)}, "api-alice")
	fx.bobPersonal = fx.createProvider(t, apiPGUserBob, models.ProviderScope{OwnerUserID: apiPGString(apiPGUserBob)}, "api-bob")
	return fx
}

func apiPGString(v string) *string { return &v }

func seedPutModelsPGFixtures(ctx context.Context, t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	const stmts = `
	INSERT INTO users (id, email, password_hash, display_name, org_role) VALUES
		('usr-alice', 'alice@api-prov.test', 'not-a-real-hash', 'Alice', 'admin'),
		('usr-bob',   'bob@api-prov.test',   'not-a-real-hash', 'Bob',   'member'),
		('usr-carol', 'carol@api-prov.test', 'not-a-real-hash', 'Carol', 'member'),
		('usr-dave',  'dave@api-prov.test',  'not-a-real-hash', 'Dave',  'member');
	INSERT INTO workspace (id, slug, name) VALUES
		('ws-alpha', 'ws-alpha', 'Alpha');
	INSERT INTO workspace_member (workspace_id, user_id, role) VALUES
		('ws-alpha', 'usr-dave',  'admin'),
		('ws-alpha', 'usr-carol', 'member'),
		('ws-alpha', 'usr-bob',   'member');
	INSERT INTO team (id, workspace_id, slug, name) VALUES
		('team-alpha', 'ws-alpha', 'team-alpha', 'Alpha Team');
	INSERT INTO project (id, workspace_id, team_id, name, slug, visibility, created_by) VALUES
		('prj-one', 'ws-alpha', 'team-alpha', 'One', 'prj-one', 'workspace', 'usr-alice');
	INSERT INTO project_member (project_id, user_id, role) VALUES
		('prj-one', 'usr-carol', 'maintainer');
	`
	if _, err := pool.Exec(ctx, stmts); err != nil {
		t.Fatalf("seed put-models test fixtures: %v", err)
	}
}

func (fx *putModelsPGFixture) createProvider(t *testing.T, creator string, scope models.ProviderScope, slug string) *models.ModelProvider {
	t.Helper()
	p, err := fx.dom.CreateModelProviderInScope(context.Background(), scope, domain.CreateModelProviderInput{
		Name: slug, Slug: slug, BaseURL: "https://" + slug + ".example.com/v1",
	}, creator)
	if err != nil {
		t.Fatalf("create %s-scope provider %q: %v", scope.Name(), slug, err)
	}
	return p
}

// putModels issues PUT /api/v1/model-providers/{id}/models as the given user,
// authenticated with that user's real login session JWT through the
// production router.
func (fx *putModelsPGFixture) putModels(t *testing.T, userID, providerID, body string) *httptest.ResponseRecorder {
	t.Helper()
	tok, ok := fx.tokens[userID]
	if !ok {
		t.Fatalf("no session token for user %q", userID)
	}
	req := httptest.NewRequest(http.MethodPut, "/api/v1/model-providers/"+providerID+"/models", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	fx.router.ServeHTTP(rec, req)
	return rec
}
