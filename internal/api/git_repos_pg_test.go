// Postgres-backed HTTP tests for the Git credentials slice
// (workspace repo registry -> project links -> encrypted overrides).
//
// These tests are OPT-IN: they skip unless PACWAI_TEST_DB_URL is set to a DSN
// for a disposable test database, e.g.
//
//	PACWAI_TEST_DB_URL='postgres://pacwai:pacwai@127.0.0.1:55432/pacwai_m3_test?sslmode=disable' \
//	    go test ./internal/api/ -run 'TestGitRepo' -p=1 -v
//
// Fixture design mirrors providers_models_pg_test.go: every test gets its own
// freshly migrated, uniquely named schema (search_path = <schema>, public)
// inside the DSN's database, seeded with real user/workspace/team/project/
// membership/repo rows and dropped with CASCADE on cleanup. The application
// database is never touched. The citext extension required by migration 0001
// must exist in the target database.
//
// Every request goes through the production chi router (Handler.Routes())
// with real session-JWT authentication, real org/domain services and the
// production middleware chain — no handler is stubbed.
//
// Contract pinned here (plan: "Git credentials workspace -> projets"):
//
//   - Workspace registry (GET/POST /workspaces/{ref}/repos,
//     GET/PATCH/DELETE /repos/{id}) is workspace-admin-only: ws admins
//     succeed, ws members get 403, a foreign ws admin gets 404 (existence is
//     not revealed). Registry metadata exposes token_set, token_access and
//     stage_permissions; never the token or the encrypted blob.
//   - PATCH /repos/{id} accepts base_url / token / token_access /
//     stage_permissions. stage_permissions absent = unchanged, null =
//     invalid (422), present map = full replacement of the five-stage
//     matrix; read_write on ideate/plan/review is rejected; a rotated token
//     is shown exactly once.
//   - Project links (GET/POST /projects/{id}/repos,
//     GET /projects/{id}/repos/options, DELETE /projects/{id}/repos/{repoId},
//     PUT/DELETE /projects/{id}/repos/{repoId}/token): reading links needs a
//     visible project (a plain ws member of a workspace-visible project can
//     read); every mutation and the options listing need project maintainer
//     or ws admin. Link entries expose source ("workspace"|"project"),
//     token_set and override_token_set flags — never secrets.
//   - Canonical mutation envelopes: POST link -> 201 {"project_repo": row};
//     PUT override -> 200 {"project_repo": row, "token": plaintext shown
//     once}; DELETE override -> 200 {"project_repo": row}; DELETE link ->
//     200 {"ok": true}. Link rows key the repo by "id" and name the
//     credential origin "source" (never credential_source/repo_id); listing
//     and options both use the {"repos": [...]} envelope.
//   - Override tokens (PUT .../token) are shown once, like the PAT pattern;
//     DELETE .../token returns the link to workspace inheritance.
//   - Cross-workspace: a repo of another workspace can never be linked,
//     listed or administered from this workspace; a foreign ws admin gets
//     404 everywhere on this workspace's resources.
//   - DeleteRepo refuses a repo that is still linked to a project (409);
//     after an explicit unlink it succeeds.
//   - The legacy project repo_url/repo_provider PATCH is refused (409) while
//     links exist and keeps working (200) when the project has no links.
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Qatr-io/pacwai/internal/auth"
	"github.com/Qatr-io/pacwai/internal/config"
	"github.com/Qatr-io/pacwai/internal/domain"
	"github.com/Qatr-io/pacwai/internal/migrate"
	"github.com/Qatr-io/pacwai/internal/org"
)

// gitReposPGTestSecret is a fake instance secret: it signs the test session
// JWTs and derives the AES key for the domain service (>= 32 chars, as
// crypto.KeyFromSecret requires).
const gitReposPGTestSecret = "pacwai-api-git-repos-pg-test-secret-key-0123456789"

// Fixture actors (seeded per test schema by seedGitReposPGFixtures):
//
//   - usr-alpha-admin:  ws-alpha admin (workspace admin, no project role);
//   - usr-alpha-maint:  ws-alpha member AND maintainer of prj-one and prj-two;
//   - usr-alpha-member: ws-alpha member with no project role — prj-one and
//     prj-two are workspace-visible, so this actor can READ project data but
//     must never mutate it;
//   - usr-beta-admin:   admin of the unrelated ws-beta workspace — every
//     request against ws-alpha resources must 404 (cross-tenant isolation).
const (
	gitReposUserWSAdmin = "usr-alpha-admin"
	gitReposUserMaint   = "usr-alpha-maint"
	gitReposUserMember  = "usr-alpha-member"
	gitReposUserForeign = "usr-beta-admin"
)

// gitReposPGFixture is a fully wired API stack on an isolated, migrated
// Postgres schema: real org/domain services, real session-JWT authentication,
// and the production chi router from Handler.Routes().
type gitReposPGFixture struct {
	pool   *pgxpool.Pool
	router http.Handler
	tokens map[string]string // user ID -> login session JWT
}

// newGitReposPGFixture builds the fixture; it skips the test when
// PACWAI_TEST_DB_URL is unset.
func newGitReposPGFixture(t *testing.T) *gitReposPGFixture {
	t.Helper()
	dsn := os.Getenv("PACWAI_TEST_DB_URL")
	if dsn == "" {
		t.Skip("PACWAI_TEST_DB_URL not set; skipping Postgres-backed git credentials HTTP tests")
	}
	ctx := context.Background()

	schema := fmt.Sprintf("apigit_%d_%d", os.Getpid(), time.Now().UnixNano())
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
	seedGitReposPGFixtures(ctx, t, pool)

	// Wire the stack exactly like cmd/pacwai/main.go, so the test exercises
	// the production middleware chain (session auth -> loadActor -> routes).
	orgSvc := org.New(pool)
	dom, err := domain.New(pool, gitReposPGTestSecret)
	if err != nil {
		t.Fatalf("build domain service: %v", err)
	}
	sessions := auth.NewSessions(gitReposPGTestSecret, time.Hour)
	authenticator := auth.NewAuthenticator(sessions, orgSvc.LookupPAT)
	handler := New(pool, orgSvc, dom, authenticator, sessions, &config.Config{SecretKey: gitReposPGTestSecret})

	fx := &gitReposPGFixture{pool: pool, router: handler.Routes(), tokens: map[string]string{}}
	for _, user := range []string{gitReposUserWSAdmin, gitReposUserMaint, gitReposUserMember, gitReposUserForeign} {
		tok, _, err := sessions.Issue(user)
		if err != nil {
			t.Fatalf("issue session for %s: %v", user, err)
		}
		fx.tokens[user] = tok
	}
	return fx
}

// seedGitReposPGFixtures seeds two workspaces, three projects and three repo
// registry rows. The repo INSERT deliberately omits the slice's new columns
// (token_access, stage_permissions): migration 0016 defaults them, so the
// fixture works with and without the slice migration and every test starts
// from the declared defaults (token_access "read", stage_permissions {}).
func seedGitReposPGFixtures(ctx context.Context, t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	const stmts = `
	INSERT INTO users (id, email, password_hash, display_name, org_role) VALUES
		('usr-alpha-admin',  'admin@git-repos.test',  'not-a-real-hash', 'Dane',  'member'),
		('usr-alpha-maint',  'maint@git-repos.test',  'not-a-real-hash', 'Cara',  'member'),
		('usr-alpha-member', 'member@git-repos.test', 'not-a-real-hash', 'Boris', 'member'),
		('usr-beta-admin',   'beta@git-repos.test',   'not-a-real-hash', 'Esme',  'member');
	INSERT INTO workspace (id, slug, name) VALUES
		('ws-alpha', 'ws-alpha', 'Alpha'),
		('ws-beta',  'ws-beta',  'Beta');
	INSERT INTO workspace_member (workspace_id, user_id, role) VALUES
		('ws-alpha', 'usr-alpha-admin',  'admin'),
		('ws-alpha', 'usr-alpha-maint',  'member'),
		('ws-alpha', 'usr-alpha-member', 'member'),
		('ws-beta',  'usr-beta-admin',   'admin');
	INSERT INTO team (id, workspace_id, slug, name) VALUES
		('team-alpha', 'ws-alpha', 'team-alpha', 'Alpha Team'),
		('team-beta',  'ws-beta',  'team-beta',  'Beta Team');
	INSERT INTO project (id, workspace_id, team_id, name, slug, visibility, created_by) VALUES
		('prj-one',  'ws-alpha', 'team-alpha', 'One',  'prj-one',  'workspace', 'usr-alpha-admin'),
		('prj-two',  'ws-alpha', 'team-alpha', 'Two',  'prj-two',  'workspace', 'usr-alpha-admin'),
		('prj-beta', 'ws-beta',  'team-beta',  'Beta', 'prj-beta', 'workspace', 'usr-beta-admin');
	INSERT INTO project_member (project_id, user_id, role) VALUES
		('prj-one', 'usr-alpha-maint', 'maintainer'),
		('prj-two', 'usr-alpha-maint', 'maintainer');
	-- Seeded credentials are fake opaque blobs: the API slice never decrypts
	-- them, it only reports token_set / never leaks the bytes.
	INSERT INTO repo (id, workspace_id, provider, base_url, owner, name, secrets_encrypted, created_by) VALUES
		('rpo-alpha-1', 'ws-alpha', 'gitea',  'https://git.alpha.example.com', 'acme', 'atlas', decode('0a1b2c3d0a1b2c3d', 'hex'), 'usr-alpha-admin'),
		('rpo-alpha-2', 'ws-alpha', 'github', 'https://github.com',            'acme', 'bravo', decode('4e5f6a7b4e5f6a7b', 'hex'), 'usr-alpha-admin'),
		('rpo-beta-1',  'ws-beta',  'gitea',  'https://git.beta.example.com',  'beta', 'cold',  decode('1c2d3e4f1c2d3e4f', 'hex'), 'usr-beta-admin');
	`
	if _, err := pool.Exec(ctx, stmts); err != nil {
		t.Fatalf("seed git-repos test fixtures: %v", err)
	}
}

