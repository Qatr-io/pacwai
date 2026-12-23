package api

// Postgres-backed HTTP contract tests for the session PVC / persistent
// storage slice (plan: "Sessions VS Code — PVC persistant et clonage
// multi-dépôts").
//
// Contract pinned here (public HTTP surface only):
//   - new instance-admin routes GET/PUT /api/v1/instance/settings/session-storage
//     (exactly {enabled,min_storage_size,max_storage_size}) and
//     GET/PUT /api/v1/instance/settings/git-clone ({allowed_hosts}); the
//     storage setting starts disabled with null bounds, accepts only a full
//     atomic PUT, normalizes Kubernetes quantities, enforces positive
//     min<=max bounds when enabled, forces null bounds when disabled, and
//     leaves state unchanged on any 422;
//   - session creation accepts optional persistent_storage (bool) and
//     storage_size (Kubernetes quantity); disabled persistence rejects
//     persistent creation with 409, omitted new-PVC size uses the admin
//     minimum, explicit sizes outside the admin interval are 409, malformed
//     sizes are 422, and shrinking an existing PVC remains 409 with the
//     existing size; the existing session PATCH cannot change storage_size;
//   - the persistent-session lease lifecycle through start/stop: a second
//     start for the same (user, project) pair is a 409 while the first
//     lease is held, stop releases it;
//   - disabling preserves existing PVC/session data but blocks persistent
//     starts before runner/PVC access;
//   - a project with repo links sends EVERY link (stable provider/owner/name
//     order, normalized relative <provider>/<owner>/<repo> paths, GitLab
//     subgroups included) to the session runner with the PERSONAL git PAT as
//     the only clone credential — never a workspace/project token — and only
//     after the HTTPS host allowlist permits every target (fail-closed when
//     the allowlist is empty, HTTP repos refused, missing PAT refused).
//
// These tests are OPT-IN: they skip unless PACWAI_TEST_DB_URL is set to the
// disposable test database, e.g.
//
//	PACWAI_TEST_DB_URL='postgres://pacwai:pacwai@127.0.0.1:55432/pacwai_m3_test?sslmode=disable' \
//	    go test ./internal/api/ -run 'TestInstanceSettings|TestInstanceSessionStorage|TestInstanceGitClone|TestCreateAgentSessionStorage|TestPatchAgentSessionCannotChange|TestPersistent|TestDisablePersistentStorage|TestStartWith' -p=1 -v
//
// Fixture design mirrors providers_models_pg_test.go: every test gets its own
// freshly migrated, uniquely named schema (search_path isolated, dropped
// CASCADE on cleanup) and a fully wired production stack (real org/domain
// services, real session-JWT auth, production chi router) with a recording
// fake session runner. The application database is never touched.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/Qatr-io/pacwai/internal/auth"
	"github.com/Qatr-io/pacwai/internal/config"
	"github.com/Qatr-io/pacwai/internal/domain"
	"github.com/Qatr-io/pacwai/internal/migrate"
	"github.com/Qatr-io/pacwai/internal/org"
	"github.com/Qatr-io/pacwai/internal/runner"
)

// ---------- route registration (no database) ----------

// TestInstanceSettingsRoutesRegistered pins the two dedicated instance-admin
// settings routes required by the plan (no generic key/value settings API),
// and the preservation of the provider model catalog write route
// (PUT /model-providers/{id}/models stays the unique catalog write).
func TestInstanceSettingsRoutesRegistered(t *testing.T) {
	h := &Handler{}
	want := map[string]bool{
		http.MethodGet + " /api/v1/instance/settings/session-storage":     false,
		http.MethodPut + " /api/v1/instance/settings/session-storage":     false,
		http.MethodGet + " /api/v1/instance/settings/git-clone":           false,
		http.MethodPut + " /api/v1/instance/settings/git-clone":           false,
		http.MethodPut + " /api/v1/model-providers/{id}/models":           false, // preserved catalog write path
		http.MethodPost + " /api/v1/model-providers/{id}/models/discover": false,
	}
	routes, ok := h.Routes().(chi.Routes)
	if !ok {
		t.Fatal("API router does not expose chi route metadata")
	}
	if err := chi.Walk(routes, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		route = strings.TrimSuffix(route, "/")
		key := method + " " + route
		if _, ok := want[key]; ok {
			want[key] = true
		}
		return nil
	}); err != nil {
		t.Fatalf("walking API routes: %v", err)
	}
	for route, found := range want {
		if !found {
			t.Errorf("missing route %s", route)
		}
	}
}

// ---------- fixture ----------

const issTestSecret = "pacwai-api-instance-settings-pg-test-secret-key-0123456789"

const (
	issUserAlice = "usr-alice" // instance admin (org_role admin), no workspace membership
	issUserBob   = "usr-bob"   // plain workspace member
	issUserCarol = "usr-carol" // workspace member AND prj-one maintainer (session owner)
	issWorkspace = "ws-alpha"
	issProject   = "prj-one"
)

// issRequireTestDatabase rejects any database other than the disposable
// migration-test database named by the plan (same guard as the migrate suite).
func issRequireTestDatabase(t *testing.T) {
	t.Helper()
	dsn := os.Getenv("PACWAI_TEST_DB_URL")
	if dsn == "" {
		t.Skip("PACWAI_TEST_DB_URL not set; skipping Postgres-backed instance-settings HTTP tests")
	}
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatal("PACWAI_TEST_DB_URL must be a postgres:// or postgresql:// URL")
	}
	if database := strings.TrimPrefix(u.Path, "/"); database != "pacwai_m3_test" {
		t.Fatalf("refusing to run tests against database %q; PACWAI_TEST_DB_URL must target pacwai_m3_test", database)
	}
	if host := u.Hostname(); host != "127.0.0.1" && host != "::1" && host != "localhost" {
		t.Fatalf("refusing to run tests against remote host %q", host)
	}
}

// issSessionRecorder is a recording fake session runner: it captures every
// SessionRequest and StopSession call so tests can pin the wire contract
// (personal PAT only, all repo links, storage fields) without a cluster. It
// also simulates the runner-owned PVC boundary just enough for the API
// contract: one retained request size per (user, project), explicit shrink
// rejection, and no shrink mutation.
type issSessionRecorder struct {
	mu       sync.Mutex
	starts   []runner.SessionRequest
	stops    [][2]string
	stopErr  error
	startErr error
	pvcSizes map[[2]string]string
}

var _ runner.SessionRunner = (*issSessionRecorder)(nil)

func (r *issSessionRecorder) StartSession(_ context.Context, req runner.SessionRequest) (string, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.starts = append(r.starts, req)
	if r.startErr != nil {
		return "", "", r.startErr
	}
	if req.PersistentStorage {
		key := [2]string{req.UserID, req.ProjectID}
		existing, ok := r.pvcSizes[key]
		if ok && req.StorageSize != "" {
			wanted, err := resource.ParseQuantity(req.StorageSize)
			if err != nil {
				return "", "", fmt.Errorf("fake runner: parse requested storage size %q: %w", req.StorageSize, err)
			}
			current := resource.MustParse(existing)
			if wanted.Cmp(current) < 0 {
				return "", "", org.ErrConflictf("requested storage size %s is below existing PVC size %s", wanted.String(), current.String())
			}
			if wanted.Cmp(current) > 0 {
				r.pvcSizes[key] = wanted.String()
			}
		} else if req.StorageSize != "" {
			quantity, err := resource.ParseQuantity(req.StorageSize)
			if err != nil {
				return "", "", fmt.Errorf("fake runner: parse requested storage size %q: %w", req.StorageSize, err)
			}
			r.pvcSizes[key] = quantity.String()
		}
	}
	return "iss-ns", "iss-pod-" + req.SessionID, nil
}

func (r *issSessionRecorder) StopSession(_ context.Context, ns, pod string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopErr != nil {
		return r.stopErr
	}
	r.stops = append(r.stops, [2]string{ns, pod})
	return nil
}

func (r *issSessionRecorder) SessionTarget(_ context.Context, _, _ string) (runner.SessionTarget, error) {
	return runner.SessionTarget{}, runner.ErrSessionTargetNotReady
}

func (r *issSessionRecorder) startCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.starts)
}

func (r *issSessionRecorder) lastRequest(t *testing.T) runner.SessionRequest {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.starts) == 0 {
		t.Fatal("session runner received no StartSession call")
	}
	return r.starts[len(r.starts)-1]
}

// setPVCSize stages a retained runner-side PVC size for a pair. It lets the
// HTTP tests exercise reattach/shrink behavior without a Kubernetes cluster.
func (r *issSessionRecorder) setPVCSize(userID, projectID, size string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pvcSizes == nil {
		r.pvcSizes = map[[2]string]string{}
	}
	r.pvcSizes[[2]string{userID, projectID}] = size
}

