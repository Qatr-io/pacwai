// Postgres-backed HTTP contract tests for the credentials/PAT WRITE-ONLY
// slice (spec: "credentials/PAT write-only — prerequisite slice").
//
// Contract pinned here (public HTTP surface only):
//
//   - POST /api/v1/pats is an authenticated 409-only stub: after
//     authentication it refuses creation BEFORE any body decoding or
//     validation, unconditionally returning 409 with code "conflict" and the
//     stable message for a valid, empty, malformed or unknown-field body.
//     It never inserts a pat row and never generates or returns a token.
//     An unauthenticated call is 401, never the 409 stub.
//   - Existing PATs survive the creation disablement: a SQL-fixture PAT
//     (sha256 hash of a known plaintext inserted directly) is still resolved
//     by the auth middleware (LookupPAT), listed as metadata only
//     (GET /pats), and revoked (DELETE /pats/{id} → row gone, Bearer dead).
//   - POST /api/v1/me/secrets, POST /api/v1/workspaces/{ref}/repos,
//     PATCH /api/v1/repos/{id} (rotation) and
//     PUT /api/v1/projects/{id}/repos/{repoId}/token keep accepting the
//     token in the REQUEST (the request token field is preserved: the stored
//     blob decrypts back to the submitted plaintext) but respond with the
//     exact top-level metadata key sets only — {"secret"}, {"repo"}, {"repo"}
//     and {"project_repo"}: no "token" key anywhere in the document, no
//     submitted plaintext, and no stored ciphertext (the DB blob is queried
//     and its hex/base64 encodings are checked absent from the response).
//
// These tests are OPT-IN: they skip unless PACWAI_TEST_DB_URL points at the
// disposable test database, e.g.
//
//	PACWAI_TEST_DB_URL='postgres://pacwai:pacwai@127.0.0.1:55432/pacwai_m3_test?sslmode=disable' \
//	    go test ./internal/api/ -run 'TestCreatePAT|TestExistingPAT|TestWriteOnly' -p=1 -v
//
// Fixture design mirrors instance_session_storage_pg_test.go /
// git_repos_pg_test.go: every test gets its own freshly migrated, uniquely
// named schema (search_path isolated, dropped CASCADE on cleanup) inside the
// DSN database and a fully wired production stack (real org/domain services,
// real session-JWT auth, production chi router). The application database is
// never touched.
package api

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Qatr-io/pacwai/internal/auth"
	"github.com/Qatr-io/pacwai/internal/config"
	"github.com/Qatr-io/pacwai/internal/crypto"
	"github.com/Qatr-io/pacwai/internal/domain"
	"github.com/Qatr-io/pacwai/internal/migrate"
	"github.com/Qatr-io/pacwai/internal/org"
)

// woTestSecret is a fake instance secret: it signs the test session JWTs and
// derives the AES key for the domain service (>= 32 chars, as
// crypto.KeyFromSecret requires).
const woTestSecret = "pacwai-api-write-only-pg-test-secret-key-0123456789"

const (
	woUser      = "usr-wo-admin"
	woWorkspace = "ws-wo"
	woProject   = "prj-wo"
)

// woPatCreationMessage is the stable 409 message the PAT-creation stub must
// return for every body shape (spec: creation disabled, existing tokens
// remain valid, provisioning handled out of band).
const woPatCreationMessage = "PAT creation is disabled; existing tokens remain valid and provisioning is handled out of band"