// do issues a request against the production router as the given user,
// authenticated with that user's real login session JWT. An empty body
// sends no body.
func (fx *gitReposPGFixture) do(t *testing.T, method, path, user, body string) *httptest.ResponseRecorder {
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

// ---------- response assertions ----------

func gitReposStatus(t *testing.T, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, want, rec.Body.String())
	}
}

// gitReposError asserts the wire contract of a rejected request: status plus
// the error code of the {"error":{"code":...}} envelope.
func gitReposError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, status, rec.Body.String())
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("status %d but no JSON error envelope (raw: %s)", status, rec.Body.String())
	}
	if body.Error.Code != code {
		t.Errorf("error code = %q, want %q", body.Error.Code, code)
	}
}

func gitReposDoc(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode JSON body: %v (raw: %s)", err, rec.Body.String())
	}
	return doc
}

// gitReposRepoObj decodes the {"repo": {...}} envelope used by the registry
// single-repo endpoints.
func gitReposRepoObj(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	doc := gitReposDoc(t, rec)
	repo, ok := doc["repo"].(map[string]any)
	if !ok {
		t.Fatalf("response has no \"repo\" object (raw: %s)", rec.Body.String())
	}
	return repo
}

// gitReposProjectObj decodes the {"project": {...}} envelope of
// GET /projects/{id}.
func gitReposProjectObj(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	doc := gitReposDoc(t, rec)
	p, ok := doc["project"].(map[string]any)
	if !ok {
		t.Fatalf("response has no \"project\" object (raw: %s)", rec.Body.String())
	}
	return p
}

// gitReposProjectRepoObj decodes the {"project_repo": {...}} envelope used by
// the project-link mutation endpoints (POST link, PUT/DELETE override token).
func gitReposProjectRepoObj(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	doc := gitReposDoc(t, rec)
	pr, ok := doc["project_repo"].(map[string]any)
	if !ok {
		t.Fatalf("response has no \"project_repo\" object (raw: %s)", rec.Body.String())
	}
	return pr
}

// gitReposAssertOK asserts the canonical delete envelope {"ok": true}.
func gitReposAssertOK(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	gitReposStatus(t, rec, http.StatusOK)
	doc := gitReposDoc(t, rec)
	if v, _ := doc["ok"].(bool); !v {
		t.Errorf("ok = %#v, want true (raw: %s)", doc["ok"], rec.Body.String())
	}
}

// gitReposAssertLinkCreated asserts the canonical POST /projects/{id}/repos
// envelope: 201 {"project_repo": row}. The row keys the repo by "id" and
// reports inheritance via "source"; a fresh link carries no token material.
func gitReposAssertLinkCreated(t *testing.T, rec *httptest.ResponseRecorder, repoID string) {
	t.Helper()
	gitReposStatus(t, rec, http.StatusCreated)
	gitReposAssertNoSecrets(t, rec)
	pr := gitReposProjectRepoObj(t, rec)
	if got := gitReposStr(t, pr, "id"); got != repoID {
		t.Errorf("project_repo.id = %q, want %q", got, repoID)
	}
	if got := gitReposStr(t, pr, "source"); got != "workspace" {
		t.Errorf("project_repo.source = %q, want %q (inheritance)", got, "workspace")
	}
	if gitReposBool(t, pr, "override_token_set") {
		t.Error("project_repo.override_token_set = true on a fresh link, want false")
	}
}

// gitReposList decodes a {"repos": [...]} envelope into generic objects.
// A JSON null (empty list) yields an empty slice.
func gitReposList(t *testing.T, rec *httptest.ResponseRecorder) []map[string]any {
	t.Helper()
	doc := gitReposDoc(t, rec)
	raw, ok := doc["repos"]
	if !ok {
		t.Fatalf("response has no \"repos\" envelope (raw: %s)", rec.Body.String())
	}
	if raw == nil {
		return nil
	}
	arr, ok := raw.([]any)
	if !ok {
		t.Fatalf("\"repos\" = %#v, want an array", raw)
	}
	out := make([]map[string]any, 0, len(arr))
	for i, el := range arr {
		m, ok := el.(map[string]any)
		if !ok {
			t.Fatalf("repos[%d] = %#v, want an object", i, el)
		}
		out = append(out, m)
	}
	return out
}

func gitReposFind(t *testing.T, entries []map[string]any, id string) map[string]any {
	t.Helper()
	for _, e := range entries {
		if v, _ := e["id"].(string); v == id {
			return e
		}
	}
	t.Fatalf("no entry with id %q among %+v", id, entries)
	return nil
}

func gitReposHas(t *testing.T, entries []map[string]any, id string) bool {
	t.Helper()
	for _, e := range entries {
		if v, _ := e["id"].(string); v == id {
			return true
		}
	}
	return false
}

func gitReposStr(t *testing.T, entry map[string]any, key string) string {
	t.Helper()
	v, ok := entry[key].(string)
	if !ok {
		t.Errorf("field %q = %#v, want a string", key, entry[key])
	}
	return v
}

func gitReposBool(t *testing.T, entry map[string]any, key string) bool {
	t.Helper()
	v, ok := entry[key].(bool)
	if !ok {
		t.Errorf("field %q = %#v, want a bool", key, entry[key])
	}
	return v
}

func gitReposObject(t *testing.T, entry map[string]any, key string) map[string]any {
	t.Helper()
	v, ok := entry[key].(map[string]any)
	if !ok {
		t.Errorf("field %q = %#v, want a JSON object", key, entry[key])
		return nil
	}
	return v
}

// gitReposAssertStagePerms asserts the stage_permissions matrix of an entry
// equals want exactly (full-replacement semantics: absent keys mean denied).
func gitReposAssertStagePerms(t *testing.T, entry map[string]any, want map[string]string) {
	t.Helper()
	got := gitReposObject(t, entry, "stage_permissions")
	if got == nil {
		return
	}
	gotStr := make(map[string]string, len(got))
	for k, v := range got {
		s, ok := v.(string)
		if !ok {
			t.Errorf("stage_permissions[%q] = %#v, want a string", k, v)
			continue
		}
		gotStr[k] = s
	}
	if !reflect.DeepEqual(gotStr, want) {
		t.Errorf("stage_permissions = %v, want %v", gotStr, want)
	}
}

// gitReposAssertKeysClean walks the response JSON and rejects credential
// storage leaks: no key may be named "token" (unless allowToken — the
// show-once create/rotate responses) nor carry "secret", "blob" or "encrypt"
// in its name; metadata flags (token_set, token_access, override_token_set)
// are allowed. Any plaintext listed must not appear anywhere in the raw body.
func gitReposAssertKeysClean(t *testing.T, rec *httptest.ResponseRecorder, allowToken bool, plaintexts ...string) {
	t.Helper()
	raw := rec.Body.String()
	for _, p := range plaintexts {
		if p != "" && strings.Contains(raw, p) {
			t.Errorf("response body contains plaintext token %q", p)
		}
	}
	var doc any
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode JSON body: %v (raw: %s)", err, raw)
	}
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch tv := v.(type) {
		case map[string]any:
			for k, child := range tv {
				lk := strings.ToLower(k)
				if !allowToken && lk == "token" {
					t.Errorf("response key %q at %s must not carry token material", k, path)
				}
				if strings.Contains(lk, "secret") || strings.Contains(lk, "blob") || strings.Contains(lk, "encrypt") {
					t.Errorf("response key %q at %s must not expose credential storage", k, path)
				}
				walk(path+"."+k, child)
			}
		case []any:
			for i, child := range tv {
				walk(fmt.Sprintf("%s[%d]", path, i), child)
			}
		}
	}
	walk("$", doc)
}