func (r *issSessionRecorder) pvcSize(userID, projectID string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	size, ok := r.pvcSizes[[2]string{userID, projectID}]
	return size, ok
}

// issPGFixture is a fully wired API stack on an isolated, migrated Postgres
// schema with a recording session runner attached to the domain service.
type issPGFixture struct {
	pool   *pgxpool.Pool
	dom    *domain.Service
	router http.Handler
	rec    *issSessionRecorder
	tokens map[string]string // user ID -> login session JWT
}

func newInstanceSettingsPGFixture(t *testing.T) *issPGFixture {
	t.Helper()
	issRequireTestDatabase(t)
	ctx := context.Background()

	schema := fmt.Sprintf("apiconf_%d_%d", os.Getpid(), time.Now().UnixNano())
	schemaSQL := pgx.Identifier{schema}.Sanitize()
	searchPath := schemaSQL + ", public"

	boot, err := pgx.Connect(ctx, os.Getenv("PACWAI_TEST_DB_URL"))
	if err != nil {
		t.Fatalf("connect to PACWAI_TEST_DB_URL: %v", err)
	}
	if _, err := boot.Exec(ctx, "CREATE SCHEMA "+schemaSQL); err != nil {
		boot.Close(ctx)
		t.Fatalf("create test schema %s: %v", schema, err)
	}
	boot.Close(ctx)

	cfg, err := pgxpool.ParseConfig(os.Getenv("PACWAI_TEST_DB_URL"))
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
		conn, err := pgx.Connect(ctx, os.Getenv("PACWAI_TEST_DB_URL"))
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
	seedIssPGFixtures(ctx, t, pool)

	orgSvc := org.New(pool)
	dom, err := domain.New(pool, issTestSecret)
	if err != nil {
		t.Fatalf("build domain service: %v", err)
	}
	rec := &issSessionRecorder{pvcSizes: map[[2]string]string{}}
	dom.SetSessionRunner(rec)
	sessions := auth.NewSessions(issTestSecret, time.Hour)
	authenticator := auth.NewAuthenticator(sessions, orgSvc.LookupPAT)
	handler := New(pool, orgSvc, dom, authenticator, sessions, &config.Config{SecretKey: issTestSecret})

	fx := &issPGFixture{pool: pool, dom: dom, router: handler.Routes(), rec: rec, tokens: map[string]string{}}
	for _, user := range []string{issUserAlice, issUserBob, issUserCarol} {
		tok, _, err := sessions.Issue(user)
		if err != nil {
			t.Fatalf("issue session for %s: %v", user, err)
		}
		fx.tokens[user] = tok
	}
	return fx
}

func seedIssPGFixtures(ctx context.Context, t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	const stmts = `
	INSERT INTO users (id, email, password_hash, display_name, org_role) VALUES
		('usr-alice', 'alice@api-conf.test', 'not-a-real-hash', 'Alice', 'admin'),
		('usr-bob',   'bob@api-conf.test',   'not-a-real-hash', 'Bob',   'member'),
		('usr-carol', 'carol@api-conf.test', 'not-a-real-hash', 'Carol', 'member');
	INSERT INTO workspace (id, slug, name) VALUES
		('ws-alpha', 'ws-alpha', 'Alpha');
	INSERT INTO workspace_member (workspace_id, user_id, role) VALUES
		('ws-alpha', 'usr-bob',   'member'),
		('ws-alpha', 'usr-carol', 'member');
	INSERT INTO team (id, workspace_id, slug, name) VALUES
		('team-alpha', 'ws-alpha', 'team-alpha', 'Alpha Team');
	INSERT INTO project (id, workspace_id, team_id, name, slug, visibility, created_by) VALUES
		('prj-one', 'ws-alpha', 'team-alpha', 'One', 'prj-one', 'workspace', 'usr-alice');
	INSERT INTO project_member (project_id, user_id, role) VALUES
		('prj-one', 'usr-carol', 'maintainer');
	-- Direct session startup requires a resolved default provider with an
	-- enabled model. This keyless instance provider is visible to every user
	-- and keeps the storage/API tests focused on their actual subject.
	INSERT INTO model_provider
		(id, workspace_id, name, slug, provider_type, is_default, base_url, models, created_by)
	VALUES (
		'mp-instance-default', NULL, 'Instance Default', 'instance-default', 'other', true,
		'https://models.example.com/v1',
		'[{"id":"instance-default-model","enabled":true,"is_default":true}]'::jsonb,
		'usr-alice'
	);
	`
	if _, err := pool.Exec(ctx, stmts); err != nil {
		t.Fatalf("seed instance-settings test fixtures: %v", err)
	}
}

// do issues a request against the production router as the given user,
// authenticated with that user's real login session JWT.
func (fx *issPGFixture) do(t *testing.T, method, path, user, body string) *httptest.ResponseRecorder {
	t.Helper()
	tok, ok := fx.tokens[user]
	if !ok {
		t.Fatalf("no session token for user %q", user)
	}
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("Authorization", "Bearer "+tok)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	fx.router.ServeHTTP(rec, req)
	return rec
}

// rebuildStack builds a SECOND independent handler stack on the same pool
// (fresh domain service, fresh auth): a settings value visible through it
// proves the value is persisted server-side, not cached in the first process
// wiring.
func (fx *issPGFixture) rebuildStack(t *testing.T) (http.Handler, string) {
	t.Helper()
	orgSvc := org.New(fx.pool)
	dom, err := domain.New(fx.pool, issTestSecret)
	if err != nil {
		t.Fatalf("build rebuilt domain service: %v", err)
	}
	dom.SetSessionRunner(fx.rec)
	sessions := auth.NewSessions(issTestSecret, time.Hour)
	authenticator := auth.NewAuthenticator(sessions, orgSvc.LookupPAT)
	handler := New(fx.pool, orgSvc, dom, authenticator, sessions, &config.Config{SecretKey: issTestSecret})
	tok, _, err := sessions.Issue(issUserAlice)
	if err != nil {
		t.Fatalf("issue rebuilt session for alice: %v", err)
	}
	return handler.Routes(), tok
}

// ---------- response helpers ----------

func issDoc(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode response %d: %v (body: %s)", rec.Code, err, rec.Body.String())
	}
	return doc
}

func issSessionObj(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	sess, ok := issDoc(t, rec)["session"].(map[string]any)
	if !ok {
		t.Fatalf("response %d has no session object (body: %s)", rec.Code, rec.Body.String())
	}
	return sess
}

func issStatus(t *testing.T, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, want, rec.Body.String())
	}
}

// issSeedSession inserts an agent_session row directly (house pattern: the
// domain is bypassed on purpose so a test can stage rows the current public
// API cannot produce yet, e.g. a persistent session before the creation
// fields exist).
func issSeedSession(t *testing.T, pool *pgxpool.Pool, id, userID, projectID string, persistent bool, size *string) {
	t.Helper()
	var err error
	if persistent {
		_, err = pool.Exec(context.Background(), `
			INSERT INTO agent_session (id, user_id, project_id, title, status, persistent_storage, storage_size)
			VALUES ($1,$2,$3,'seeded','created',$4,$5)`, id, userID, projectID, persistent, size)
	} else {
		_, err = pool.Exec(context.Background(), `
			INSERT INTO agent_session (id, user_id, project_id, title, status)
			VALUES ($1,$2,$3,'seeded','created')`, id, userID, projectID)
	}
	if err != nil {
		t.Fatalf("seed agent_session %s (persistent=%t size=%v): %v — does agent_session carry persistent_storage/storage_size?", id, persistent, size, err)
	}
}

func issMarkSessionStopped(t *testing.T, pool *pgxpool.Pool, sessionID string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`UPDATE agent_session SET status='stopped' WHERE id=$1`, sessionID); err != nil {
		t.Fatalf("mark session %s stopped: %v", sessionID, err)
	}
}

func issSessionStatus(t *testing.T, pool *pgxpool.Pool, sessionID string) string {
	t.Helper()
	var status string
	if err := pool.QueryRow(context.Background(),
		`SELECT status FROM agent_session WHERE id=$1`, sessionID).Scan(&status); err != nil {
		t.Fatalf("read session %s status: %v", sessionID, err)
	}
	return status
}

// issLeaseCount counts session_storage_lease rows for a (user, project) pair.
func issLeaseCount(t *testing.T, pool *pgxpool.Pool, userID, projectID string) int {
	t.Helper()
	var n int
	err := pool.QueryRow(context.Background(), `
		SELECT count(*) FROM session_storage_lease WHERE user_id=$1 AND project_id=$2`,
		userID, projectID).Scan(&n)
	if err != nil {
		t.Fatalf("query session_storage_lease for (%s,%s): %v — does the lease table exist?", userID, projectID, err)
	}
	return n
}