// woRequireTestDatabase rejects any database other than the disposable
// migration-test database (same guard as the instance-settings suite): the
// write-only contract is never exercised against the live application DB.
func woRequireTestDatabase(t *testing.T) {
	t.Helper()
	dsn := os.Getenv("PACWAI_TEST_DB_URL")
	if dsn == "" {
		t.Skip("PACWAI_TEST_DB_URL not set; skipping Postgres-backed write-only HTTP tests")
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

// woPGFixture is a fully wired API stack on an isolated, migrated Postgres
// schema: real org/domain services, real session-JWT authentication, and the
// production chi router from Handler.Routes().
type woPGFixture struct {
	pool   *pgxpool.Pool
	dom    *domain.Service
	router http.Handler
	tokens map[string]string // user ID -> login session JWT
}

func newWriteOnlyPGFixture(t *testing.T) *woPGFixture {
	t.Helper()
	woRequireTestDatabase(t)
	ctx := context.Background()
	dsn := os.Getenv("PACWAI_TEST_DB_URL")

	schema := fmt.Sprintf("apiwo_%d_%d", os.Getpid(), time.Now().UnixNano())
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
	seedWriteOnlyPGFixtures(ctx, t, pool)

	// Wire the stack exactly like cmd/pacwai/main.go, so the tests exercise
	// the production middleware chain (auth -> loadActor -> routes).
	orgSvc := org.New(pool)
	dom, err := domain.New(pool, woTestSecret)
	if err != nil {
		t.Fatalf("build domain service: %v", err)
	}
	sessions := auth.NewSessions(woTestSecret, time.Hour)
	authenticator := auth.NewAuthenticator(sessions, orgSvc.LookupPAT)
	handler := New(pool, orgSvc, dom, authenticator, sessions, &config.Config{SecretKey: woTestSecret})

	fx := &woPGFixture{pool: pool, dom: dom, router: handler.Routes(), tokens: map[string]string{}}
	tok, _, err := sessions.Issue(woUser)
	if err != nil {
		t.Fatalf("issue session for %s: %v", woUser, err)
	}
	fx.tokens[woUser] = tok
	return fx
}

func seedWriteOnlyPGFixtures(ctx context.Context, t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	const stmts = `
	INSERT INTO users (id, email, password_hash, display_name, org_role) VALUES
		('usr-wo-admin', 'admin@write-only.test', 'not-a-real-hash', 'Wendy', 'member');
	INSERT INTO workspace (id, slug, name) VALUES
		('ws-wo', 'ws-wo', 'Write Only');
	INSERT INTO workspace_member (workspace_id, user_id, role) VALUES
		('ws-wo', 'usr-wo-admin', 'admin');
	INSERT INTO team (id, workspace_id, slug, name) VALUES
		('team-wo', 'ws-wo', 'team-wo', 'WO Team');
	INSERT INTO project (id, workspace_id, team_id, name, slug, visibility, created_by) VALUES
		('prj-wo', 'ws-wo', 'team-wo', 'Wo', 'prj-wo', 'workspace', 'usr-wo-admin');
	INSERT INTO project_member (project_id, user_id, role) VALUES
		('prj-wo', 'usr-wo-admin', 'maintainer');
	`
	if _, err := pool.Exec(ctx, stmts); err != nil {
		t.Fatalf("seed write-only test fixtures: %v", err)
	}
}

// do issues a request against the production router as the given user,
// authenticated with that user's real login session JWT. An empty body sends
// no body and no Content-Type (the "empty body" wire shape).
func (fx *woPGFixture) do(t *testing.T, method, path, user, body string) *httptest.ResponseRecorder {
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

// ---------- response assertion helpers ----------

func woStatus(t *testing.T, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, want, rec.Body.String())
	}
}

func woDoc(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode JSON body: %v (raw: %s)", err, rec.Body.String())
	}
	return doc
}

// woAssertError pins the wire contract of a rejected request: status plus the
// {"error":{"code":...,"message":...}} envelope with the EXACT code and
// message (the PAT stub's message is contractually stable).
func woAssertError(t *testing.T, rec *httptest.ResponseRecorder, status int, code, message string) {
	t.Helper()
	woStatus(t, rec, status)
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("status %d but no JSON error envelope (raw: %s)", status, rec.Body.String())
	}
	if body.Error.Code != code {
		t.Errorf("error code = %q, want %q", body.Error.Code, code)
	}
	if body.Error.Message != message {
		t.Errorf("error message = %q, want %q", body.Error.Message, message)
	}
}

// woExactTopLevelKeys pins the exact top-level key set of a response
// document: the write-only contract allows the metadata key and NOTHING else
// (no "token" companion key, no extra envelope fields).
func woExactTopLevelKeys(t *testing.T, doc map[string]any, want ...string) {
	t.Helper()
	got := make([]string, 0, len(doc))
	for k := range doc {
		got = append(got, k)
	}
	sort.Strings(got)
	wantSorted := append([]string(nil), want...)
	sort.Strings(wantSorted)
	if !reflect.DeepEqual(got, wantSorted) {
		t.Errorf("top-level keys = %v, want exactly %v", got, wantSorted)
	}
}