// gitReposAssertNoSecrets is for read/list responses: no plaintext, no token
// key, no blob/secret/encrypt key.
func gitReposAssertNoSecrets(t *testing.T, rec *httptest.ResponseRecorder, plaintexts ...string) {
	t.Helper()
	gitReposAssertKeysClean(t, rec, false, plaintexts...)
}

// gitReposAssertNoBlobKeys is for the show-once create/rotate responses: the
// top-level token is expected, but no encrypted blob may be serialized.
func gitReposAssertNoBlobKeys(t *testing.T, rec *httptest.ResponseRecorder, plaintexts ...string) {
	t.Helper()
	gitReposAssertKeysClean(t, rec, true, plaintexts...)
}

// ---------- workspace registry: authorization + metadata ----------

// TestGitRepoRegistryAuthorization pins the workspace-registry gate and the
// credential-free metadata contract:
//
//   - ws admin: list, create (token shown once), get;
//   - ws member / project maintainer: 403 on every registry route — project
//     maintainer rights never reach the workspace registry;
//   - foreign ws admin: 404 everywhere (workspace existence not revealed);
//   - GET /repos/{id} is aligned with the registry: ws admin only;
//   - list/get metadata: token_set, token_access ("read" default) and
//     stage_permissions ({} default), never the token or the blob.
func TestGitRepoRegistryAuthorization(t *testing.T) {
	fx := newGitReposPGFixture(t)

	t.Run("ws admin lists repos with credential metadata", func(t *testing.T) {
		rec := fx.do(t, http.MethodGet, "/api/v1/workspaces/ws-alpha/repos", gitReposUserWSAdmin, "")
		gitReposStatus(t, rec, http.StatusOK)
		gitReposAssertNoSecrets(t, rec)
		entries := gitReposList(t, rec)
		if len(entries) != 2 {
			t.Fatalf("repos = %d entries, want the 2 seeded ws-alpha repos (raw: %s)", len(entries), rec.Body.String())
		}
		e := gitReposFind(t, entries, "rpo-alpha-1")
		if got := gitReposStr(t, e, "provider"); got != "gitea" {
			t.Errorf("provider = %q, want %q", got, "gitea")
		}
		if got := gitReposStr(t, e, "base_url"); got != "https://git.alpha.example.com" {
			t.Errorf("base_url = %q, want the seeded URL", got)
		}
		if got := gitReposStr(t, e, "owner"); got != "acme" {
			t.Errorf("owner = %q, want %q", got, "acme")
		}
		if got := gitReposStr(t, e, "name"); got != "atlas" {
			t.Errorf("name = %q, want %q", got, "atlas")
		}
		if !gitReposBool(t, e, "token_set") {
			t.Error("token_set = false, want true (seeded credential)")
		}
		if got := gitReposStr(t, e, "token_access"); got != "read" {
			t.Errorf("token_access = %q, want the declared default %q", got, "read")
		}
		gitReposAssertStagePerms(t, e, map[string]string{})
	})

	t.Run("ws admin creates a repo and sees the token once", func(t *testing.T) {
		const token = "glpat-delta-create-once"
		rec := fx.do(t, http.MethodPost, "/api/v1/workspaces/ws-alpha/repos", gitReposUserWSAdmin,
			`{"provider":"gitea","base_url":"https://git.alpha.example.com","owner":"acme","name":"delta","token":"`+token+`"}`)
		gitReposStatus(t, rec, http.StatusCreated)
		gitReposAssertNoBlobKeys(t, rec)
		doc := gitReposDoc(t, rec)
		if got, _ := doc["token"].(string); got != token {
			t.Errorf("create response token = %q, want the plaintext shown exactly once", got)
		}
		repo := gitReposRepoObj(t, rec)
		if id, _ := repo["id"].(string); id == "" {
			t.Error("created repo has no id")
		}
		if !gitReposBool(t, repo, "token_set") {
			t.Error("created repo token_set = false, want true")
		}
		if got := gitReposStr(t, repo, "token_access"); got != "read" {
			t.Errorf("created repo token_access = %q, want the default %q", got, "read")
		}
		gitReposAssertStagePerms(t, repo, map[string]string{})
	})

	t.Run("ws member cannot list the registry", func(t *testing.T) {
		rec := fx.do(t, http.MethodGet, "/api/v1/workspaces/ws-alpha/repos", gitReposUserMember, "")
		gitReposError(t, rec, http.StatusForbidden, "forbidden")
	})

	t.Run("ws member cannot create a repo", func(t *testing.T) {
		rec := fx.do(t, http.MethodPost, "/api/v1/workspaces/ws-alpha/repos", gitReposUserMember,
			`{"provider":"gitea","base_url":"https://git.alpha.example.com","owner":"acme","name":"sneaky","token":"glpat-nope"}`)
		gitReposError(t, rec, http.StatusForbidden, "forbidden")
	})

	t.Run("project maintainer cannot administer the registry", func(t *testing.T) {
		// Registry rights are workspace-admin-only even for a project
		// maintainer: stage permissions must not be widened from a project.
		rec := fx.do(t, http.MethodPost, "/api/v1/workspaces/ws-alpha/repos", gitReposUserMaint,
			`{"provider":"gitea","base_url":"https://git.alpha.example.com","owner":"acme","name":"sneaky","token":"glpat-nope"}`)
		gitReposError(t, rec, http.StatusForbidden, "forbidden")
	})

	t.Run("foreign ws admin cannot list the registry", func(t *testing.T) {
		rec := fx.do(t, http.MethodGet, "/api/v1/workspaces/ws-alpha/repos", gitReposUserForeign, "")
		gitReposError(t, rec, http.StatusNotFound, "not_found")
	})

	t.Run("foreign ws admin cannot create a repo", func(t *testing.T) {
		rec := fx.do(t, http.MethodPost, "/api/v1/workspaces/ws-alpha/repos", gitReposUserForeign,
			`{"provider":"gitea","base_url":"https://evil.example.com","owner":"x","name":"y","token":"glpat-nope"}`)
		gitReposError(t, rec, http.StatusNotFound, "not_found")
	})

	t.Run("ws admin gets a repo without secrets", func(t *testing.T) {
		rec := fx.do(t, http.MethodGet, "/api/v1/repos/rpo-alpha-1", gitReposUserWSAdmin, "")
		gitReposStatus(t, rec, http.StatusOK)
		gitReposAssertNoSecrets(t, rec)
		repo := gitReposRepoObj(t, rec)
		if !gitReposBool(t, repo, "token_set") {
			t.Error("token_set = false, want true")
		}
		if got := gitReposStr(t, repo, "token_access"); got != "read" {
			t.Errorf("token_access = %q, want %q", got, "read")
		}
		gitReposAssertStagePerms(t, repo, map[string]string{})
	})

	t.Run("project maintainer cannot get a repo", func(t *testing.T) {
		// GET /repos/{id} is aligned with the registry: ws admin required —
		// project maintainer rights do not reach the workspace registry.
		rec := fx.do(t, http.MethodGet, "/api/v1/repos/rpo-alpha-1", gitReposUserMaint, "")
		gitReposError(t, rec, http.StatusForbidden, "forbidden")
	})

	t.Run("plain member cannot get a repo", func(t *testing.T) {
		rec := fx.do(t, http.MethodGet, "/api/v1/repos/rpo-alpha-1", gitReposUserMember, "")
		gitReposError(t, rec, http.StatusForbidden, "forbidden")
	})

	t.Run("foreign ws admin cannot get a repo", func(t *testing.T) {
		rec := fx.do(t, http.MethodGet, "/api/v1/repos/rpo-alpha-1", gitReposUserForeign, "")
		gitReposError(t, rec, http.StatusNotFound, "not_found")
	})
}