func issLeaseSessionID(t *testing.T, pool *pgxpool.Pool, userID, projectID string) string {
	t.Helper()
	var sessionID string
	err := pool.QueryRow(context.Background(), `
		SELECT session_id FROM session_storage_lease WHERE user_id=$1 AND project_id=$2`,
		userID, projectID).Scan(&sessionID)
	if err != nil {
		t.Fatalf("read lease session_id for (%s,%s): %v", userID, projectID, err)
	}
	return sessionID
}

func issAgentSessionCount(t *testing.T, pool *pgxpool.Pool, userID, projectID string) int {
	t.Helper()
	var n int
	err := pool.QueryRow(context.Background(), `
		SELECT count(*) FROM agent_session WHERE user_id=$1 AND project_id=$2`,
		userID, projectID).Scan(&n)
	if err != nil {
		t.Fatalf("count agent_session rows for (%s,%s): %v", userID, projectID, err)
	}
	return n
}

func issSessionStorageAtRest(t *testing.T, pool *pgxpool.Pool, sessionID string) *string {
	t.Helper()
	var size *string
	err := pool.QueryRow(context.Background(),
		`SELECT storage_size FROM agent_session WHERE id=$1`, sessionID).Scan(&size)
	if err != nil {
		t.Fatalf("read session %s storage_size: %v", sessionID, err)
	}
	return size
}

const issSessionStorageSettingsPath = "/api/v1/instance/settings/session-storage"

// issAssertSessionStorageSettings pins the exact public settings shape:
// exactly enabled/min_storage_size/max_storage_size, with null bounds when
// disabled.
func issAssertSessionStorageSettings(t *testing.T, rec *httptest.ResponseRecorder, enabled bool, min, max any) {
	t.Helper()
	issStatus(t, rec, http.StatusOK)
	doc := issDoc(t, rec)
	if len(doc) != 3 {
		t.Errorf("session-storage settings keys = %v, want exactly [enabled max_storage_size min_storage_size]", doc)
	}
	if got, ok := doc["enabled"]; !ok || got != enabled {
		t.Errorf("enabled = %v (present=%t), want %t", got, ok, enabled)
	}
	if got, ok := doc["min_storage_size"]; !ok || !reflect.DeepEqual(got, min) {
		t.Errorf("min_storage_size = %v (present=%t), want %#v", got, ok, min)
	}
	if got, ok := doc["max_storage_size"]; !ok || !reflect.DeepEqual(got, max) {
		t.Errorf("max_storage_size = %v (present=%t), want %#v", got, ok, max)
	}
}

// issEnableSessionPersistence explicitly enables persistence with the
// documented 1Gi..50Gi interval. Persistent-session tests that are unrelated
// to the admin toggle call this so they test storage policy, not the initial
// disabled state. It stages the exact revised setting in PostgreSQL; the
// dedicated settings test below still pins the public GET/PUT contract.
func issEnableSessionPersistence(t *testing.T, fx *issPGFixture) {
	t.Helper()
	issEnableSessionPersistenceBetween(t, fx, "1Gi", "50Gi")
}

func issEnableSessionPersistenceBetween(t *testing.T, fx *issPGFixture, min, max string) {
	t.Helper()
	value := fmt.Sprintf(`{"enabled":true,"min_storage_size":%q,"max_storage_size":%q}`, min, max)
	if _, err := fx.pool.Exec(context.Background(), `
		INSERT INTO instance_setting (key, value) VALUES ('session_storage', $1)
		ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value, updated_at=now()`, value); err != nil {
		t.Fatalf("stage enabled session-storage settings (%s..%s): %v", min, max, err)
	}
}

// ---------- reflection helpers for the new runner/session contract ----------
//
// The plan pins new runner.SessionRequest fields (UserID, ProjectID,
// PersistentStorage, StorageSize, Repos []SessionRepo) and new
// models.AgentSession fields (persistent_storage, storage_size). They are
// inspected reflectively so this suite compiles against the CURRENT code and
// fails at runtime (RED) until the contract lands.

func issFieldByName(v reflect.Value, name string) (reflect.Value, bool) {
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return reflect.Value{}, false
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return reflect.Value{}, false
	}
	f := v.FieldByName(name)
	return f, f.IsValid()
}

func issRequireStringField(t *testing.T, v any, name string) string {
	t.Helper()
	f, ok := issFieldByName(reflect.ValueOf(v), name)
	if !ok {
		t.Fatalf("%T has no field %q (session-storage runner contract not implemented)", v, name)
		return ""
	}
	if f.Kind() != reflect.String {
		t.Fatalf("%T field %q kind = %s, want string", v, name, f.Kind())
	}
	return f.String()
}

func issRequireBoolField(t *testing.T, v any, name string) bool {
	t.Helper()
	f, ok := issFieldByName(reflect.ValueOf(v), name)
	if !ok {
		t.Fatalf("%T has no field %q (session-storage runner contract not implemented)", v, name)
		return false
	}
	if f.Kind() != reflect.Bool {
		t.Fatalf("%T field %q kind = %s, want bool", v, name, f.Kind())
	}
	return f.Bool()
}

// issReposOf extracts the runner request's Repos slice as plain maps keyed by
// the plan-pinned SessionRepo field names (ID, Provider, BaseURL, Owner,
// Name, Path) — never tokens.
func issReposOf(t *testing.T, req runner.SessionRequest) []map[string]string {
	t.Helper()
	f, ok := issFieldByName(reflect.ValueOf(req), "Repos")
	if !ok {
		t.Fatalf("runner.SessionRequest has no field %q (multi-repo contract not implemented)", "Repos")
		return nil
	}
	if f.Kind() != reflect.Slice {
		t.Fatalf("runner.SessionRequest field Repos kind = %s, want slice", f.Kind())
	}
	out := make([]map[string]string, 0, f.Len())
	for i := 0; i < f.Len(); i++ {
		el := f.Index(i)
		m := map[string]string{}
		for _, name := range []string{"ID", "Provider", "BaseURL", "Owner", "Name", "Path"} {
			fv, ok := issFieldByName(el, name)
			if !ok {
				t.Errorf("SessionRepo element %d has no field %q", i, name)
				continue
			}
			if fv.Kind() != reflect.String {
				t.Errorf("SessionRepo element %d field %q kind = %s, want string", i, name, fv.Kind())
				continue
			}
			m[name] = fv.String()
		}
		out = append(out, m)
	}
	return out
}

// issAssertNoStringField walks every string field of v (recursing into
// slices/structs) and fails when one equals a forbidden sentinel: the
// personal PAT is the ONLY clone credential, so workspace/project repo tokens
// must never ride along on the session request.
func issAssertNoStringField(t *testing.T, v reflect.Value, forbidden ...string) {
	t.Helper()
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return
		}
		v = v.Elem()
	}
	switch v.Kind() {
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			issAssertNoStringField(t, v.Field(i), forbidden...)
		}
	case reflect.String:
		for _, f := range forbidden {
			if v.String() == f {
				t.Errorf("SessionRequest carries forbidden repository credential value %q", f)
			}
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			issAssertNoStringField(t, v.Index(i), forbidden...)
		}
	}
}

// ---------- repo-link fixture helper ----------

// issLinkRepo creates a workspace repo through the domain, links it to the
// project, and optionally sets a project token override (sentinels let the
// tests prove no workspace/project credential reaches the session runner).
func issLinkRepo(t *testing.T, fx *issPGFixture, provider, baseURL, owner, name, wsToken string, overrideToken *string) string {
	t.Helper()
	ctx := context.Background()
	repo, err := fx.dom.CreateRepoWithAccess(ctx, issWorkspace, provider, baseURL, owner, name, wsToken, "read", issUserAlice)
	if err != nil {
		t.Fatalf("CreateRepoWithAccess(%s %s %s/%s): %v", provider, baseURL, owner, name, err)
	}
	if err := fx.dom.LinkProjectRepo(ctx, issProject, repo.ID); err != nil {
		t.Fatalf("LinkProjectRepo(%s, %s): %v", issProject, repo.ID, err)
	}
	if overrideToken != nil {
		if err := fx.dom.SetProjectRepoToken(ctx, issProject, repo.ID, *overrideToken, "read"); err != nil {
			t.Fatalf("SetProjectRepoToken(%s, %s): %v", issProject, repo.ID, err)
		}
	}
	return repo.ID
}

func issStorePersonalGitPAT(t *testing.T, fx *issPGFixture, user, token string) {
	t.Helper()
	issStatus(t, fx.do(t, http.MethodPost, "/api/v1/me/secrets", user,
		fmt.Sprintf(`{"kind":"git","token":%q}`, token)), http.StatusCreated)
}