// woAssertNoKeyDeep walks the response JSON and fails when any forbidden key
// appears anywhere in the document (top level or nested). Metadata flags
// (token_set, token_access, override_token_set) are NOT forbidden — only the
// exact keys listed.
func woAssertNoKeyDeep(t *testing.T, rec *httptest.ResponseRecorder, forbidden ...string) {
	t.Helper()
	var doc any
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode JSON body: %v (raw: %s)", err, rec.Body.String())
	}
	bad := make(map[string]bool, len(forbidden))
	for _, k := range forbidden {
		bad[k] = true
	}
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch tv := v.(type) {
		case map[string]any:
			for k, child := range tv {
				if bad[k] {
					t.Errorf("response key %q at %s must not appear (write-only contract)", k, path)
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

// woAssertBodyOmits fails when the raw response body contains any forbidden
// substring (submitted plaintext, "pac_" token material, ciphertext
// encodings).
func woAssertBodyOmits(t *testing.T, rec *httptest.ResponseRecorder, forbidden ...string) {
	t.Helper()
	raw := rec.Body.String()
	for _, f := range forbidden {
		if f != "" && strings.Contains(raw, f) {
			t.Errorf("response body contains forbidden value %q", f)
		}
	}
}

// ---------- database assertion helpers ----------

func woPatCount(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM pat`).Scan(&n); err != nil {
		t.Fatalf("count pat rows: %v", err)
	}
	return n
}

func woUserSecretBlob(t *testing.T, pool *pgxpool.Pool, userID, kind string) []byte {
	t.Helper()
	var blob []byte
	err := pool.QueryRow(context.Background(),
		`SELECT token_encrypted FROM user_secret WHERE user_id=$1 AND kind=$2`, userID, kind).Scan(&blob)
	if err != nil {
		t.Fatalf("read user_secret blob for (%s,%s): %v", userID, kind, err)
	}
	if len(blob) == 0 {
		t.Fatalf("user_secret blob for (%s,%s) is empty — the request token was not stored", userID, kind)
	}
	return blob
}

func woRepoBlob(t *testing.T, pool *pgxpool.Pool, repoID string) []byte {
	t.Helper()
	var blob []byte
	err := pool.QueryRow(context.Background(),
		`SELECT secrets_encrypted FROM repo WHERE id=$1`, repoID).Scan(&blob)
	if err != nil {
		t.Fatalf("read repo blob for %s: %v", repoID, err)
	}
	if len(blob) == 0 {
		t.Fatalf("repo blob for %s is empty — the request token was not stored", repoID)
	}
	return blob
}

func woProjectRepoBlob(t *testing.T, pool *pgxpool.Pool, projectID, repoID string) []byte {
	t.Helper()
	var blob []byte
	err := pool.QueryRow(context.Background(),
		`SELECT token_encrypted FROM project_repo WHERE project_id=$1 AND repo_id=$2`,
		projectID, repoID).Scan(&blob)
	if err != nil {
		t.Fatalf("read project_repo blob for (%s,%s): %v", projectID, repoID, err)
	}
	if len(blob) == 0 {
		t.Fatalf("project_repo blob for (%s,%s) is empty — the request token was not stored", projectID, repoID)
	}
	return blob
}

// woAssertBlobAbsentFromResponse proves the stored ciphertext never leaves
// the domain: neither the raw hex nor the base64 encoding of the queried DB
// blob appears in the response body.
func woAssertBlobAbsentFromResponse(t *testing.T, rec *httptest.ResponseRecorder, blob []byte) {
	t.Helper()
	woAssertBodyOmits(t, rec, hex.EncodeToString(blob), base64.StdEncoding.EncodeToString(blob))
}

// woAssertBlobDecryptsTo proves the request token field is preserved: the
// stored blob decrypts (AES-256-GCM under the key derived from the test
// secret, exactly as domain.New does) back to the submitted plaintext.
func woAssertBlobDecryptsTo(t *testing.T, blob []byte, want string) {
	t.Helper()
	key, err := crypto.KeyFromSecret(woTestSecret)
	if err != nil {
		t.Fatalf("derive test key: %v", err)
	}
	got, err := crypto.Decrypt(key, blob)
	if err != nil {
		t.Fatalf("decrypt stored blob: %v", err)
	}
	if got != want {
		t.Errorf("stored credential decrypts to %q, want the submitted token %q", got, want)
	}
}

// ---------- path 1: POST /pats is an authenticated 409-only stub ----------

// TestCreatePATDisabledStubAPI pins the disabled PAT-creation contract: for
// an authenticated caller, every body shape — valid, empty, malformed,
// unknown-field — gets the SAME unconditional 409 (code "conflict", stable
// message) BEFORE any body decoding or validation, with no pat row inserted
// and no token generated or returned.
func TestCreatePATDisabledStubAPI(t *testing.T) {
	fx := newWriteOnlyPGFixture(t)
	const path = "/api/v1/pats"

	if n := woPatCount(t, fx.pool); n != 0 {
		t.Fatalf("fresh fixture has %d pat rows, want 0", n)
	}

	cases := []struct {
		name string
		body string
	}{
		{name: "valid body", body: `{"name":"ci-runner","expires_in_days":30}`},
		{name: "empty body", body: ""},
		{name: "malformed body", body: `{"name":`},
		{name: "unknown field", body: `{"name":"ci-runner","surprise":true}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := woPatCount(t, fx.pool)
			rec := fx.do(t, http.MethodPost, path, woUser, tc.body)
			woAssertError(t, rec, http.StatusConflict, "conflict", woPatCreationMessage)
			// No token material is ever generated or echoed by the stub.
			woAssertNoKeyDeep(t, rec, "token")
			woAssertBodyOmits(t, rec, auth.PATPrefix)
			if after := woPatCount(t, fx.pool); after != before {
				t.Errorf("pat rows after rejected creation = %d, want unchanged %d (no row inserted)", after, before)
			}
		})
	}
}

// TestCreatePATRequiresAuthenticationAPI pins the stub ordering: the 409 is
// an AUTHENTICATED response — a caller without valid credentials gets 401,
// never the 409 stub, and nothing is inserted.
func TestCreatePATRequiresAuthenticationAPI(t *testing.T) {
	fx := newWriteOnlyPGFixture(t)
	const path = "/api/v1/pats"

	// No credential at all.
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"name":"x"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	fx.router.ServeHTTP(rec, req)
	woStatus(t, rec, http.StatusUnauthorized)

	// Unknown PAT Bearer (hash lookup misses).
	req = httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"name":"x"}`))
	req.Header.Set("Authorization", "Bearer "+auth.PATPrefix+"deadbeef")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	fx.router.ServeHTTP(rec, req)
	woStatus(t, rec, http.StatusUnauthorized)

	if n := woPatCount(t, fx.pool); n != 0 {
		t.Errorf("pat rows after unauthenticated attempts = %d, want 0", n)
	}
}

// TestExistingPATLookupAndRevokeStillWorkAPI pins the non-regression side of
// the disablement: an existing PAT provisioned via SQL fixture (the
// out-of-band provisioning shape) is still resolved by LookupPAT through the
// auth middleware, listed as metadata only, and revoked by DeletePAT — after
// which the Bearer token no longer authenticates.
func TestExistingPATLookupAndRevokeStillWorkAPI(t *testing.T) {
	fx := newWriteOnlyPGFixture(t)

	// SQL fixture: insert the sha256 hash of a known plaintext for the
	// seeded user (house pattern for PAT fixtures; the API can no longer
	// create PATs, so the row must be staged directly).
	plaintext, hash, err := auth.GeneratePAT()
	if err != nil {
		t.Fatalf("GeneratePAT: %v", err)
	}
	if _, err := fx.pool.Exec(context.Background(), `
		INSERT INTO pat (id, user_id, name, token_hash) VALUES ('pat-wo-legacy', $1, 'legacy-cli', $2)`,
		woUser, hash); err != nil {
		t.Fatalf("seed pat row: %v", err)
	}

	// LookupPAT still resolves the token through the production auth chain.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	req.Header.Set("Authorization", "Bearer "+plaintext)
	rec := httptest.NewRecorder()
	fx.router.ServeHTTP(rec, req)
	woStatus(t, rec, http.StatusOK)

	// The PAT is listable as metadata only — never the hash, never a token.
	rec = fx.do(t, http.MethodGet, "/api/v1/pats", woUser, "")
	woStatus(t, rec, http.StatusOK)
	doc := woDoc(t, rec)
	pats, _ := doc["pats"].([]any)
	if len(pats) != 1 {
		t.Fatalf("pats = %v, want exactly one legacy PAT", doc["pats"])
	}
	entry, _ := pats[0].(map[string]any)
	if entry == nil || entry["id"] != "pat-wo-legacy" || entry["name"] != "legacy-cli" {
		t.Errorf("listed pat = %v, want the legacy fixture row", pats[0])
	}
	woAssertNoKeyDeep(t, rec, "token", "token_hash")

	// DeletePAT still revokes: 200, the row is gone, and the Bearer token
	// no longer authenticates.
	rec = fx.do(t, http.MethodDelete, "/api/v1/pats/pat-wo-legacy", woUser, "")
	woStatus(t, rec, http.StatusOK)
	if n := woPatCount(t, fx.pool); n != 0 {
		t.Errorf("pat rows after revoke = %d, want 0", n)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	req.Header.Set("Authorization", "Bearer "+plaintext)
	rec = httptest.NewRecorder()
	fx.router.ServeHTTP(rec, req)
	woStatus(t, rec, http.StatusUnauthorized)
}

// ---------- path 2: POST /me/secrets responds with metadata only ----------

func TestWriteOnlyCreateMySecretAPI(t *testing.T) {
	fx := newWriteOnlyPGFixture(t)
	const (
		path  = "/api/v1/me/secrets"
		token = "wo-git-secret-token-0001"
	)

	rec := fx.do(t, http.MethodPost, path, woUser, fmt.Sprintf(`{"kind":"git","token":%q}`, token))
	woStatus(t, rec, http.StatusCreated)

	doc := woDoc(t, rec)
	woExactTopLevelKeys(t, doc, "secret")
	woAssertNoKeyDeep(t, rec, "token")
	woAssertBodyOmits(t, rec, token)

	secret, _ := doc["secret"].(map[string]any)
	if secret == nil {
		t.Fatalf("response has no secret object (raw: %s)", rec.Body.String())
	}
	if got := secret["kind"]; got != "git" {
		t.Errorf("secret.kind = %v, want git", got)
	}

	// The request token field is preserved: stored AES-256-GCM encrypted,
	// decrypting back to the submitted plaintext — and the stored ciphertext
	// (queried from user_secret) never appears in the response.
	blob := woUserSecretBlob(t, fx.pool, woUser, "git")
	woAssertBlobDecryptsTo(t, blob, token)
	woAssertBlobAbsentFromResponse(t, rec, blob)
}

// ---------- path 3: POST /workspaces/{ref}/repos responds with metadata only ----------

func TestWriteOnlyCreateWSRepoAPI(t *testing.T) {
	fx := newWriteOnlyPGFixture(t)
	const (
		path  = "/api/v1/workspaces/" + woWorkspace + "/repos"
		token = "wo-ws-repo-token-0001"
	)

	rec := fx.do(t, http.MethodPost, path, woUser, fmt.Sprintf(
		`{"provider":"gitea","base_url":"https://git.wo.example.com","owner":"acme","name":"wo-repo","token":%q}`, token))
	woStatus(t, rec, http.StatusCreated)

	doc := woDoc(t, rec)
	woExactTopLevelKeys(t, doc, "repo")
	woAssertNoKeyDeep(t, rec, "token")
	woAssertBodyOmits(t, rec, token)

	repo, _ := doc["repo"].(map[string]any)
	if repo == nil {
		t.Fatalf("response has no repo object (raw: %s)", rec.Body.String())
	}
	if got := repo["token_set"]; got != true {
		t.Errorf("repo.token_set = %v, want true", got)
	}
	repoID, _ := repo["id"].(string)
	if repoID == "" {
		t.Fatal("created repo has no id")
	}

	// The request token field is preserved (stored encrypted, decrypts to
	// the submitted value); the stored ciphertext never leaves the domain.
	blob := woRepoBlob(t, fx.pool, repoID)
	woAssertBlobDecryptsTo(t, blob, token)
	woAssertBlobAbsentFromResponse(t, rec, blob)
}

// ---------- path 4: PATCH /repos/{id} rotation responds with metadata only ----------

func TestWriteOnlyPatchRepoRotationAPI(t *testing.T) {
	fx := newWriteOnlyPGFixture(t)
	ctx := context.Background()

	// Stage a repo with an initial credential through the domain: this test
	// pins the ROTATION response only, not the creation response.
	repo, err := fx.dom.CreateRepoWithAccess(ctx, woWorkspace, "gitea",
		"https://git.wo.example.com", "acme", "wo-rotate-repo", "wo-initial-ws-token", "read", woUser)
	if err != nil {
		t.Fatalf("CreateRepoWithAccess: %v", err)
	}
	const rotated = "wo-rotated-ws-token-0002"

	rec := fx.do(t, http.MethodPatch, "/api/v1/repos/"+repo.ID, woUser,
		fmt.Sprintf(`{"token":%q}`, rotated))
	woStatus(t, rec, http.StatusOK)

	doc := woDoc(t, rec)
	woExactTopLevelKeys(t, doc, "repo") // no "token" key, even on rotation
	woAssertNoKeyDeep(t, rec, "token")
	woAssertBodyOmits(t, rec, rotated, "wo-initial-ws-token")

	// The rotation is persisted: the stored blob decrypts to the NEW token
	// and the stored ciphertext never appears in the response.
	blob := woRepoBlob(t, fx.pool, repo.ID)
	woAssertBlobDecryptsTo(t, blob, rotated)
	woAssertBlobAbsentFromResponse(t, rec, blob)
}

// ---------- path 5: PUT /projects/{id}/repos/{repoId}/token metadata only ----------

func TestWriteOnlySetProjectRepoTokenAPI(t *testing.T) {
	fx := newWriteOnlyPGFixture(t)
	ctx := context.Background()

	repo, err := fx.dom.CreateRepoWithAccess(ctx, woWorkspace, "gitea",
		"https://git.wo.example.com", "acme", "wo-link-repo", "wo-link-ws-token", "read", woUser)
	if err != nil {
		t.Fatalf("CreateRepoWithAccess: %v", err)
	}
	if err := fx.dom.LinkProjectRepo(ctx, woProject, repo.ID); err != nil {
		t.Fatalf("LinkProjectRepo: %v", err)
	}
	const override = "wo-project-override-token-0003"

	rec := fx.do(t, http.MethodPut, "/api/v1/projects/"+woProject+"/repos/"+repo.ID+"/token", woUser,
		fmt.Sprintf(`{"token":%q,"token_access":"read_write"}`, override))
	woStatus(t, rec, http.StatusOK)

	doc := woDoc(t, rec)
	woExactTopLevelKeys(t, doc, "project_repo")
	woAssertNoKeyDeep(t, rec, "token")
	woAssertBodyOmits(t, rec, override)

	pr, _ := doc["project_repo"].(map[string]any)
	if pr == nil {
		t.Fatalf("response has no project_repo object (raw: %s)", rec.Body.String())
	}
	if got := pr["override_token_set"]; got != true {
		t.Errorf("project_repo.override_token_set = %v, want true", got)
	}
	if got := pr["source"]; got != "project" {
		t.Errorf("project_repo.source = %v, want project", got)
	}
	if got := pr["override_token_access"]; got != "read_write" {
		t.Errorf("project_repo.override_token_access = %v, want read_write", got)
	}

	// The request token field is preserved (stored encrypted in
	// project_repo.token_encrypted, decrypts to the submitted value); the
	// stored ciphertext never appears in the response.
	blob := woProjectRepoBlob(t, fx.pool, woProject, repo.ID)
	woAssertBlobDecryptsTo(t, blob, override)
	woAssertBlobAbsentFromResponse(t, rec, blob)
}