// TestGitRepoRegistryPatchMetadata pins PATCH /repos/{id} (ws admin only):
// base_url and token rotation keep working, token_access is validated, and
// stage_permissions follows the tri-state contract — absent = unchanged,
// null = invalid, present map = full replacement with exhaustive key/value
// validation and the read-only stage ceiling.
func TestGitRepoRegistryPatchMetadata(t *testing.T) {
	fx := newGitReposPGFixture(t)
	const repoPath = "/api/v1/repos/rpo-alpha-1"
	patch := func(t *testing.T, user, body string) *httptest.ResponseRecorder {
		t.Helper()
		return fx.do(t, http.MethodPatch, repoPath, user, body)
	}
	getRepo := func(t *testing.T) map[string]any {
		t.Helper()
		rec := fx.do(t, http.MethodGet, repoPath, gitReposUserWSAdmin, "")
		gitReposStatus(t, rec, http.StatusOK)
		return gitReposRepoObj(t, rec)
	}

	t.Run("patches base_url without touching credentials", func(t *testing.T) {
		rec := patch(t, gitReposUserWSAdmin, `{"base_url":"https://git2.alpha.example.com"}`)
		gitReposStatus(t, rec, http.StatusOK)
		gitReposAssertNoSecrets(t, rec) // no token rotation requested
		repo := gitReposRepoObj(t, rec)
		if got := gitReposStr(t, repo, "base_url"); got != "https://git2.alpha.example.com" {
			t.Errorf("base_url = %q, want the patched URL", got)
		}
		if !gitReposBool(t, repo, "token_set") {
			t.Error("token_set = false, want true (credential untouched)")
		}
		if got := gitReposStr(t, repo, "token_access"); got != "read" {
			t.Errorf("token_access = %q, want unchanged %q", got, "read")
		}
		gitReposAssertStagePerms(t, repo, map[string]string{})
	})

	t.Run("rotates the token and shows it once", func(t *testing.T) {
		rec := patch(t, gitReposUserWSAdmin, `{"token":"glpat-rotated-0001"}`)
		gitReposStatus(t, rec, http.StatusOK)
		gitReposAssertNoBlobKeys(t, rec)
		doc := gitReposDoc(t, rec)
		if got, _ := doc["token"].(string); got != "glpat-rotated-0001" {
			t.Errorf("rotate response token = %q, want the new plaintext shown once", got)
		}
		// Show-once: the next GET never carries the token or the blob again.
		get := fx.do(t, http.MethodGet, repoPath, gitReposUserWSAdmin, "")
		gitReposStatus(t, get, http.StatusOK)
		gitReposAssertNoSecrets(t, get, "glpat-rotated-0001")
	})

	t.Run("updates token_access", func(t *testing.T) {
		rec := patch(t, gitReposUserWSAdmin, `{"token_access":"read_write"}`)
		gitReposStatus(t, rec, http.StatusOK)
		repo := gitReposRepoObj(t, rec)
		if got := gitReposStr(t, repo, "token_access"); got != "read_write" {
			t.Errorf("token_access = %q, want %q", got, "read_write")
		}
		if got := gitReposStr(t, getRepo(t), "token_access"); got != "read_write" {
			t.Errorf("stored token_access = %q, want the patched value", got)
		}
	})

	t.Run("rejects an invalid token_access", func(t *testing.T) {
		rec := patch(t, gitReposUserWSAdmin, `{"token_access":"administer"}`)
		gitReposError(t, rec, http.StatusUnprocessableEntity, "invalid")
		if got := gitReposStr(t, getRepo(t), "token_access"); got != "read_write" {
			t.Errorf("token_access = %q after rejected PATCH, want unchanged %q", got, "read_write")
		}
	})

	t.Run("sets the full stage matrix", func(t *testing.T) {
		want := map[string]string{
			"ideate": "read", "plan": "read", "execute": "read_write",
			"review": "read", "merge": "read_write",
		}
		rec := patch(t, gitReposUserWSAdmin, `{"stage_permissions":{"ideate":"read","plan":"read","execute":"read_write","review":"read","merge":"read_write"}}`)
		gitReposStatus(t, rec, http.StatusOK)
		gitReposAssertStagePerms(t, gitReposRepoObj(t, rec), want)
		gitReposAssertStagePerms(t, getRepo(t), want)
	})

	t.Run("stage_permissions absent means unchanged", func(t *testing.T) {
		rec := patch(t, gitReposUserWSAdmin, `{"base_url":"https://git3.alpha.example.com"}`)
		gitReposStatus(t, rec, http.StatusOK)
		repo := gitReposRepoObj(t, rec)
		if got := gitReposStr(t, repo, "base_url"); got != "https://git3.alpha.example.com" {
			t.Errorf("base_url = %q, want the patched URL", got)
		}
		gitReposAssertStagePerms(t, repo, map[string]string{
			"ideate": "read", "plan": "read", "execute": "read_write",
			"review": "read", "merge": "read_write",
		})
	})

	t.Run("stage_permissions null is invalid", func(t *testing.T) {
		rec := patch(t, gitReposUserWSAdmin, `{"stage_permissions":null}`)
		gitReposError(t, rec, http.StatusUnprocessableEntity, "invalid")
		gitReposAssertStagePerms(t, getRepo(t), map[string]string{
			"ideate": "read", "plan": "read", "execute": "read_write",
			"review": "read", "merge": "read_write",
		})
	})

	t.Run("stage_permissions replaces the whole matrix", func(t *testing.T) {
		rec := patch(t, gitReposUserWSAdmin, `{"stage_permissions":{"execute":"read_write"}}`)
		gitReposStatus(t, rec, http.StatusOK)
		// Full replacement: the previous ideate/plan/review/merge keys are
		// gone — a present map is the complete new matrix, not a merge.
		gitReposAssertStagePerms(t, gitReposRepoObj(t, rec), map[string]string{"execute": "read_write"})
		gitReposAssertStagePerms(t, getRepo(t), map[string]string{"execute": "read_write"})
	})

	t.Run("empty stage_permissions clears all permissions", func(t *testing.T) {
		rec := patch(t, gitReposUserWSAdmin, `{"stage_permissions":{}}`)
		gitReposStatus(t, rec, http.StatusOK)
		gitReposAssertStagePerms(t, getRepo(t), map[string]string{})
	})

	t.Run("rejects unknown stage keys", func(t *testing.T) {
		rec := patch(t, gitReposUserWSAdmin, `{"stage_permissions":{"deploy":"read"}}`)
		gitReposError(t, rec, http.StatusUnprocessableEntity, "invalid")
		gitReposAssertStagePerms(t, getRepo(t), map[string]string{})
	})

	t.Run("rejects invalid permission values", func(t *testing.T) {
		rec := patch(t, gitReposUserWSAdmin, `{"stage_permissions":{"execute":"write"}}`)
		gitReposError(t, rec, http.StatusUnprocessableEntity, "invalid")
		gitReposAssertStagePerms(t, getRepo(t), map[string]string{})
	})

	t.Run("rejects read_write on read-only stages", func(t *testing.T) {
		// ideate/plan/review are ceiling read: the API must refuse
		// read_write there even though the column would allow it.
		for _, stage := range []string{"ideate", "plan", "review"} {
			rec := patch(t, gitReposUserWSAdmin, `{"stage_permissions":{"`+stage+`":"read_write"}}`)
			gitReposError(t, rec, http.StatusUnprocessableEntity, "invalid")
		}
		gitReposAssertStagePerms(t, getRepo(t), map[string]string{})
	})

	t.Run("accepts read and read_write on writable stages", func(t *testing.T) {
		rec := patch(t, gitReposUserWSAdmin, `{"stage_permissions":{"execute":"read_write","merge":"read"}}`)
		gitReposStatus(t, rec, http.StatusOK)
		gitReposAssertStagePerms(t, gitReposRepoObj(t, rec), map[string]string{
			"execute": "read_write", "merge": "read",
		})
	})

	t.Run("ws member cannot patch a repo", func(t *testing.T) {
		rec := patch(t, gitReposUserMember, `{"base_url":"https://evil.example.com"}`)
		gitReposError(t, rec, http.StatusForbidden, "forbidden")
		if got := gitReposStr(t, getRepo(t), "base_url"); got != "https://git3.alpha.example.com" {
			t.Errorf("base_url = %q after rejected PATCH, want unchanged", got)
		}
	})

	t.Run("foreign ws admin cannot patch a repo", func(t *testing.T) {
		rec := patch(t, gitReposUserForeign, `{"base_url":"https://evil.example.com"}`)
		gitReposError(t, rec, http.StatusNotFound, "not_found")
	})
}