// TestPersonalSecretsAreGitOnlyAfterLegacyProviderRemoval pins the public
// generic-handler contract after migration 0019: provider is no longer a
// creatable personal secret kind (422 through the existing domain-error
// mapping), Git create/list/delete are unchanged, and deleting the removed
// provider kind is a natural 404 because no row can exist.
func TestPersonalSecretsAreGitOnlyAfterLegacyProviderRemovalAPI(t *testing.T) {
	fx := newInstanceSettingsPGFixture(t)
	const path = "/api/v1/me/secrets"

	// The domain rejection must happen before any database write.
	rec := fx.do(t, http.MethodPost, path, issUserCarol,
		`{"kind":"provider","token":"legacy-provider-token"}`)
	issStatus(t, rec, http.StatusUnprocessableEntity)
	var errorBody struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &errorBody); err != nil {
		t.Fatalf("decode provider-secret rejection: %v (body: %s)", err, rec.Body.String())
	}
	if errorBody.Error.Code != "invalid" || errorBody.Error.Message == "" {
		t.Errorf("provider-secret rejection error = %#v, want a non-empty invalid error", errorBody.Error)
	}
	var providerRows int
	if err := fx.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM user_secret WHERE user_id=$1 AND kind='provider'`, issUserCarol).Scan(&providerRows); err != nil {
		t.Fatalf("count provider secrets after rejected create: %v", err)
	}
	if providerRows != 0 {
		t.Errorf("provider secret rows after rejected create = %d, want 0", providerRows)
	}

	// Deleting a legacy kind is a 404 naturally: the migration removed all
	// such rows and the generic handler needs no provider-specific validation.
	issStatus(t, fx.do(t, http.MethodDelete, path+"/provider", issUserCarol, ""), http.StatusNotFound)

	// Git remains the sole personal secret kind and its full CRUD path works.
	const gitToken = "iss-personal-git-only-contract-token"
	rec = fx.do(t, http.MethodPost, path, issUserCarol,
		fmt.Sprintf(`{"kind":"git","token":%q}`, gitToken))
	issStatus(t, rec, http.StatusCreated)
	created := issDoc(t, rec)
	secret, _ := created["secret"].(map[string]any)
	if secret == nil {
		t.Fatalf("create response has no secret object (body: %s)", rec.Body.String())
	}
	if got := secret["kind"]; got != "git" {
		t.Errorf("created secret kind = %v, want git", got)
	}
	// Write-only: the submitted token is stored encrypted and never echoed —
	// no "token" key, not even the plaintext.
	if _, echoed := created["token"]; echoed {
		t.Errorf("create response leaked a token key (body: %s)", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), gitToken) {
		t.Errorf("create response leaked the submitted plaintext %q", gitToken)
	}

	rec = fx.do(t, http.MethodGet, path, issUserCarol, "")
	issStatus(t, rec, http.StatusOK)
	list := issDoc(t, rec)
	secrets, _ := list["secrets"].([]any)
	if len(secrets) != 1 {
		t.Fatalf("listed secrets = %v, want exactly one Git credential", list["secrets"])
	}
	row, _ := secrets[0].(map[string]any)
	if row == nil || row["kind"] != "git" {
		t.Errorf("listed secret = %v, want kind git", secrets[0])
	}
	if _, leaked := row["token_encrypted"]; leaked {
		t.Error("list response leaked the encrypted secret field")
	}

	issStatus(t, fx.do(t, http.MethodDelete, path+"/git", issUserCarol, ""), http.StatusNoContent)
	rec = fx.do(t, http.MethodGet, path, issUserCarol, "")
	issStatus(t, rec, http.StatusOK)
	list = issDoc(t, rec)
	if secrets, _ = list["secrets"].([]any); len(secrets) != 0 {
		t.Errorf("secrets after Git delete = %v, want empty", list["secrets"])
	}
}

// ---------- instance settings: session-storage enabled/min/max ----------

func TestInstanceSessionStorageSettingsAPI(t *testing.T) {
	fx := newInstanceSettingsPGFixture(t)
	const path = issSessionStorageSettingsPath

	// Instance-admin only.
	issStatus(t, fx.do(t, http.MethodGet, path, issUserBob, ""), http.StatusForbidden)
	issStatus(t, fx.do(t, http.MethodPut, path, issUserBob,
		`{"enabled":true,"min_storage_size":"1Gi","max_storage_size":"50Gi"}`), http.StatusForbidden)

	// Initial fail-closed state: disabled with both bounds null. The public
	// document has exactly the three contract fields.
	rec := fx.do(t, http.MethodGet, path, issUserAlice, "")
	issAssertSessionStorageSettings(t, rec, false, nil, nil)

	// Full atomic PUT: enabled requires both bounds and normalizes quantities
	// before storing/returning them (2048Mi == 2Gi, 51200Mi == 50Gi).
	rec = fx.do(t, http.MethodPut, path, issUserAlice,
		`{"enabled":true,"min_storage_size":"2048Mi","max_storage_size":"51200Mi"}`)
	issAssertSessionStorageSettings(t, rec, true, "2Gi", "50Gi")
	rec = fx.do(t, http.MethodGet, path, issUserAlice, "")
	issAssertSessionStorageSettings(t, rec, true, "2Gi", "50Gi")

	// Disabling is a full replacement too: omitted bounds become null.
	rec = fx.do(t, http.MethodPut, path, issUserAlice, `{"enabled":false}`)
	issAssertSessionStorageSettings(t, rec, false, nil, nil)

	// Explicit null bounds are also accepted for disabled.
	rec = fx.do(t, http.MethodPut, path, issUserAlice,
		`{"enabled":false,"min_storage_size":null,"max_storage_size":null}`)
	issAssertSessionStorageSettings(t, rec, false, nil, nil)

	// Re-enable with a different interval; the previous bounds are replaced,
	// not merged. Equal bounds are valid (min <= max).
	rec = fx.do(t, http.MethodPut, path, issUserAlice,
		`{"enabled":true,"min_storage_size":"1024Mi","max_storage_size":"51200Mi"}`)
	issAssertSessionStorageSettings(t, rec, true, "1Gi", "50Gi")
	rec = fx.do(t, http.MethodPut, path, issUserAlice,
		`{"enabled":true,"min_storage_size":"5120Mi","max_storage_size":"5120Mi"}`)
	issAssertSessionStorageSettings(t, rec, true, "5Gi", "5Gi")

	// Every invalid PUT is rejected as a whole with 422 and leaves the last
	// valid setting unchanged. This covers missing enabled, missing/null
	// bounds for enabled, malformed/nonpositive quantities, min>max, and
	// non-null bounds for disabled.
	for _, body := range []string{
		`{}`,
		`{"min_storage_size":"1Gi","max_storage_size":"50Gi"}`,
		`{"enabled":true,"max_storage_size":"50Gi"}`,
		`{"enabled":true,"min_storage_size":"1Gi"}`,
		`{"enabled":true,"min_storage_size":null,"max_storage_size":"50Gi"}`,
		`{"enabled":true,"min_storage_size":"1Gi","max_storage_size":null}`,
		`{"enabled":true,"min_storage_size":"banana","max_storage_size":"50Gi"}`,
		`{"enabled":true,"min_storage_size":"0","max_storage_size":"50Gi"}`,
		`{"enabled":true,"min_storage_size":"1Gi","max_storage_size":"-5Gi"}`,
		`{"enabled":true,"min_storage_size":"2Gi","max_storage_size":"1Gi"}`,
		`{"enabled":"yes","min_storage_size":"1Gi","max_storage_size":"50Gi"}`,
		`{"enabled":false,"min_storage_size":"1Gi","max_storage_size":"50Gi"}`,
		`{"enabled":false,"min_storage_size":"1Gi"}`,
		`{"enabled":false,"max_storage_size":"50Gi"}`,
	} {
		rec = fx.do(t, http.MethodPut, path, issUserAlice, body)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("PUT %s: status = %d, want 422 (body: %s)", body, rec.Code, rec.Body.String())
		}
		rec = fx.do(t, http.MethodGet, path, issUserAlice, "")
		issAssertSessionStorageSettings(t, rec, true, "5Gi", "5Gi")
	}

	// Persisted in PostgreSQL: a second, independently wired stack on the
	// same database reads the same exact setting.
	router2, tok2 := fx.rebuildStack(t)
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+tok2)
	rec2 := httptest.NewRecorder()
	router2.ServeHTTP(rec2, req)
	issAssertSessionStorageSettings(t, rec2, true, "5Gi", "5Gi")
}

// ---------- instance settings: git-clone allowed_hosts ----------

func TestInstanceGitCloneSettingsAPI(t *testing.T) {
	fx := newInstanceSettingsPGFixture(t)
	const path = "/api/v1/instance/settings/git-clone"

	// Instance-admin only.
	issStatus(t, fx.do(t, http.MethodGet, path, issUserBob, ""), http.StatusForbidden)
	issStatus(t, fx.do(t, http.MethodPut, path, issUserBob, `{"allowed_hosts":["evil.example.com"]}`), http.StatusForbidden)

	// Fail-closed initial value: empty allowlist (no host may receive the PAT).
	rec := fx.do(t, http.MethodGet, path, issUserAlice, "")
	issStatus(t, rec, http.StatusOK)
	hosts, ok := issDoc(t, rec)["allowed_hosts"].([]any)
	if !ok {
		t.Fatalf("initial allowed_hosts missing or not an array (body: %s)", rec.Body.String())
	}
	if len(hosts) != 0 {
		t.Errorf("initial allowed_hosts = %v, want empty (fail-closed until an admin authorizes a host)", hosts)
	}

	// Admin update: exact canonical hosts (host or host:port), echoed back.
	issStatus(t, fx.do(t, http.MethodPut, path, issUserAlice,
		`{"allowed_hosts":["git.example.com","gitlab.com:8443"]}`), http.StatusOK)
	rec = fx.do(t, http.MethodGet, path, issUserAlice, "")
	issStatus(t, rec, http.StatusOK)
	hosts, ok = issDoc(t, rec)["allowed_hosts"].([]any)
	if !ok || len(hosts) != 2 || hosts[0] != "git.example.com" || hosts[1] != "gitlab.com:8443" {
		t.Errorf("allowed_hosts after PUT = %v, want [git.example.com gitlab.com:8443]", hosts)
	}

	// Non-canonical / non-exact entries are rejected; the stored list is
	// untouched by a rejected update.
	for _, body := range []string{
		`{"allowed_hosts":["https://git.example.com"]}`, // scheme is not a host
		`{"allowed_hosts":["*.example.com"]}`,           // wildcard
		`{"allowed_hosts":["*.example.com:443"]}`,       // wildcard with port
		`{"allowed_hosts":["example.com/path"]}`,        // path suffix
		`{"allowed_hosts":["example.com/"]}`,            // trailing slash
		`{"allowed_hosts":[""]}`,                        // empty entry
		`{"allowed_hosts":["git.example.com:abc"]}`,     // non-numeric port
		`{"allowed_hosts":["git example.com"]}`,         // whitespace
		`{"allowed_hosts":"git.example.com"}`,           // not an array
		`{}`,                                            // missing field
	} {
		issStatus(t, fx.do(t, http.MethodPut, path, issUserAlice, body), http.StatusUnprocessableEntity)
	}
	rec = fx.do(t, http.MethodGet, path, issUserAlice, "")
	issStatus(t, rec, http.StatusOK)
	hosts, ok = issDoc(t, rec)["allowed_hosts"].([]any)
	if !ok || len(hosts) != 2 || hosts[0] != "git.example.com" || hosts[1] != "gitlab.com:8443" {
		t.Errorf("allowed_hosts after rejected PUTs = %v, want the last valid list", hosts)
	}
}

// ---------- session creation fields ----------

func TestCreateAgentSessionStorageFieldsAPI(t *testing.T) {
	fx := newInstanceSettingsPGFixture(t)
	issEnableSessionPersistence(t, fx)
	const path = "/api/v1/projects/" + issProject + "/agent-sessions"

	// Persistent session with an explicit size.
	rec := fx.do(t, http.MethodPost, path, issUserCarol, `{"persistent_storage":true,"storage_size":"5Gi"}`)
	issStatus(t, rec, http.StatusCreated)
	sess := issSessionObj(t, rec)
	if got := sess["persistent_storage"]; got != true {
		t.Errorf("created session persistent_storage = %v, want true", got)
	}
	if got := sess["storage_size"]; got != "5Gi" {
		t.Errorf("created session storage_size = %v, want %q", got, "5Gi")
	}

	// Absent fields keep the historical emptyDir semantics.
	rec = fx.do(t, http.MethodPost, path, issUserCarol, `{}`)
	issStatus(t, rec, http.StatusCreated)
	sess = issSessionObj(t, rec)
	if got := sess["persistent_storage"]; got != false {
		t.Errorf("default session persistent_storage = %v, want false", got)
	}
	if got, ok := sess["storage_size"]; !ok || got != nil {
		t.Errorf("default session storage_size = %v (present=%t), want null", got, ok)
	}

	// storage_size:null is equivalent to omitted for an ephemeral session.
	rec = fx.do(t, http.MethodPost, path, issUserCarol, `{"persistent_storage":false,"storage_size":null}`)
	issStatus(t, rec, http.StatusCreated)
	sess = issSessionObj(t, rec)
	if got := sess["persistent_storage"]; got != false {
		t.Errorf("explicit false session persistent_storage = %v, want false", got)
	}
	if got, ok := sess["storage_size"]; !ok || got != nil {
		t.Errorf("explicit null storage_size = %v (present=%t), want null", got, ok)
	}

	// A non-null size without persistent storage is an invalid request.
	for _, body := range []string{
		`{"persistent_storage":false,"storage_size":"5Gi"}`,
		`{"storage_size":"5Gi"}`,
	} {
		issStatus(t, fx.do(t, http.MethodPost, path, issUserCarol, body), http.StatusUnprocessableEntity)
	}

	// Quantities are normalized, not stored as raw strings.
	rec = fx.do(t, http.MethodPost, path, issUserCarol, `{"persistent_storage":true,"storage_size":"5120Mi"}`)
	issStatus(t, rec, http.StatusCreated)
	if got := issSessionObj(t, rec)["storage_size"]; got != "5Gi" {
		t.Errorf("storage_size after PUT 5120Mi = %v, want normalized %q", got, "5Gi")
	}

	// Malformed quantities and wrong types are rejected.
	for _, body := range []string{
		`{"persistent_storage":true,"storage_size":"banana"}`,
		`{"persistent_storage":"yes"}`,
		`{"persistent_storage":true,"storage_size":5}`,
	} {
		issStatus(t, fx.do(t, http.MethodPost, path, issUserCarol, body), http.StatusUnprocessableEntity)
	}

	// The fields round-trip through the session list.
	var sessionsList []map[string]any
	rec = fx.do(t, http.MethodGet, path, issUserCarol, "")
	issStatus(t, rec, http.StatusOK)
	doc := issDoc(t, rec)
	raw, _ := json.Marshal(doc["sessions"])
	if err := json.Unmarshal(raw, &sessionsList); err != nil || len(sessionsList) == 0 {
		t.Fatalf("list sessions: %v (body: %s)", err, rec.Body.String())
	}
	found := false
	for _, s := range sessionsList {
		if s["persistent_storage"] == true && s["storage_size"] == "5Gi" {
			found = true
		}
	}
	if !found {
		t.Errorf("listed sessions do not expose persistent_storage/storage_size: %v", sessionsList)
	}
}

func TestPatchAgentSessionCannotChangeStorageAPI(t *testing.T) {
	fx := newInstanceSettingsPGFixture(t)
	issEnableSessionPersistence(t, fx)
	const path = "/api/v1/projects/" + issProject + "/agent-sessions"

	rec := fx.do(t, http.MethodPost, path, issUserCarol, `{"persistent_storage":true,"storage_size":"5Gi"}`)
	issStatus(t, rec, http.StatusCreated)
	sessionID, _ := issSessionObj(t, rec)["id"].(string)
	if sessionID == "" {
		t.Fatal("created session has no id")
	}

	// A normal patch leaves the storage fields untouched.
	rec = fx.do(t, http.MethodPatch, path+"/"+sessionID, issUserCarol, `{"title":"renamed"}`)
	issStatus(t, rec, http.StatusOK)
	sess := issSessionObj(t, rec)
	if sess["title"] != "renamed" {
		t.Errorf("patched title = %v, want renamed", sess["title"])
	}
	if sess["persistent_storage"] != true || sess["storage_size"] != "5Gi" {
		t.Errorf("patch mutated storage fields: persistent_storage=%v storage_size=%v", sess["persistent_storage"], sess["storage_size"])
	}

	// The existing session PATCH must not modify storage_size: either the
	// field is unknown (422) or it is accepted and ignored — the stored size
	// must stay 5Gi either way.
	rec = fx.do(t, http.MethodPatch, path+"/"+sessionID, issUserCarol, `{"storage_size":"20Gi"}`)
	if rec.Code == http.StatusOK {
		sess = issSessionObj(t, rec)
		if sess["storage_size"] != "5Gi" {
			t.Errorf("session PATCH changed storage_size to %v, want it unchanged at %q", sess["storage_size"], "5Gi")
		}
	} else {
		issStatus(t, rec, http.StatusUnprocessableEntity)
	}
}

// ---------- persistent-session lease lifecycle over HTTP ----------

func TestPersistentSessionLeaseLifecycleAPI(t *testing.T) {
	fx := newInstanceSettingsPGFixture(t)
	issEnableSessionPersistence(t, fx)
	const path = "/api/v1/projects/" + issProject + "/agent-sessions"

	// Session A: persistent, 5Gi.
	rec := fx.do(t, http.MethodPost, path, issUserCarol, `{"persistent_storage":true,"storage_size":"5Gi"}`)
	issStatus(t, rec, http.StatusCreated)
	sessA, _ := issSessionObj(t, rec)["id"].(string)

	rec = fx.do(t, http.MethodPost, path+"/"+sessA+"/start", issUserCarol, "")
	issStatus(t, rec, http.StatusOK)
	req := fx.rec.lastRequest(t)
	if got := issRequireStringField(t, req, "UserID"); got != issUserCarol {
		t.Errorf("SessionRequest.UserID = %q, want %q", got, issUserCarol)
	}
	if got := issRequireStringField(t, req, "ProjectID"); got != issProject {
		t.Errorf("SessionRequest.ProjectID = %q, want %q", got, issProject)
	}
	if got := issRequireBoolField(t, req, "PersistentStorage"); !got {
		t.Errorf("SessionRequest.PersistentStorage = false, want true")
	}
	if got := issRequireStringField(t, req, "StorageSize"); got != "5Gi" {
		t.Errorf("SessionRequest.StorageSize = %q, want %q", got, "5Gi")
	}

	// The lease is held for the (user, project) pair.
	if n := issLeaseCount(t, fx.pool, issUserCarol, issProject); n != 1 {
		t.Fatalf("lease rows for (%s,%s) = %d after one persistent start, want 1", issUserCarol, issProject, n)
	}
	if got := issLeaseSessionID(t, fx.pool, issUserCarol, issProject); got != sessA {
		t.Errorf("lease session_id = %q, want %q", got, sessA)
	}

	// Session B for the SAME pair cannot start while A holds the lease: 409.
	rec = fx.do(t, http.MethodPost, path, issUserCarol, `{"persistent_storage":true,"storage_size":"5Gi"}`)
	issStatus(t, rec, http.StatusCreated)
	sessB, _ := issSessionObj(t, rec)["id"].(string)
	rec = fx.do(t, http.MethodPost, path+"/"+sessB+"/start", issUserCarol, "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("second persistent start for the same pair: status = %d, want 409 (body: %s)", rec.Code, rec.Body.String())
	}
	if got := issSessionStatus(t, fx.pool, sessB); got != "created" {
		t.Errorf("rejected session B status = %q, want it untouched (created)", got)
	}

	// Stop releases the lease; B can then take over the pair.
	rec = fx.do(t, http.MethodPost, path+"/"+sessA+"/stop", issUserCarol, "")
	issStatus(t, rec, http.StatusOK)
	if got := issSessionStatus(t, fx.pool, sessA); got != "stopped" {
		t.Errorf("session A status after stop = %q, want stopped", got)
	}
	if n := issLeaseCount(t, fx.pool, issUserCarol, issProject); n != 0 {
		t.Errorf("lease rows for (%s,%s) = %d after stop, want 0 (released)", issUserCarol, issProject, n)
	}
	issStatus(t, fx.do(t, http.MethodPost, path+"/"+sessB+"/start", issUserCarol, ""), http.StatusOK)
}

// TestPersistentStorageDisabledRejectsCreationStartAndReattachAPI pins the
// fail-closed admin toggle: while enabled=false, persistent creation and
// persistent start/reattach are 409 before the runner (and therefore before
// any PVC or pod access).
func TestPersistentStorageDisabledRejectsCreationStartAndReattachAPI(t *testing.T) {
	fx := newInstanceSettingsPGFixture(t)
	const path = "/api/v1/projects/" + issProject + "/agent-sessions"

	before := issAgentSessionCount(t, fx.pool, issUserCarol, issProject)
	rec := fx.do(t, http.MethodPost, path, issUserCarol, `{"persistent_storage":true,"storage_size":"5Gi"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("persistent creation while disabled: status = %d, want 409 (body: %s)", rec.Code, rec.Body.String())
	}
	if after := issAgentSessionCount(t, fx.pool, issUserCarol, issProject); after != before {
		t.Errorf("rejected persistent creation changed session rows from %d to %d", before, after)
	}

	// Stage a retained PVC and a second session for the same pair: starting
	// it is a reattach attempt and must be refused before runner/PVC access.
	fx.rec.setPVCSize(issUserCarol, issProject, "30Gi")
	issSeedSession(t, fx.pool, "ses-retained", issUserCarol, issProject, true, issPtr("30Gi"))
	issMarkSessionStopped(t, fx.pool, "ses-retained")
	issSeedSession(t, fx.pool, "ses-reattach", issUserCarol, issProject, true, issPtr("20Gi"))

	rec = fx.do(t, http.MethodPost, path+"/ses-reattach/start", issUserCarol, "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("persistent reattach while disabled: status = %d, want 409 (body: %s)", rec.Code, rec.Body.String())
	}
	if n := fx.rec.startCount(); n != 0 {
		t.Errorf("session runner received %d StartSession calls while persistence is disabled, want 0", n)
	}
	if size, ok := fx.rec.pvcSize(issUserCarol, issProject); !ok || size != "30Gi" {
		t.Errorf("retained PVC size = %q (present=%t), want unchanged %q", size, ok, "30Gi")
	}
	if got := issSessionStatus(t, fx.pool, "ses-reattach"); got != "created" {
		t.Errorf("rejected reattach session status = %q, want unchanged %q", got, "created")
	}
}