// TestGitRepoProjectLinksAuthorization pins the project-link gate:
//
//   - reading links (GET /projects/{id}/repos) needs only a visible project —
//     a plain ws member of a workspace-visible project reads them;
//   - options and every mutation (link, unlink, override token set/clear)
//     need project maintainer or ws admin;
//   - a foreign ws admin gets 404 on every project route.
func TestGitRepoProjectLinksAuthorization(t *testing.T) {
	fx := newGitReposPGFixture(t)

	t.Run("visible project: plain ws member reads links", func(t *testing.T) {
		rec := fx.do(t, http.MethodGet, "/api/v1/projects/prj-one/repos", gitReposUserMember, "")
		gitReposStatus(t, rec, http.StatusOK)
		gitReposAssertNoSecrets(t, rec)
		if entries := gitReposList(t, rec); len(entries) != 0 {
			t.Errorf("fresh project links = %d, want 0 (raw: %s)", len(entries), rec.Body.String())
		}
	})

	t.Run("maintainer reads links", func(t *testing.T) {
		rec := fx.do(t, http.MethodGet, "/api/v1/projects/prj-one/repos", gitReposUserMaint, "")
		gitReposStatus(t, rec, http.StatusOK)
		gitReposAssertNoSecrets(t, rec)
	})

	t.Run("ws admin reads links", func(t *testing.T) {
		rec := fx.do(t, http.MethodGet, "/api/v1/projects/prj-one/repos", gitReposUserWSAdmin, "")
		gitReposStatus(t, rec, http.StatusOK)
	})

	t.Run("foreign ws admin cannot read links", func(t *testing.T) {
		rec := fx.do(t, http.MethodGet, "/api/v1/projects/prj-one/repos", gitReposUserForeign, "")
		gitReposError(t, rec, http.StatusNotFound, "not_found")
	})

	t.Run("unknown project is not found", func(t *testing.T) {
		rec := fx.do(t, http.MethodGet, "/api/v1/projects/prj-nope/repos", gitReposUserMaint, "")
		gitReposError(t, rec, http.StatusNotFound, "not_found")
	})

	t.Run("member cannot list options", func(t *testing.T) {
		rec := fx.do(t, http.MethodGet, "/api/v1/projects/prj-one/repos/options", gitReposUserMember, "")
		gitReposError(t, rec, http.StatusForbidden, "forbidden")
	})

	t.Run("maintainer lists workspace repo options", func(t *testing.T) {
		rec := fx.do(t, http.MethodGet, "/api/v1/projects/prj-one/repos/options", gitReposUserMaint, "")
		gitReposStatus(t, rec, http.StatusOK)
		gitReposAssertNoSecrets(t, rec)
		entries := gitReposList(t, rec)
		if len(entries) != 2 {
			t.Fatalf("options = %d entries, want the 2 ws-alpha repos (raw: %s)", len(entries), rec.Body.String())
		}
		e := gitReposFind(t, entries, "rpo-alpha-1")
		if got := gitReposStr(t, e, "provider"); got != "gitea" {
			t.Errorf("option provider = %q, want %q", got, "gitea")
		}
		if !gitReposBool(t, e, "token_set") {
			t.Error("option token_set = false, want true")
		}
		if got := gitReposStr(t, e, "token_access"); got != "read" {
			t.Errorf("option token_access = %q, want %q", got, "read")
		}
		gitReposObject(t, e, "stage_permissions")
		if gitReposHas(t, entries, "rpo-beta-1") {
			t.Error("options include a repo from another workspace")
		}
	})

	t.Run("ws admin lists options", func(t *testing.T) {
		rec := fx.do(t, http.MethodGet, "/api/v1/projects/prj-one/repos/options", gitReposUserWSAdmin, "")
		gitReposStatus(t, rec, http.StatusOK)
	})

	t.Run("foreign ws admin cannot list options", func(t *testing.T) {
		rec := fx.do(t, http.MethodGet, "/api/v1/projects/prj-one/repos/options", gitReposUserForeign, "")
		gitReposError(t, rec, http.StatusNotFound, "not_found")
	})

	t.Run("member cannot link a repo", func(t *testing.T) {
		rec := fx.do(t, http.MethodPost, "/api/v1/projects/prj-one/repos", gitReposUserMember, `{"repo_id":"rpo-alpha-1"}`)
		gitReposError(t, rec, http.StatusForbidden, "forbidden")
		// No link was created.
		own := fx.do(t, http.MethodGet, "/api/v1/projects/prj-one/repos", gitReposUserMember, "")
		gitReposStatus(t, own, http.StatusOK)
		if entries := gitReposList(t, own); len(entries) != 0 {
			t.Errorf("links after rejected POST = %d, want 0", len(entries))
		}
	})

	t.Run("maintainer links a repo", func(t *testing.T) {
		rec := fx.do(t, http.MethodPost, "/api/v1/projects/prj-one/repos", gitReposUserMaint, `{"repo_id":"rpo-alpha-1"}`)
		gitReposAssertLinkCreated(t, rec, "rpo-alpha-1")
	})

	t.Run("ws admin links a repo on another project", func(t *testing.T) {
		rec := fx.do(t, http.MethodPost, "/api/v1/projects/prj-two/repos", gitReposUserWSAdmin, `{"repo_id":"rpo-alpha-2"}`)
		gitReposAssertLinkCreated(t, rec, "rpo-alpha-2")
	})

	t.Run("foreign ws admin cannot link a repo", func(t *testing.T) {
		rec := fx.do(t, http.MethodPost, "/api/v1/projects/prj-one/repos", gitReposUserForeign, `{"repo_id":"rpo-alpha-1"}`)
		gitReposError(t, rec, http.StatusNotFound, "not_found")
	})

	t.Run("member cannot unlink", func(t *testing.T) {
		rec := fx.do(t, http.MethodDelete, "/api/v1/projects/prj-one/repos/rpo-alpha-1", gitReposUserMember, "")
		gitReposError(t, rec, http.StatusForbidden, "forbidden")
		// Link still there.
		own := fx.do(t, http.MethodGet, "/api/v1/projects/prj-one/repos", gitReposUserMaint, "")
		gitReposStatus(t, own, http.StatusOK)
		if !gitReposHas(t, gitReposList(t, own), "rpo-alpha-1") {
			t.Error("link disappeared after a rejected DELETE")
		}
	})

	t.Run("member cannot set an override token", func(t *testing.T) {
		rec := fx.do(t, http.MethodPut, "/api/v1/projects/prj-one/repos/rpo-alpha-1/token", gitReposUserMember,
			`{"token":"glpat-member-nope","token_access":"read"}`)
		gitReposError(t, rec, http.StatusForbidden, "forbidden")
		own := fx.do(t, http.MethodGet, "/api/v1/projects/prj-one/repos", gitReposUserMaint, "")
		gitReposStatus(t, own, http.StatusOK)
		gitReposAssertNoSecrets(t, own, "glpat-member-nope")
		e := gitReposFind(t, gitReposList(t, own), "rpo-alpha-1")
		if gitReposBool(t, e, "override_token_set") {
			t.Error("override_token_set = true after a rejected PUT")
		}
	})

	t.Run("member cannot clear an override token", func(t *testing.T) {
		// Set a real override first so the DELETE targets an existing token
		// and only the authorization gate can refuse it.
		set := fx.do(t, http.MethodPut, "/api/v1/projects/prj-one/repos/rpo-alpha-1/token", gitReposUserMaint,
			`{"token":"glpat-maint-override","token_access":"read"}`)
		gitReposStatus(t, set, http.StatusOK)
		rec := fx.do(t, http.MethodDelete, "/api/v1/projects/prj-one/repos/rpo-alpha-1/token", gitReposUserMember, "")
		gitReposError(t, rec, http.StatusForbidden, "forbidden")
		own := fx.do(t, http.MethodGet, "/api/v1/projects/prj-one/repos", gitReposUserMaint, "")
		gitReposStatus(t, own, http.StatusOK)
		e := gitReposFind(t, gitReposList(t, own), "rpo-alpha-1")
		if !gitReposBool(t, e, "override_token_set") {
			t.Error("override_token_set = false after a rejected DELETE (override was cleared)")
		}
	})

	t.Run("maintainer unlinks", func(t *testing.T) {
		rec := fx.do(t, http.MethodDelete, "/api/v1/projects/prj-one/repos/rpo-alpha-1", gitReposUserMaint, "")
		gitReposAssertOK(t, rec)
		own := fx.do(t, http.MethodGet, "/api/v1/projects/prj-one/repos", gitReposUserMaint, "")
		gitReposStatus(t, own, http.StatusOK)
		if entries := gitReposList(t, own); len(entries) != 0 {
			t.Errorf("links after unlink = %d, want 0", len(entries))
		}
	})
}

// TestGitRepoProjectLinksListingAndOverride pins the multi-link listing and
// the override lifecycle: inheritance flags, per-link override independence,
// show-once override tokens, validation, explicit clear-back-to-inheritance,
// and unlink scoping.
func TestGitRepoProjectLinksListingAndOverride(t *testing.T) {
	fx := newGitReposPGFixture(t)
	link := func(t *testing.T, user, project, repoID string) {
		t.Helper()
		rec := fx.do(t, http.MethodPost, "/api/v1/projects/"+project+"/repos", user, `{"repo_id":"`+repoID+`"}`)
		gitReposAssertLinkCreated(t, rec, repoID)
	}
	listLinks := func(t *testing.T, user, project string) []map[string]any {
		t.Helper()
		rec := fx.do(t, http.MethodGet, "/api/v1/projects/"+project+"/repos", user, "")
		gitReposStatus(t, rec, http.StatusOK)
		gitReposAssertNoSecrets(t, rec)
		return gitReposList(t, rec)
	}

	// Cara (maintainer of both projects) links both repos to prj-one; Dane
	// (ws admin) links rpo-alpha-1 to prj-two as well — the same workspace
	// repo is reused by several projects.
	link(t, gitReposUserMaint, "prj-one", "rpo-alpha-1")
	link(t, gitReposUserMaint, "prj-one", "rpo-alpha-2")
	link(t, gitReposUserWSAdmin, "prj-two", "rpo-alpha-1")

	t.Run("lists multiple links with inheritance metadata", func(t *testing.T) {
		entries := listLinks(t, gitReposUserMaint, "prj-one")
		if len(entries) != 2 {
			t.Fatalf("links = %d entries, want 2 (raw entries: %+v)", len(entries), entries)
		}
		for _, id := range []string{"rpo-alpha-1", "rpo-alpha-2"} {
			e := gitReposFind(t, entries, id)
			if got := gitReposStr(t, e, "source"); got != "workspace" {
				t.Errorf("link %s source = %q, want %q (inherited)", id, got, "workspace")
			}
			if !gitReposBool(t, e, "token_set") {
				t.Errorf("link %s token_set = false, want true (workspace credential)", id)
			}
			if gitReposBool(t, e, "override_token_set") {
				t.Errorf("link %s override_token_set = true, want false (no override yet)", id)
			}
			gitReposObject(t, e, "stage_permissions") // workspace policy, read-only here
		}
		e1 := gitReposFind(t, entries, "rpo-alpha-1")
		if got := gitReposStr(t, e1, "name"); got != "atlas" {
			t.Errorf("rpo-alpha-1 name = %q, want %q", got, "atlas")
		}
		e2 := gitReposFind(t, entries, "rpo-alpha-2")
		if got := gitReposStr(t, e2, "provider"); got != "github" {
			t.Errorf("rpo-alpha-2 provider = %q, want %q", got, "github")
		}
	})

	t.Run("options still offer every workspace repo", func(t *testing.T) {
		rec := fx.do(t, http.MethodGet, "/api/v1/projects/prj-one/repos/options", gitReposUserMaint, "")
		gitReposStatus(t, rec, http.StatusOK)
		entries := gitReposList(t, rec)
		if len(entries) != 2 {
			t.Fatalf("options = %d entries, want both workspace repos (linked or not)", len(entries))
		}
		if !gitReposHas(t, entries, "rpo-alpha-1") || !gitReposHas(t, entries, "rpo-alpha-2") {
			t.Errorf("options = %+v, want rpo-alpha-1 and rpo-alpha-2", entries)
		}
	})

	t.Run("override token is shown once and flips the source", func(t *testing.T) {
		rec := fx.do(t, http.MethodPut, "/api/v1/projects/prj-one/repos/rpo-alpha-1/token", gitReposUserMaint,
			`{"token":"glpat-override-0001","token_access":"read_write"}`)
		gitReposStatus(t, rec, http.StatusOK)
		gitReposAssertNoBlobKeys(t, rec)
		doc := gitReposDoc(t, rec)
		if got, _ := doc["token"].(string); got != "glpat-override-0001" {
			t.Errorf("override response token = %q, want the plaintext shown once", got)
		}
		pr := gitReposProjectRepoObj(t, rec)
		if got := gitReposStr(t, pr, "id"); got != "rpo-alpha-1" {
			t.Errorf("project_repo.id = %q, want %q", got, "rpo-alpha-1")
		}
		if got := gitReposStr(t, pr, "source"); got != "project" {
			t.Errorf("project_repo.source = %q, want %q (override)", got, "project")
		}
		if !gitReposBool(t, pr, "override_token_set") {
			t.Error("project_repo.override_token_set = false in PUT response, want true")
		}

		entries := listLinks(t, gitReposUserMaint, "prj-one")
		e1 := gitReposFind(t, entries, "rpo-alpha-1")
		if got := gitReposStr(t, e1, "source"); got != "project" {
			t.Errorf("source = %q after override, want %q", got, "project")
		}
		if !gitReposBool(t, e1, "override_token_set") {
			t.Error("override_token_set = false after PUT override, want true")
		}
		if !gitReposBool(t, e1, "token_set") {
			t.Error("token_set = false on an overridden link, want true (workspace credential still present)")
		}
		e2 := gitReposFind(t, entries, "rpo-alpha-2")
		if got := gitReposStr(t, e2, "source"); got != "workspace" {
			t.Errorf("untouched link source = %q, want %q", got, "workspace")
		}
		if gitReposBool(t, e2, "override_token_set") {
			t.Error("untouched link reports override_token_set = true")
		}
	})

	t.Run("override is per-link, not per-repo", func(t *testing.T) {
		// prj-two links the same repo but has no override of its own.
		entries := listLinks(t, gitReposUserMaint, "prj-two")
		e1 := gitReposFind(t, entries, "rpo-alpha-1")
		if got := gitReposStr(t, e1, "source"); got != "workspace" {
			t.Errorf("prj-two link source = %q, want %q (prj-one override must not leak)", got, "workspace")
		}
		if gitReposBool(t, e1, "override_token_set") {
			t.Error("prj-two link reports override_token_set = true (override leaked across links)")
		}
	})

	t.Run("replacing the override shows the new token once", func(t *testing.T) {
		rec := fx.do(t, http.MethodPut, "/api/v1/projects/prj-one/repos/rpo-alpha-1/token", gitReposUserMaint,
			`{"token":"glpat-override-0002","token_access":"read"}`)
		gitReposStatus(t, rec, http.StatusOK)
		gitReposAssertNoBlobKeys(t, rec)
		doc := gitReposDoc(t, rec)
		if got, _ := doc["token"].(string); got != "glpat-override-0002" {
			t.Errorf("replace response token = %q, want the new plaintext", got)
		}
		pr := gitReposProjectRepoObj(t, rec)
		if got := gitReposStr(t, pr, "id"); got != "rpo-alpha-1" {
			t.Errorf("project_repo.id = %q, want %q", got, "rpo-alpha-1")
		}
		if got := gitReposStr(t, pr, "source"); got != "project" {
			t.Errorf("project_repo.source = %q, want %q (override)", got, "project")
		}
		// Neither the old nor the new override plaintext may ever appear in
		// a subsequent listing.
		list := fx.do(t, http.MethodGet, "/api/v1/projects/prj-one/repos", gitReposUserMaint, "")
		gitReposStatus(t, list, http.StatusOK)
		gitReposAssertNoSecrets(t, list, "glpat-override-0001", "glpat-override-0002")
	})

	t.Run("override validation rejects bad input", func(t *testing.T) {
		badAccess := fx.do(t, http.MethodPut, "/api/v1/projects/prj-one/repos/rpo-alpha-1/token", gitReposUserMaint,
			`{"token":"glpat-bad","token_access":"write"}`)
		gitReposError(t, badAccess, http.StatusUnprocessableEntity, "invalid")
		emptyToken := fx.do(t, http.MethodPut, "/api/v1/projects/prj-one/repos/rpo-alpha-1/token", gitReposUserMaint,
			`{"token":"","token_access":"read"}`)
		gitReposError(t, emptyToken, http.StatusUnprocessableEntity, "invalid")

		entries := listLinks(t, gitReposUserMaint, "prj-one")
		e1 := gitReposFind(t, entries, "rpo-alpha-1")
		if !gitReposBool(t, e1, "override_token_set") {
			t.Error("override_token_set = false after rejected PUTs (previous override lost)")
		}
		if got := gitReposStr(t, e1, "source"); got != "project" {
			t.Errorf("source = %q after rejected PUTs, want %q", got, "project")
		}
	})

	t.Run("clearing the override returns to inheritance", func(t *testing.T) {
		rec := fx.do(t, http.MethodDelete, "/api/v1/projects/prj-one/repos/rpo-alpha-1/token", gitReposUserMaint, "")
		gitReposStatus(t, rec, http.StatusOK)
		gitReposAssertNoSecrets(t, rec)
		pr := gitReposProjectRepoObj(t, rec)
		if got := gitReposStr(t, pr, "id"); got != "rpo-alpha-1" {
			t.Errorf("project_repo.id = %q, want %q", got, "rpo-alpha-1")
		}
		if got := gitReposStr(t, pr, "source"); got != "workspace" {
			t.Errorf("project_repo.source = %q, want %q (back to inheritance)", got, "workspace")
		}
		if gitReposBool(t, pr, "override_token_set") {
			t.Error("project_repo.override_token_set = true in DELETE-token response, want false")
		}
		entries := listLinks(t, gitReposUserMaint, "prj-one")
		e1 := gitReposFind(t, entries, "rpo-alpha-1")
		if got := gitReposStr(t, e1, "source"); got != "workspace" {
			t.Errorf("source = %q after clearing override, want %q", got, "workspace")
		}
		if gitReposBool(t, e1, "override_token_set") {
			t.Error("override_token_set = true after clearing the override")
		}
		if !gitReposBool(t, e1, "token_set") {
			t.Error("token_set = false after clearing the override, want the workspace credential")
		}
	})

	t.Run("token routes require an existing link", func(t *testing.T) {
		// prj-two has no link to rpo-alpha-2.
		put := fx.do(t, http.MethodPut, "/api/v1/projects/prj-two/repos/rpo-alpha-2/token", gitReposUserMaint,
			`{"token":"glpat-ghost","token_access":"read"}`)
		gitReposError(t, put, http.StatusNotFound, "not_found")
		del := fx.do(t, http.MethodDelete, "/api/v1/projects/prj-two/repos/rpo-alpha-2/token", gitReposUserMaint, "")
		gitReposError(t, del, http.StatusNotFound, "not_found")
	})

	t.Run("unlink removes only that link", func(t *testing.T) {
		rec := fx.do(t, http.MethodDelete, "/api/v1/projects/prj-one/repos/rpo-alpha-2", gitReposUserMaint, "")
		gitReposAssertOK(t, rec)

		one := listLinks(t, gitReposUserMaint, "prj-one")
		if len(one) != 1 || one[0]["id"] != "rpo-alpha-1" {
			t.Errorf("prj-one links after unlink = %+v, want only rpo-alpha-1", one)
		}
		two := listLinks(t, gitReposUserMaint, "prj-two")
		if !gitReposHas(t, two, "rpo-alpha-1") {
			t.Errorf("prj-two lost its link after unlinking from prj-one: %+v", two)
		}
	})

	t.Run("unlinking a missing link is not found", func(t *testing.T) {
		rec := fx.do(t, http.MethodDelete, "/api/v1/projects/prj-one/repos/rpo-alpha-2", gitReposUserMaint, "")
		gitReposError(t, rec, http.StatusNotFound, "not_found")
	})
}