// TestPersistentSessionOmittedSizeUsesAdminMinimumAPI pins that a new PVC
// without storage_size receives the admin minimum (not the historical fixed
// default), and that the resolved size is the one handed to the runner.
func TestPersistentSessionOmittedSizeUsesAdminMinimumAPI(t *testing.T) {
	fx := newInstanceSettingsPGFixture(t)
	issEnableSessionPersistenceBetween(t, fx, "2Gi", "20Gi")
	const path = "/api/v1/projects/" + issProject + "/agent-sessions"

	rec := fx.do(t, http.MethodPost, path, issUserCarol, `{"persistent_storage":true}`)
	issStatus(t, rec, http.StatusCreated)
	sessionID, _ := issSessionObj(t, rec)["id"].(string)
	if sessionID == "" {
		t.Fatal("created persistent session has no id")
	}

	issStatus(t, fx.do(t, http.MethodPost, path+"/"+sessionID+"/start", issUserCarol, ""), http.StatusOK)
	req := fx.rec.lastRequest(t)
	if got := issRequireBoolField(t, req, "PersistentStorage"); !got {
		t.Errorf("SessionRequest.PersistentStorage = false, want true")
	}
	if got := issRequireStringField(t, req, "StorageSize"); got != "2Gi" {
		t.Errorf("SessionRequest.StorageSize for omitted new-PVC size = %q, want admin minimum %q", got, "2Gi")
	}
	if size, ok := fx.rec.pvcSize(issUserCarol, issProject); !ok || size != "2Gi" {
		t.Errorf("new PVC size = %q (present=%t), want %q", size, ok, "2Gi")
	}
}