// TestGitRepoCrossWorkspaceIsolation pins tenant separation at the HTTP
// boundary: a repo of another workspace can never be linked into this
// workspace's projects, never shows up in its listings/options, and a
// foreign ws admin gets 404 on every ws-alpha resource (the positive control
// proves the foreign admin's own workspace still works).
func TestGitRepoCrossWorkspaceIsolation(t *testing.T) {
	fx := newGitReposPGFixture(t)

	t.Run("cannot link a repo from another workspace", func(t *testing.T) {
		rec := fx.do(t, http.MethodPost, "/api/v1/projects/prj-one/repos", gitReposUserMaint, `{"repo_id":"rpo-beta-1"}`)
		// The domain re-verifies project.workspace_id = repo.workspace_id;
		// the foreign repo is reported as not found (existence is not
		// revealed across tenants, matching ResolveWorkspace/GetProjectFor).
		gitReposError(t, rec, http.StatusNotFound, "not_found")
		missing := fx.do(t, http.MethodPost, "/api/v1/projects/prj-one/repos", gitReposUserMaint, `{"repo_id":"rpo-does-not-exist"}`)
		gitReposError(t, missing, http.StatusNotFound, "not_found")
		if rec.Body.String() != missing.Body.String() {
			t.Errorf("cross-workspace and missing-repo responses differ; existence oracle: foreign=%s missing=%s", rec.Body.String(), missing.Body.String())
		}
		own := fx.do(t, http.MethodGet, "/api/v1/projects/prj-one/repos", gitReposUserMaint, "")
		gitReposStatus(t, own, http.StatusOK)
		if entries := gitReposList(t, own); len(entries) != 0 {
			t.Errorf("links after cross-workspace POST = %d, want 0", len(entries))
		}
	})

	t.Run("beta repos are invisible in alpha listings and options", func(t *testing.T) {
		reg := fx.do(t, http.MethodGet, "/api/v1/workspaces/ws-alpha/repos", gitReposUserWSAdmin, "")
		gitReposStatus(t, reg, http.StatusOK)
		if gitReposHas(t, gitReposList(t, reg), "rpo-beta-1") {
			t.Error("ws-alpha registry includes a ws-beta repo")
		}
		opts := fx.do(t, http.MethodGet, "/api/v1/projects/prj-one/repos/options", gitReposUserMaint, "")
		gitReposStatus(t, opts, http.StatusOK)
		if gitReposHas(t, gitReposList(t, opts), "rpo-beta-1") {
			t.Error("prj-one options include a ws-beta repo")
		}
	})

	t.Run("beta admin sees only beta repos", func(t *testing.T) {
		rec := fx.do(t, http.MethodGet, "/api/v1/projects/prj-beta/repos/options", gitReposUserForeign, "")
		gitReposStatus(t, rec, http.StatusOK)
		entries := gitReposList(t, rec)
		if len(entries) != 1 || entries[0]["id"] != "rpo-beta-1" {
			t.Errorf("prj-beta options = %+v, want only rpo-beta-1", entries)
		}
	})

	t.Run("foreign admin cannot patch an alpha repo", func(t *testing.T) {
		rec := fx.do(t, http.MethodPatch, "/api/v1/repos/rpo-alpha-1", gitReposUserForeign,
			`{"base_url":"https://evil.example.com"}`)
		gitReposError(t, rec, http.StatusNotFound, "not_found")
		missing := fx.do(t, http.MethodPatch, "/api/v1/repos/rpo-does-not-exist", gitReposUserForeign,
			`{"base_url":"https://evil.example.com"}`)
		gitReposError(t, missing, http.StatusNotFound, "not_found")
		if rec.Body.String() != missing.Body.String() {
			t.Errorf("foreign and missing repo responses differ; existence oracle: foreign=%s missing=%s", rec.Body.String(), missing.Body.String())
		}
		get := fx.do(t, http.MethodGet, "/api/v1/repos/rpo-alpha-1", gitReposUserWSAdmin, "")
		gitReposStatus(t, get, http.StatusOK)
		if got := gitReposStr(t, gitReposRepoObj(t, get), "base_url"); got != "https://git.alpha.example.com" {
			t.Errorf("base_url = %q after foreign PATCH, want unchanged", got)
		}
	})

	t.Run("foreign admin cannot delete an alpha repo", func(t *testing.T) {
		rec := fx.do(t, http.MethodDelete, "/api/v1/repos/rpo-alpha-1", gitReposUserForeign, "")
		gitReposError(t, rec, http.StatusNotFound, "not_found")
		get := fx.do(t, http.MethodGet, "/api/v1/repos/rpo-alpha-1", gitReposUserWSAdmin, "")
		gitReposStatus(t, get, http.StatusOK) // still there
	})

	t.Run("foreign admin manages own workspace (control)", func(t *testing.T) {
		// Proves the 404s above are tenant isolation, not a broken token.
		rec := fx.do(t, http.MethodPost, "/api/v1/workspaces/ws-beta/repos", gitReposUserForeign,
			`{"provider":"gitea","base_url":"https://git.beta.example.com","owner":"beta","name":"warm","token":"glpat-beta-warm"}`)
		gitReposStatus(t, rec, http.StatusCreated)
		gitReposAssertNoBlobKeys(t, rec)
		doc := gitReposDoc(t, rec)
		if got, _ := doc["token"].(string); got != "glpat-beta-warm" {
			t.Errorf("beta create token = %q, want the shown-once plaintext", got)
		}
	})
}