// TestPersistentSessionExplicitSizeOutsideAdminRangeAPI pins explicit sizes
// below the admin minimum or above the admin maximum as 409 before any
// runner/PVC access.
func TestPersistentSessionExplicitSizeOutsideAdminRangeAPI(t *testing.T) {
	tests := []struct {
		name string
		size string
	}{
		{name: "below_admin_minimum", size: "1Gi"},
		{name: "above_admin_maximum", size: "21Gi"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fx := newInstanceSettingsPGFixture(t)
			issEnableSessionPersistenceBetween(t, fx, "2Gi", "20Gi")
			const path = "/api/v1/projects/" + issProject + "/agent-sessions"

			before := issAgentSessionCount(t, fx.pool, issUserCarol, issProject)
			createRec := fx.do(t, http.MethodPost, path, issUserCarol,
				fmt.Sprintf(`{"persistent_storage":true,"storage_size":%q}`, tt.size))
			if createRec.Code != http.StatusConflict {
				t.Errorf("create with storage_size %s outside [2Gi,20Gi]: status = %d, want 409 (body: %s)", tt.size, createRec.Code, createRec.Body.String())
			}
			if after := issAgentSessionCount(t, fx.pool, issUserCarol, issProject); after != before {
				t.Errorf("out-of-range creation changed session rows from %d to %d", before, after)
			}

			issSeedSession(t, fx.pool, "ses-outside-range", issUserCarol, issProject, true, issPtr(tt.size))
			rec := fx.do(t, http.MethodPost, path+"/ses-outside-range/start", issUserCarol, "")
			if rec.Code != http.StatusConflict {
				t.Fatalf("start with storage_size %s outside [2Gi,20Gi]: status = %d, want 409 (body: %s)", tt.size, rec.Code, rec.Body.String())
			}
			if n := fx.rec.startCount(); n != 0 {
				t.Errorf("session runner received %d StartSession calls for out-of-range size, want 0", n)
			}
			if _, ok := fx.rec.pvcSize(issUserCarol, issProject); ok {
				t.Error("out-of-range size reached the PVC boundary; runner should not have been called")
			}
			if got := issSessionStatus(t, fx.pool, "ses-outside-range"); got != "created" {
				t.Errorf("out-of-range session status = %q, want unchanged %q", got, "created")
			}
		})
	}
}