// TestGitRepoLinkedDeleteConflict pins DeleteRepo: a repo still linked to a
// project cannot be deleted (409 — unlink explicitly first); after the
// unlink the delete succeeds. An unlinked repo deletes directly.
func TestGitRepoLinkedDeleteConflict(t *testing.T) {
	fx := newGitReposPGFixture(t)

	t.Run("unlinked repo deletes directly", func(t *testing.T) {
		rec := fx.do(t, http.MethodDelete, "/api/v1/repos/rpo-alpha-2", gitReposUserWSAdmin, "")
		gitReposAssertOK(t, rec)
		get := fx.do(t, http.MethodGet, "/api/v1/repos/rpo-alpha-2", gitReposUserWSAdmin, "")
		gitReposError(t, get, http.StatusNotFound, "not_found")
	})

	t.Run("linked repo cannot be deleted", func(t *testing.T) {
		link := fx.do(t, http.MethodPost, "/api/v1/projects/prj-one/repos", gitReposUserMaint, `{"repo_id":"rpo-alpha-1"}`)
		gitReposAssertLinkCreated(t, link, "rpo-alpha-1")

		rec := fx.do(t, http.MethodDelete, "/api/v1/repos/rpo-alpha-1", gitReposUserWSAdmin, "")
		gitReposError(t, rec, http.StatusConflict, "conflict")

		// Repo and link are both intact after the refusal.
		get := fx.do(t, http.MethodGet, "/api/v1/repos/rpo-alpha-1", gitReposUserWSAdmin, "")
		gitReposStatus(t, get, http.StatusOK)
		links := fx.do(t, http.MethodGet, "/api/v1/projects/prj-one/repos", gitReposUserMaint, "")
		gitReposStatus(t, links, http.StatusOK)
		if !gitReposHas(t, gitReposList(t, links), "rpo-alpha-1") {
			t.Error("link disappeared after the refused DELETE")
		}
	})

	t.Run("delete succeeds after explicit unlink", func(t *testing.T) {
		unlink := fx.do(t, http.MethodDelete, "/api/v1/projects/prj-one/repos/rpo-alpha-1", gitReposUserMaint, "")
		gitReposAssertOK(t, unlink)

		rec := fx.do(t, http.MethodDelete, "/api/v1/repos/rpo-alpha-1", gitReposUserWSAdmin, "")
		gitReposAssertOK(t, rec)
		get := fx.do(t, http.MethodGet, "/api/v1/repos/rpo-alpha-1", gitReposUserWSAdmin, "")
		gitReposError(t, get, http.StatusNotFound, "not_found")
	})
}

// TestGitRepoLegacyProjectPatchRefusal pins the legacy compatibility rule:
// project.repo_url / project.repo_provider stay patchable while the project
// has no repo links (historic smoke behavior), and are refused (409,
// actionable error) once links exist — the executable links live exclusively
// in project_repo. Non-repo fields (name, visibility) keep working either
// way, a mixed repo+non-repo PATCH is refused atomically (nothing applies),
// and clearing repo_url with "" is refused like setting it.
func TestGitRepoLegacyProjectPatchRefusal(t *testing.T) {
	fx := newGitReposPGFixture(t)

	t.Run("legacy repo fields still patchable without links", func(t *testing.T) {
		rec := fx.do(t, http.MethodPatch, "/api/v1/projects/prj-two", gitReposUserMaint,
			`{"repo_url":"https://legacy.example.com/acme/two","repo_provider":"gitea"}`)
		gitReposStatus(t, rec, http.StatusOK)
		get := fx.do(t, http.MethodGet, "/api/v1/projects/prj-two", gitReposUserMaint, "")
		gitReposStatus(t, get, http.StatusOK)
		p := gitReposProjectObj(t, get)
		if got := gitReposStr(t, p, "repo_url"); got != "https://legacy.example.com/acme/two" {
			t.Errorf("repo_url = %q, want the legacy value (no links on prj-two)", got)
		}
		if got := gitReposStr(t, p, "repo_provider"); got != "gitea" {
			t.Errorf("repo_provider = %q, want %q", got, "gitea")
		}
	})

	// Create links on prj-one so the legacy refusal applies there.
	link := fx.do(t, http.MethodPost, "/api/v1/projects/prj-one/repos", gitReposUserMaint, `{"repo_id":"rpo-alpha-1"}`)
	gitReposAssertLinkCreated(t, link, "rpo-alpha-1")

	t.Run("legacy repo_url refused while links exist", func(t *testing.T) {
		rec := fx.do(t, http.MethodPatch, "/api/v1/projects/prj-one", gitReposUserMaint,
			`{"repo_url":"https://legacy.example.com/acme/atlas"}`)
		gitReposError(t, rec, http.StatusConflict, "conflict")
		get := fx.do(t, http.MethodGet, "/api/v1/projects/prj-one", gitReposUserMaint, "")
		gitReposStatus(t, get, http.StatusOK)
		if v, ok := gitReposProjectObj(t, get)["repo_url"]; ok && v != nil {
			t.Errorf("repo_url = %v after refused legacy PATCH, want unset", v)
		}
	})

	t.Run("legacy repo_provider refused while links exist", func(t *testing.T) {
		rec := fx.do(t, http.MethodPatch, "/api/v1/projects/prj-one", gitReposUserMaint,
			`{"repo_provider":"github"}`)
		gitReposError(t, rec, http.StatusConflict, "conflict")
	})

	t.Run("clearing repo_url with empty string refused while links exist", func(t *testing.T) {
		// Clearing a legacy repo field is a repo-field PATCH like any other:
		// with links in place it must be refused, not silently applied.
		rec := fx.do(t, http.MethodPatch, "/api/v1/projects/prj-one", gitReposUserMaint, `{"repo_url":""}`)
		gitReposError(t, rec, http.StatusConflict, "conflict")
		get := fx.do(t, http.MethodGet, "/api/v1/projects/prj-one", gitReposUserMaint, "")
		gitReposStatus(t, get, http.StatusOK)
		if v, ok := gitReposProjectObj(t, get)["repo_url"]; ok && v != nil {
			t.Errorf("repo_url = %v after refused clear, want unset", v)
		}
	})

	t.Run("mixed repo and non-repo fields refused atomically", func(t *testing.T) {
		// The request mixes allowed fields (name, visibility) with a refused
		// one (repo_url): the whole PATCH must fail — no partial application.
		before := fx.do(t, http.MethodGet, "/api/v1/projects/prj-one", gitReposUserMaint, "")
		gitReposStatus(t, before, http.StatusOK)
		pb := gitReposProjectObj(t, before)
		nameBefore := gitReposStr(t, pb, "name")
		visBefore := gitReposStr(t, pb, "visibility")

		rec := fx.do(t, http.MethodPatch, "/api/v1/projects/prj-one", gitReposUserMaint,
			`{"name":"Mixed","visibility":"private","repo_url":"https://legacy.example.com/acme/atlas"}`)
		gitReposError(t, rec, http.StatusConflict, "conflict")

		after := fx.do(t, http.MethodGet, "/api/v1/projects/prj-one", gitReposUserMaint, "")
		gitReposStatus(t, after, http.StatusOK)
		pa := gitReposProjectObj(t, after)
		if got := gitReposStr(t, pa, "name"); got != nameBefore {
			t.Errorf("name = %q after atomically refused PATCH, want unchanged %q", got, nameBefore)
		}
		if got := gitReposStr(t, pa, "visibility"); got != visBefore {
			t.Errorf("visibility = %q after atomically refused PATCH, want unchanged %q", got, visBefore)
		}
	})

	t.Run("visibility still patchable with links", func(t *testing.T) {
		rec := fx.do(t, http.MethodPatch, "/api/v1/projects/prj-one", gitReposUserMaint, `{"visibility":"private"}`)
		gitReposStatus(t, rec, http.StatusOK)
		get := fx.do(t, http.MethodGet, "/api/v1/projects/prj-one", gitReposUserMaint, "")
		gitReposStatus(t, get, http.StatusOK)
		if got := gitReposStr(t, gitReposProjectObj(t, get), "visibility"); got != "private" {
			t.Errorf("visibility = %q, want %q (non-repo fields stay patchable with links)", got, "private")
		}
	})

	t.Run("non-repo fields still patchable with links", func(t *testing.T) {
		rec := fx.do(t, http.MethodPatch, "/api/v1/projects/prj-one", gitReposUserMaint, `{"name":"One renamed"}`)
		gitReposStatus(t, rec, http.StatusOK)
		get := fx.do(t, http.MethodGet, "/api/v1/projects/prj-one", gitReposUserMaint, "")
		gitReposStatus(t, get, http.StatusOK)
		if got := gitReposStr(t, gitReposProjectObj(t, get), "name"); got != "One renamed" {
			t.Errorf("name = %q, want %q (the refusal must be repo-field specific)", got, "name")
		}
	})
}