// TestPersistentSessionMalformedSizeRejectedAPI pins malformed quantities as
// 422 both at creation and (for a staged row) at start, before runner/PVC
// access.
func TestPersistentSessionMalformedSizeRejectedAPI(t *testing.T) {
	fx := newInstanceSettingsPGFixture(t)
	issEnableSessionPersistence(t, fx)
	const path = "/api/v1/projects/" + issProject + "/agent-sessions"

	before := issAgentSessionCount(t, fx.pool, issUserCarol, issProject)
	for _, size := range []string{"banana", "0", "-1Gi"} {
		rec := fx.do(t, http.MethodPost, path, issUserCarol,
			fmt.Sprintf(`{"persistent_storage":true,"storage_size":%q}`, size))
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("create with malformed storage_size %q: status = %d, want 422 (body: %s)", size, rec.Code, rec.Body.String())
		}
	}
	if after := issAgentSessionCount(t, fx.pool, issUserCarol, issProject); after != before {
		t.Errorf("malformed creation changed session rows from %d to %d", before, after)
	}

	issSeedSession(t, fx.pool, "ses-malformed", issUserCarol, issProject, true, issPtr("banana"))
	rec := fx.do(t, http.MethodPost, path+"/ses-malformed/start", issUserCarol, "")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("start with malformed staged storage_size: status = %d, want 422 (body: %s)", rec.Code, rec.Body.String())
	}
	if n := fx.rec.startCount(); n != 0 {
		t.Errorf("session runner received %d StartSession calls for malformed size, want 0", n)
	}
	if got := issSessionStatus(t, fx.pool, "ses-malformed"); got != "created" {
		t.Errorf("malformed-size session status = %q, want unchanged %q", got, "created")
	}
}

// TestPersistentSessionShrinkAgainstExistingPVCRejectedAPI pins that a
// request smaller than the retained PVC is 409 and reports the existing size.
// The fake runner simulates the retained PVC; the session row is staged too
// so either enforcement boundary can satisfy the public contract.
func TestPersistentSessionShrinkAgainstExistingPVCRejectedAPI(t *testing.T) {
	fx := newInstanceSettingsPGFixture(t)
	issEnableSessionPersistence(t, fx)
	const path = "/api/v1/projects/" + issProject + "/agent-sessions"

	fx.rec.setPVCSize(issUserCarol, issProject, "30Gi")
	issSeedSession(t, fx.pool, "ses-retained-30gi", issUserCarol, issProject, true, issPtr("30Gi"))
	issMarkSessionStopped(t, fx.pool, "ses-retained-30gi")
	issSeedSession(t, fx.pool, "ses-shrink-20gi", issUserCarol, issProject, true, issPtr("20Gi"))

	rec := fx.do(t, http.MethodPost, path+"/ses-shrink-20gi/start", issUserCarol, "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("shrink from retained 30Gi to 20Gi: status = %d, want 409 (body: %s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "30Gi") {
		t.Errorf("shrink conflict body = %s, want it to report existing size %q", rec.Body.String(), "30Gi")
	}
	if size, ok := fx.rec.pvcSize(issUserCarol, issProject); !ok || size != "30Gi" {
		t.Errorf("retained PVC size after rejected shrink = %q (present=%t), want unchanged %q", size, ok, "30Gi")
	}
}

// TestDisablePersistentStoragePreservesDataAndBlocksStartsAPI pins that
// disabling is a settings change only: existing PVC and session data survive,
// but persistent starts are 409 before runner/PVC access.
func TestDisablePersistentStoragePreservesDataAndBlocksStartsAPI(t *testing.T) {
	fx := newInstanceSettingsPGFixture(t)
	issEnableSessionPersistence(t, fx)
	const path = "/api/v1/projects/" + issProject + "/agent-sessions"

	rec := fx.do(t, http.MethodPost, path, issUserCarol, `{"persistent_storage":true,"storage_size":"30Gi"}`)
	issStatus(t, rec, http.StatusCreated)
	sessionID, _ := issSessionObj(t, rec)["id"].(string)
	issStatus(t, fx.do(t, http.MethodPost, path+"/"+sessionID+"/start", issUserCarol, ""), http.StatusOK)
	startsAfterFirstStart := fx.rec.startCount()
	issStatus(t, fx.do(t, http.MethodPost, path+"/"+sessionID+"/stop", issUserCarol, ""), http.StatusOK)

	rec = fx.do(t, http.MethodPut, issSessionStorageSettingsPath, issUserAlice, `{"enabled":false}`)
	issAssertSessionStorageSettings(t, rec, false, nil, nil)

	// Existing session data and retained PVC survive the settings change.
	rec = fx.do(t, http.MethodGet, path+"/"+sessionID, issUserCarol, "")
	issStatus(t, rec, http.StatusOK)
	sess := issSessionObj(t, rec)
	if sess["persistent_storage"] != true {
		t.Errorf("disabled persistent session persistent_storage = %v, want true", sess["persistent_storage"])
	}
	if sess["storage_size"] != "30Gi" {
		t.Errorf("disabled persistent session storage_size = %v, want preserved %q", sess["storage_size"], "30Gi")
	}
	if size := issSessionStorageAtRest(t, fx.pool, sessionID); size == nil || *size != "30Gi" {
		t.Errorf("disabled persistent session storage_size at rest = %v, want preserved %q", size, "30Gi")
	}
	if size, ok := fx.rec.pvcSize(issUserCarol, issProject); !ok || size != "30Gi" {
		t.Errorf("retained PVC size after disabling = %q (present=%t), want preserved %q", size, ok, "30Gi")
	}

	// A persistent start is now refused before the runner; the retained PVC
	// and session data are untouched.
	rec = fx.do(t, http.MethodPost, path+"/"+sessionID+"/start", issUserCarol, "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("persistent start after disabling: status = %d, want 409 (body: %s)", rec.Code, rec.Body.String())
	}
	if n := fx.rec.startCount(); n != startsAfterFirstStart {
		t.Errorf("session runner start count after disabled start = %d, want unchanged %d", n, startsAfterFirstStart)
	}
	if size, ok := fx.rec.pvcSize(issUserCarol, issProject); !ok || size != "30Gi" {
		t.Errorf("retained PVC size after disabled start = %q (present=%t), want unchanged %q", size, ok, "30Gi")
	}
	if got := issSessionStatus(t, fx.pool, sessionID); got != "stopped" {
		t.Errorf("session status after disabled start = %q, want unchanged %q", got, "stopped")
	}
}

func issPtr(s string) *string { return &s }

// ---------- repo links: all repos, personal PAT only, HTTPS allowlist ----------

func TestStartWithLinksSendsAllReposAndPersonalPATAPI(t *testing.T) {
	fx := newInstanceSettingsPGFixture(t)
	const path = "/api/v1/projects/" + issProject + "/agent-sessions"

	const (
		personalPAT = "iss-personal-git-sentinel"
		wsToken1    = "iss-ws-repo-token-sentinel"
		wsToken2    = "iss-ws-repo2-token-sentinel"
		overrideTok = "iss-override-token-sentinel"
	)
	issStorePersonalGitPAT(t, fx, issUserCarol, personalPAT)

	repoGitea := issLinkRepo(t, fx, "gitea", "https://git.example.com", "acme", "api", wsToken1, issPtr(overrideTok))
	repoGitHub := issLinkRepo(t, fx, "github", "https://github.com", "acme", "web", wsToken2, nil)

	// Admin authorizes both clone hosts.
	issStatus(t, fx.do(t, http.MethodPut, "/api/v1/instance/settings/git-clone", issUserAlice,
		`{"allowed_hosts":["git.example.com","github.com"]}`), http.StatusOK)

	rec := fx.do(t, http.MethodPost, path, issUserCarol, `{}`)
	issStatus(t, rec, http.StatusCreated)
	sessionID, _ := issSessionObj(t, rec)["id"].(string)
	issStatus(t, fx.do(t, http.MethodPost, path+"/"+sessionID+"/start", issUserCarol, ""), http.StatusOK)

	req := fx.rec.lastRequest(t)
	if got := issRequireStringField(t, req, "GitToken"); got != personalPAT {
		t.Errorf("SessionRequest.GitToken = %q, want the personal PAT %q (sole clone credential)", got, personalPAT)
	}
	// Every link is sent, in the stable provider/owner/name order, with the
	// normalized relative <provider>/<owner>/<repo> path — no "first repo",
	// no fallback. The entrypoint derives /workspace/<path> at clone time.
	repos := issReposOf(t, req)
	if len(repos) != 2 {
		t.Fatalf("SessionRequest.Repos has %d entries, want 2 (all project links): %v", len(repos), repos)
	}
	want := []map[string]string{
		{"ID": repoGitea, "Provider": "gitea", "BaseURL": "https://git.example.com", "Owner": "acme", "Name": "api", "Path": "gitea/acme/api"},
		{"ID": repoGitHub, "Provider": "github", "BaseURL": "https://github.com", "Owner": "acme", "Name": "web", "Path": "github/acme/web"},
	}
	for i := range want {
		for _, key := range []string{"ID", "Provider", "BaseURL", "Owner", "Name", "Path"} {
			if repos[i][key] != want[i][key] {
				t.Errorf("repos[%d][%s] = %q, want %q", i, key, repos[i][key], want[i][key])
			}
		}
	}
	// Workspace and project override tokens must never ride the request.
	issAssertNoStringField(t, reflect.ValueOf(req), wsToken1, wsToken2, overrideTok)
}

func TestStartWithLinksFailsClosedWithoutAllowlistAPI(t *testing.T) {
	fx := newInstanceSettingsPGFixture(t)
	const path = "/api/v1/projects/" + issProject + "/agent-sessions"

	issStorePersonalGitPAT(t, fx, issUserCarol, "iss-personal-git-sentinel")
	issLinkRepo(t, fx, "gitea", "https://git.example.com", "acme", "api", "iss-ws-token", nil)
	issLinkRepo(t, fx, "github", "https://github.com", "acme", "web", "iss-ws-token-2", nil)

	rec := fx.do(t, http.MethodPost, path, issUserCarol, `{}`)
	issStatus(t, rec, http.StatusCreated)
	sessionID, _ := issSessionObj(t, rec)["id"].(string)

	// Empty allowlist (fail-closed): no clone may start, no pod may be created.
	rec = fx.do(t, http.MethodPost, path+"/"+sessionID+"/start", issUserCarol, "")
	if rec.Code == http.StatusOK {
		t.Fatalf("start with repo links succeeded with an EMPTY host allowlist, want fail-closed refusal (status 200, body: %s)", rec.Body.String())
	}
	if n := fx.rec.startCount(); n != 0 {
		t.Errorf("session runner received %d StartSession calls without an allowlist, want 0", n)
	}
	if got := issSessionStatus(t, fx.pool, sessionID); got != "error" {
		t.Errorf("fail-closed session status = %q, want error", got)
	}

	// A partial allowlist still fails closed: the github link is not covered.
	issStatus(t, fx.do(t, http.MethodPut, "/api/v1/instance/settings/git-clone", issUserAlice,
		`{"allowed_hosts":["git.example.com"]}`), http.StatusOK)
	rec = fx.do(t, http.MethodPost, path+"/"+sessionID+"/start", issUserCarol, "")
	if rec.Code == http.StatusOK {
		t.Fatalf("start with repo links succeeded when only SOME hosts are allowed, want fail-closed refusal")
	}
	if n := fx.rec.startCount(); n != 0 {
		t.Errorf("session runner received %d StartSession calls with a partial allowlist, want 0", n)
	}

	// The full allowlist unblocks the start.
	issStatus(t, fx.do(t, http.MethodPut, "/api/v1/instance/settings/git-clone", issUserAlice,
		`{"allowed_hosts":["git.example.com","github.com"]}`), http.StatusOK)
	issStatus(t, fx.do(t, http.MethodPost, path+"/"+sessionID+"/start", issUserCarol, ""), http.StatusOK)
}

func TestStartWithLinksRejectsHTTPRepoAPI(t *testing.T) {
	fx := newInstanceSettingsPGFixture(t)
	const path = "/api/v1/projects/" + issProject + "/agent-sessions"

	issStorePersonalGitPAT(t, fx, issUserCarol, "iss-personal-git-sentinel")
	// Legacy HTTP repos stay creatable (other paths may use them), but the
	// PAT clone path must refuse them even when the host is allowlisted.
	issLinkRepo(t, fx, "gitea", "http://git.internal.example.com", "acme", "internal", "iss-ws-token", nil)
	issStatus(t, fx.do(t, http.MethodPut, "/api/v1/instance/settings/git-clone", issUserAlice,
		`{"allowed_hosts":["git.internal.example.com"]}`), http.StatusOK)

	rec := fx.do(t, http.MethodPost, path, issUserCarol, `{}`)
	issStatus(t, rec, http.StatusCreated)
	sessionID, _ := issSessionObj(t, rec)["id"].(string)

	rec = fx.do(t, http.MethodPost, path+"/"+sessionID+"/start", issUserCarol, "")
	if rec.Code == http.StatusOK {
		t.Fatalf("start cloned an HTTP repo with the personal PAT despite the HTTPS-only contract (status 200)")
	}
	if n := fx.rec.startCount(); n != 0 {
		t.Errorf("session runner received %d StartSession calls for an HTTP repo, want 0", n)
	}
}

func TestStartWithLinksRequiresPersonalPATAPI(t *testing.T) {
	fx := newInstanceSettingsPGFixture(t)
	const path = "/api/v1/projects/" + issProject + "/agent-sessions"

	issLinkRepo(t, fx, "gitea", "https://git.example.com", "acme", "api", "iss-ws-token", nil)
	issStatus(t, fx.do(t, http.MethodPut, "/api/v1/instance/settings/git-clone", issUserAlice,
		`{"allowed_hosts":["git.example.com"]}`), http.StatusOK)

	// Carol has NO personal git credential: a project with links must fail
	// before the pod, never fall back to the workspace/project token.
	rec := fx.do(t, http.MethodPost, path, issUserCarol, `{}`)
	issStatus(t, rec, http.StatusCreated)
	sessionID, _ := issSessionObj(t, rec)["id"].(string)

	rec = fx.do(t, http.MethodPost, path+"/"+sessionID+"/start", issUserCarol, "")
	if rec.Code == http.StatusOK {
		t.Fatalf("start with repo links succeeded WITHOUT a personal git PAT, want refusal before pod creation")
	}
	if n := fx.rec.startCount(); n != 0 {
		t.Errorf("session runner received %d StartSession calls without a personal PAT, want 0", n)
	}
	if got := issSessionStatus(t, fx.pool, sessionID); got != "error" {
		t.Errorf("missing-PAT session status = %q, want error", got)
	}

	// Storing the personal PAT unblocks the start.
	issStorePersonalGitPAT(t, fx, issUserCarol, "iss-personal-git-sentinel")
	issStatus(t, fx.do(t, http.MethodPost, path+"/"+sessionID+"/start", issUserCarol, ""), http.StatusOK)
	req := fx.rec.lastRequest(t)
	if got := issRequireStringField(t, req, "GitToken"); got != "iss-personal-git-sentinel" {
		t.Errorf("SessionRequest.GitToken = %q, want the personal PAT", got)
	}
}

func TestStartWithGitLabSubgroupRepoPathAPI(t *testing.T) {
	fx := newInstanceSettingsPGFixture(t)
	const path = "/api/v1/projects/" + issProject + "/agent-sessions"

	issStorePersonalGitPAT(t, fx, issUserCarol, "iss-personal-git-sentinel")
	repoID := issLinkRepo(t, fx, "gitlab", "https://gitlab.example.com", "group/subgroup", "sub-api", "iss-ws-token", nil)
	issStatus(t, fx.do(t, http.MethodPut, "/api/v1/instance/settings/git-clone", issUserAlice,
		`{"allowed_hosts":["gitlab.example.com"]}`), http.StatusOK)

	rec := fx.do(t, http.MethodPost, path, issUserCarol, `{}`)
	issStatus(t, rec, http.StatusCreated)
	sessionID, _ := issSessionObj(t, rec)["id"].(string)
	issStatus(t, fx.do(t, http.MethodPost, path+"/"+sessionID+"/start", issUserCarol, ""), http.StatusOK)

	repos := issReposOf(t, fx.rec.lastRequest(t))
	if len(repos) != 1 {
		t.Fatalf("SessionRequest.Repos has %d entries, want 1", len(repos))
	}
	want := map[string]string{
		"ID": repoID, "Provider": "gitlab", "BaseURL": "https://gitlab.example.com",
		"Owner": "group/subgroup", "Name": "sub-api",
		"Path": "gitlab/group/subgroup/sub-api",
	}
	for key, wantVal := range want {
		if repos[0][key] != wantVal {
			t.Errorf("repos[0][%s] = %q, want %q", key, repos[0][key], wantVal)
		}
	}
}
