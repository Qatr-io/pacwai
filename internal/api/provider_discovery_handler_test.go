// Contract tests for the model discovery HANDLER behind
// POST /api/v1/model-providers/{id}/models/discover
// (docs/provider-models-plan.md « Découverte dynamique des modèles »).
//
// These are OPT-IN Postgres/API tests: they skip unless PACWAI_TEST_DB_URL is
// set to a DSN for a disposable test database (never the application
// database), e.g.
//
//	PACWAI_TEST_DB_URL='postgres://pacwai:pacwai@127.0.0.1:55432/pacwai_m3_test?sslmode=disable' \
//	    go test ./internal/api/ -run TestDiscoverModelsHandler -p=1 -v
//
// The fixture mirrors providers_models_pg_test.go: every test gets its own
// freshly migrated, uniquely named schema (search_path = <schema>, public),
// seeded with real users/workspaces/projects and dropped with CASCADE. The
// upstream provider is a local httptest server; every key in this file is
// FAKE test material.
//
// Pinned contract (handler level, on the wire, through the production router):
//
//   - providerAccess enforcement: instance providers are invisible (404) to
//     non instance-admins; workspace providers need a workspace admin (403
//     otherwise); project providers need project maintainership; a provider in
//     another workspace or another user's personal provider is invisible
//     (404). Every denial fails closed: the upstream is never contacted.
//   - The request carries NO body and the credential context is derived from
//     the provider's local scope, never from query parameters: an instance
//     provider discovery ignores ?workspace/?project_id and its
//     workspace/project overrides (a personal override still applies); a
//     workspace provider uses the workspace override; a project provider uses
//     the project override.
//   - A cleared override or a keyless definition sends no Authorization
//     header at all.
//   - Success: exactly models/skipped/truncated on the wire plus
//     Cache-Control: no-store; never a key, key blob or provider metadata.
//   - Failures use the safe typed codes and statuses of the plan and never
//     echo the upstream body, upstream headers or the key:
//     503 discovery_disabled, 403 discovery_not_allowlisted,
//     422 invalid_provider_endpoint, 502 upstream_status / invalid_response,
//     504 discovery_timeout.
//
// The discovery CLIENT contract (target construction, redirects, 1 MiB cap,
// dedup/skipped, truncation) is pinned separately in
// provider_discovery_test.go; this file only pins the handler's HTTP surface.
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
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

// discoverPGWorkspaceBeta is a second workspace that none of the seeded token
// users belongs to: a provider created there is cross-tenant invisible.
const discoverPGWorkspaceBeta = "ws-beta"

// discoverPGFixture is a fully wired API stack on an isolated, migrated
// Postgres schema with the discovery configuration the test needs: real
// org/domain services, real session-JWT authentication, and the production
// chi router from Handler.Routes().
type discoverPGFixture struct {
	pool   *pgxpool.Pool
	dom    *domain.Service
	router http.Handler
	tokens map[string]string // user ID -> login session JWT
}

// newDiscoverHandlerConfig builds the handler config for discovery tests:
// discovery enabled with the given exact-URL allow-list, and the httptest
// loopback peer opted into the internal CIDR list (plain-HTTP loopback is
// only permitted when the operator explicitly allows the covering CIDR).
func newDiscoverHandlerConfig(allowlist []string) *config.Config {
	return &config.Config{
		SecretKey:                        putModelsPGTestSecret,
		ModelDiscoveryEnabled:            true,
		ModelDiscoveryAllowlist:          allowlist,
		ModelDiscoveryAllowInternalCIDRs: discoveryInternalCIDRs,
	}
}

// newDiscoverPGFixture builds the fixture; it skips the test when
// PACWAI_TEST_DB_URL is unset.
func newDiscoverPGFixture(t *testing.T, cfg *config.Config) *discoverPGFixture {
	t.Helper()
	dsn := os.Getenv("PACWAI_TEST_DB_URL")
	if dsn == "" {
		t.Skip("PACWAI_TEST_DB_URL not set; skipping Postgres-backed model discovery handler tests")
	}
	ctx := context.Background()

	schema := fmt.Sprintf("apidisc_%d_%d", os.Getpid(), time.Now().UnixNano())
	schemaSQL := pgx.Identifier{schema}.Sanitize()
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

	cfgPool, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse PACWAI_TEST_DB_URL: %v", err)
	}
	cfgPool.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET search_path TO "+searchPath)
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfgPool)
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
	// Reuse the committed provider-API seed (alice/bob/carol/dave, ws-alpha,
	// prj-one) and add the cross-tenant workspace.
	seedPutModelsPGFixtures(ctx, t, pool)
	if _, err := pool.Exec(ctx,
		`INSERT INTO workspace (id, slug, name) VALUES (`+"'"+discoverPGWorkspaceBeta+"'"+`, `+"'"+discoverPGWorkspaceBeta+"'"+`, 'Beta')`); err != nil {
		t.Fatalf("seed second workspace: %v", err)
	}

	// Wire the stack exactly like cmd/pacwai/main.go so the test exercises
	// the production middleware chain (session auth -> loadActor -> routes).
	orgSvc := org.New(pool)
	dom, err := domain.New(pool, putModelsPGTestSecret)
	if err != nil {
		t.Fatalf("build domain service: %v", err)
	}
	sessions := auth.NewSessions(putModelsPGTestSecret, time.Hour)
	authenticator := auth.NewAuthenticator(sessions, orgSvc.LookupPAT)
	handler := New(pool, orgSvc, dom, authenticator, sessions, cfg)

	fx := &discoverPGFixture{pool: pool, dom: dom, router: handler.Routes(), tokens: map[string]string{}}
	for _, user := range []string{apiPGUserAlice, apiPGUserBob, apiPGUserCarol, apiPGUserDave} {
		tok, _, err := sessions.Issue(user)
		if err != nil {
			t.Fatalf("issue session for %s: %v", user, err)
		}
		fx.tokens[user] = tok
	}
	return fx
}

// createDiscoverProvider creates a local provider definition in the given
// scope, pointing at baseURL with the given fake API key ("" = keyless).
func (fx *discoverPGFixture) createDiscoverProvider(t *testing.T, creator string, scope models.ProviderScope, slug, baseURL, apiKey string) *models.ModelProvider {
	t.Helper()
	p, err := fx.dom.CreateModelProviderInScope(context.Background(), scope, domain.CreateModelProviderInput{
		Name: slug, Slug: slug, BaseURL: baseURL, ProviderType: models.ProviderTypeOpenAICompatible, APIKey: apiKey,
	}, creator)
	if err != nil {
		t.Fatalf("create %s-scope provider %q: %v", scope.Name(), slug, err)
	}
	return p
}

// upsertDiscoverOverride stores (or clears) a key override for one definition
// at one scope. It is fixture setup: the domain call, not the HTTP surface.
func (fx *discoverPGFixture) upsertDiscoverOverride(t *testing.T, providerID string, scope models.ProviderScope, apiKey string, cleared bool) {
	t.Helper()
	var key *string
	if apiKey != "" {
		key = &apiKey
	}
	if _, err := fx.dom.UpsertModelProviderKeyOverride(context.Background(), providerID, scope, key, cleared); err != nil {
		t.Fatalf("upsert key override for %s: %v", providerID, err)
	}
}

// discoverModels issues POST /api/v1/model-providers/{id}/models/discover as
// the given user through the production router. The request deliberately
// carries NO body: the action takes no body, and a handler that requires one
// fails every test here.
func (fx *discoverPGFixture) discoverModels(t *testing.T, userID, providerID, rawQuery string) *httptest.ResponseRecorder {
	t.Helper()
	tok, ok := fx.tokens[userID]
	if !ok {
		t.Fatalf("no session token for user %q", userID)
	}
	target := "/api/v1/model-providers/" + providerID + "/models/discover"
	if rawQuery != "" {
		target += "?" + rawQuery
	}
	req := httptest.NewRequest(http.MethodPost, target, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	fx.router.ServeHTTP(rec, req)
	return rec
}

// ---------- fake upstream ----------

// discoveryAuthCapture is an httptest upstream handler that records every
// request's Authorization header and hit count, so tests can assert exactly
// which credential the handler decrypted and sent (or that it sent none).
type discoveryAuthCapture struct {
	mu    sync.Mutex
	auths []string
	hits  int
}

func (c *discoveryAuthCapture) handler(respond func(w http.ResponseWriter, r *http.Request)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.hits++
		c.auths = append(c.auths, r.Header.Get("Authorization"))
		c.mu.Unlock()
		respond(w, r)
	})
}

// snapshot returns the recorded Authorization headers and the hit count.
func (c *discoveryAuthCapture) snapshot() ([]string, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.auths))
	copy(out, c.auths)
	return out, c.hits
}

// discoverOKResponder answers a valid OpenAI-shaped models response.
func discoverOKResponder(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(discoveryJSONBody("gpt-5", "claude-sonnet-4-5")))
}

// newDiscoverUpstream starts a fake upstream on the capture and registers its
// shutdown with the test.
func newDiscoverUpstream(t *testing.T, cap *discoveryAuthCapture, respond func(w http.ResponseWriter, r *http.Request)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(cap.handler(respond))
	t.Cleanup(srv.Close)
	return srv
}

// ---------- response assertions ----------

// requireDiscoverStatus fails unless the response carries the wanted status.
func requireDiscoverStatus(t *testing.T, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("status = %d, want %d (body %q)", rec.Code, want, rec.Body.String())
	}
}

// decodeDiscoverError decodes the {"error":{"code":…}} envelope and returns
// the code.
func decodeDiscoverError(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var doc struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode error response %q: %v", rec.Body.String(), err)
	}
	if doc.Error.Code == "" {
		t.Fatalf("error response carries no error.code: %q", rec.Body.String())
	}
	return doc.Error.Code
}

// requireDiscoverSuccessShape pins the success wire contract: 200 with
// Cache-Control: no-store, a JSON body with EXACTLY the models/skipped/
// truncated keys, the given model IDs in order, skipped=0 and truncated=false.
// The exact-key assertion is also the no-key/no-blob guarantee: any provider
// metadata, key flag or blob field would be a fourth key.
func requireDiscoverSuccessShape(t *testing.T, rec *httptest.ResponseRecorder, wantModels []string) {
	t.Helper()
	requireDiscoverStatus(t, rec, http.StatusOK)
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode success body %q: %v", rec.Body.String(), err)
	}
	if len(doc) != 3 {
		t.Fatalf("success body = %s, want exactly the models/skipped/truncated keys", rec.Body.String())
	}
	for _, key := range []string{"models", "skipped", "truncated"} {
		if _, ok := doc[key]; !ok {
			t.Fatalf("success body = %s, missing key %q", rec.Body.String(), key)
		}
	}
	var gotModels []string
	if err := json.Unmarshal(doc["models"], &gotModels); err != nil {
		t.Fatalf("models field is not a JSON array of strings: %v", err)
	}
	if len(gotModels) != len(wantModels) {
		t.Fatalf("models = %#v, want %#v", gotModels, wantModels)
	}
	for i := range wantModels {
		if gotModels[i] != wantModels[i] {
			t.Fatalf("models = %#v, want %#v (upstream order preserved)", gotModels, wantModels)
		}
	}
	var skipped int
	if err := json.Unmarshal(doc["skipped"], &skipped); err != nil || skipped != 0 {
		t.Errorf("skipped = %v (%v), want 0", skipped, err)
	}
	var truncated bool
	if err := json.Unmarshal(doc["truncated"], &truncated); err != nil || truncated {
		t.Errorf("truncated = %v (%v), want false", truncated, err)
	}
}

// requireDiscoverBearerAuth fails unless the upstream saw exactly one request
// carrying Bearer <wantKey> — the handler's effective, decrypted credential.
func requireDiscoverBearerAuth(t *testing.T, cap *discoveryAuthCapture, wantKey string) {
	t.Helper()
	auths, hits := cap.snapshot()
	if hits != 1 {
		t.Fatalf("upstream hits = %d, want 1", hits)
	}
	if want := "Bearer " + wantKey; auths[0] != want {
		t.Errorf("upstream Authorization = %q, want %q (the effective decrypted key)", auths[0], want)
	}
}

// ---------- tests ----------

// TestDiscoverModelsHandlerSuccessContract pins the success path end to end:
// a bodyless POST as the instance admin discovers the instance provider and
// gets exactly models/skipped/truncated with Cache-Control: no-store, while
// the fake upstream received the definition's own decrypted key as a Bearer
// token and the response never contains key material.
func TestDiscoverModelsHandlerSuccessContract(t *testing.T) {
	cap := &discoveryAuthCapture{}
	srv := newDiscoverUpstream(t, cap, discoverOKResponder)
	fx := newDiscoverPGFixture(t, newDiscoverHandlerConfig([]string{srv.URL}))

	p := fx.createDiscoverProvider(t, apiPGUserAlice, models.ProviderScope{}, "disc-success", srv.URL, discoveryTestSecret)
	rec := fx.discoverModels(t, apiPGUserAlice, p.ID, "")

	requireDiscoverSuccessShape(t, rec, []string{"gpt-5", "claude-sonnet-4-5"})
	if strings.Contains(rec.Body.String(), discoveryTestSecret) {
		t.Errorf("success response leaks the API key: %q", rec.Body.String())
	}
	requireDiscoverBearerAuth(t, cap, discoveryTestSecret)
}

// TestDiscoverModelsHandlerInstanceProviderIgnoresWiderCredentialContexts
// pins the credential-context rule for instance providers: the context is
// {user} only, derived from the provider's local scope — never from query
// parameters. A workspace or project override of an instance provider must
// NOT be usable to discover it (the plan: « un override workspace ne peut pas
// servir à découvrir un provider instance »), even when the caller smuggles
// ?workspace=…&project_id=… into the request; a personal override, which
// lives in the {user} context, still applies.
func TestDiscoverModelsHandlerInstanceProviderIgnoresWiderCredentialContexts(t *testing.T) {
	const (
		ownKey  = "sk-fake-instance-own-key-111111"
		wsKey   = "sk-fake-ws-override-key-222222"
		prjKey  = "sk-fake-prj-override-key-333333"
		persKey = "sk-fake-personal-override-key-44444"
	)
	cap := &discoveryAuthCapture{}
	srv := newDiscoverUpstream(t, cap, discoverOKResponder)
	fx := newDiscoverPGFixture(t, newDiscoverHandlerConfig([]string{srv.URL}))

	// Instance provider with an own key plus workspace- and project-scope
	// overrides that a query-widened context would elect instead.
	inst := fx.createDiscoverProvider(t, apiPGUserAlice, models.ProviderScope{}, "disc-ctx-inst", srv.URL, ownKey)
	fx.upsertDiscoverOverride(t, inst.ID, models.ProviderScope{WorkspaceID: apiPGString(apiPGWorkspace)}, wsKey, false)
	fx.upsertDiscoverOverride(t, inst.ID, models.ProviderScope{ProjectID: apiPGString(apiPGProject)}, prjKey, false)

	rec := fx.discoverModels(t, apiPGUserAlice, inst.ID,
		"workspace="+apiPGWorkspace+"&project_id="+apiPGProject)
	requireDiscoverSuccessShape(t, rec, []string{"gpt-5", "claude-sonnet-4-5"})
	requireDiscoverBearerAuth(t, cap, ownKey) // query params and wider overrides ignored

	// A personal override remains applicable to an instance provider: it
	// lives in the {user} context the instance scope derives.
	pers := fx.createDiscoverProvider(t, apiPGUserAlice, models.ProviderScope{}, "disc-ctx-pers", srv.URL, "sk-fake-second-instance-own-key-555555")
	fx.upsertDiscoverOverride(t, pers.ID, models.ProviderScope{OwnerUserID: apiPGString(apiPGUserAlice)}, persKey, false)

	rec2 := fx.discoverModels(t, apiPGUserAlice, pers.ID, "")
	requireDiscoverSuccessShape(t, rec2, []string{"gpt-5", "claude-sonnet-4-5"})
	auths, hits := cap.snapshot()
	if hits != 2 {
		t.Fatalf("upstream hits = %d, want 2", hits)
	}
	if want := "Bearer " + persKey; auths[1] != want {
		t.Errorf("upstream Authorization = %q, want %q (the personal override applies)", auths[1], want)
	}
}

// TestDiscoverModelsHandlerWorkspaceProviderUsesWorkspaceOverride pins the
// workspace-scope rule: discovery of a workspace provider resolves the
// context {user, workspace} and sends the workspace override, never the
// definition's own key and never a project override (the context has no
// project), even when ?project_id=… is smuggled into the request.
func TestDiscoverModelsHandlerWorkspaceProviderUsesWorkspaceOverride(t *testing.T) {
	const (
		ownKey   = "sk-fake-ws-provider-own-key-666666"
		wsOvKey  = "sk-fake-ws-alpha-override-key-777777"
		prjOvKey = "sk-fake-prj-override-ignored-888888"
	)
	cap := &discoveryAuthCapture{}
	srv := newDiscoverUpstream(t, cap, discoverOKResponder)
	fx := newDiscoverPGFixture(t, newDiscoverHandlerConfig([]string{srv.URL}))

	ws := fx.createDiscoverProvider(t, apiPGUserAlice,
		models.ProviderScope{WorkspaceID: apiPGString(apiPGWorkspace)}, "disc-ws-ov", srv.URL, ownKey)
	fx.upsertDiscoverOverride(t, ws.ID, models.ProviderScope{WorkspaceID: apiPGString(apiPGWorkspace)}, wsOvKey, false)
	fx.upsertDiscoverOverride(t, ws.ID, models.ProviderScope{ProjectID: apiPGString(apiPGProject)}, prjOvKey, false)

	// dave is a ws-alpha admin (no instance role).
	rec := fx.discoverModels(t, apiPGUserDave, ws.ID, "project_id="+apiPGProject)
	requireDiscoverSuccessShape(t, rec, []string{"gpt-5", "claude-sonnet-4-5"})
	requireDiscoverBearerAuth(t, cap, wsOvKey)
}

// TestDiscoverModelsHandlerProjectProviderUsesProjectOverride pins the
// project-scope rule: discovery of a project provider resolves the context
// {user, workspace, project} and sends the project override.
func TestDiscoverModelsHandlerProjectProviderUsesProjectOverride(t *testing.T) {
	const (
		ownKey   = "sk-fake-prj-provider-own-key-999999"
		prjOvKey = "sk-fake-prj-one-override-key-101010"
	)
	cap := &discoveryAuthCapture{}
	srv := newDiscoverUpstream(t, cap, discoverOKResponder)
	fx := newDiscoverPGFixture(t, newDiscoverHandlerConfig([]string{srv.URL}))

	prj := fx.createDiscoverProvider(t, apiPGUserAlice,
		models.ProviderScope{ProjectID: apiPGString(apiPGProject)}, "disc-prj-ov", srv.URL, ownKey)
	fx.upsertDiscoverOverride(t, prj.ID, models.ProviderScope{ProjectID: apiPGString(apiPGProject)}, prjOvKey, false)

	// carol is the prj-one maintainer.
	rec := fx.discoverModels(t, apiPGUserCarol, prj.ID, "")
	requireDiscoverSuccessShape(t, rec, []string{"gpt-5", "claude-sonnet-4-5"})
	requireDiscoverBearerAuth(t, cap, prjOvKey)
}

// TestDiscoverModelsHandlerClearedAndKeylessSendNoAuth pins the credential-
// absence contract: a cleared override and a keyless definition are valid
// configurations that send NO Authorization header at all — never an empty
// or placeholder credential.
func TestDiscoverModelsHandlerClearedAndKeylessSendNoAuth(t *testing.T) {
	const ownKey = "sk-fake-cleared-provider-own-121212"
	cap := &discoveryAuthCapture{}
	srv := newDiscoverUpstream(t, cap, discoverOKResponder)
	fx := newDiscoverPGFixture(t, newDiscoverHandlerConfig([]string{srv.URL}))

	// Personal provider whose personal override explicitly clears the key.
	cleared := fx.createDiscoverProvider(t, apiPGUserAlice,
		models.ProviderScope{OwnerUserID: apiPGString(apiPGUserAlice)}, "disc-cleared", srv.URL, ownKey)
	fx.upsertDiscoverOverride(t, cleared.ID, models.ProviderScope{OwnerUserID: apiPGString(apiPGUserAlice)}, "", true)

	// Keyless instance provider: no own key, no override.
	keyless := fx.createDiscoverProvider(t, apiPGUserAlice, models.ProviderScope{}, "disc-keyless", srv.URL, "")

	requireDiscoverSuccessShape(t, fx.discoverModels(t, apiPGUserAlice, cleared.ID, ""),
		[]string{"gpt-5", "claude-sonnet-4-5"})
	requireDiscoverSuccessShape(t, fx.discoverModels(t, apiPGUserAlice, keyless.ID, ""),
		[]string{"gpt-5", "claude-sonnet-4-5"})

	auths, hits := cap.snapshot()
	if hits != 2 {
		t.Fatalf("upstream hits = %d, want 2", hits)
	}
	for i, got := range auths {
		if got != "" {
			t.Errorf("request %d sent Authorization = %q, want no credential (cleared/keyless)", i, got)
		}
	}
}

// TestDiscoverModelsHandlerProviderAccessMatrix pins providerAccess
// enforcement for the discovery action and, critically, that every denial
// fails closed BEFORE any egress: the fake upstream is never contacted.
func TestDiscoverModelsHandlerProviderAccessMatrix(t *testing.T) {
	cap := &discoveryAuthCapture{}
	srv := newDiscoverUpstream(t, cap, discoverOKResponder)
	fx := newDiscoverPGFixture(t, newDiscoverHandlerConfig([]string{srv.URL}))

	const anyKey = "sk-fake-acl-provider-key-131313"
	inst := fx.createDiscoverProvider(t, apiPGUserAlice, models.ProviderScope{}, "disc-acl-inst", srv.URL, anyKey)
	ws := fx.createDiscoverProvider(t, apiPGUserAlice,
		models.ProviderScope{WorkspaceID: apiPGString(apiPGWorkspace)}, "disc-acl-ws", srv.URL, anyKey)
	prj := fx.createDiscoverProvider(t, apiPGUserAlice,
		models.ProviderScope{ProjectID: apiPGString(apiPGProject)}, "disc-acl-prj", srv.URL, anyKey)
	beta := fx.createDiscoverProvider(t, apiPGUserAlice,
		models.ProviderScope{WorkspaceID: apiPGString(discoverPGWorkspaceBeta)}, "disc-acl-beta", srv.URL, anyKey)
	personal := fx.createDiscoverProvider(t, apiPGUserAlice,
		models.ProviderScope{OwnerUserID: apiPGString(apiPGUserAlice)}, "disc-acl-me", srv.URL, anyKey)

	cases := []struct {
		name       string
		user       string
		providerID string
		wantStatus int
		wantCode   string
	}{
		{
			name:       "instance provider is invisible to a non-admin",
			user:       apiPGUserBob,
			providerID: inst.ID,
			wantStatus: http.StatusNotFound,
			wantCode:   "not_found",
		},
		{
			name:       "instance provider is invisible to a workspace member",
			user:       apiPGUserCarol,
			providerID: inst.ID,
			wantStatus: http.StatusNotFound,
			wantCode:   "not_found",
		},
		{
			name:       "workspace provider needs a workspace admin",
			user:       apiPGUserBob,
			providerID: ws.ID,
			wantStatus: http.StatusForbidden,
			wantCode:   "forbidden",
		},
		{
			name:       "project provider needs project maintainership",
			user:       apiPGUserBob,
			providerID: prj.ID,
			wantStatus: http.StatusForbidden,
			wantCode:   "forbidden",
		},
		{
			name:       "a provider in another workspace is invisible",
			user:       apiPGUserDave,
			providerID: beta.ID,
			wantStatus: http.StatusNotFound,
			wantCode:   "not_found",
		},
		{
			name:       "another user's personal provider is invisible",
			user:       apiPGUserBob,
			providerID: personal.ID,
			wantStatus: http.StatusNotFound,
			wantCode:   "not_found",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := fx.discoverModels(t, tc.user, tc.providerID, "")
			requireDiscoverStatus(t, rec, tc.wantStatus)
			if got := decodeDiscoverError(t, rec); got != tc.wantCode {
				t.Errorf("error.code = %q, want %q", got, tc.wantCode)
			}
		})
	}
	if _, hits := cap.snapshot(); hits != 0 {
		t.Errorf("upstream hits = %d, want 0 (denials must fail closed before any egress)", hits)
	}
}

// TestDiscoverModelsHandlerDiscoveryDisabled pins the master switch at the
// handler: with PACWAI_MODEL_DISCOVERY_ENABLED unset the endpoint answers
// 503 discovery_disabled and never contacts the upstream.
func TestDiscoverModelsHandlerDiscoveryDisabled(t *testing.T) {
	cap := &discoveryAuthCapture{}
	srv := newDiscoverUpstream(t, cap, discoverOKResponder)
	cfg := newDiscoverHandlerConfig([]string{srv.URL})
	cfg.ModelDiscoveryEnabled = false
	fx := newDiscoverPGFixture(t, cfg)

	p := fx.createDiscoverProvider(t, apiPGUserAlice, models.ProviderScope{}, "disc-off", srv.URL, "sk-fake-disabled-case-key-141414")
	rec := fx.discoverModels(t, apiPGUserAlice, p.ID, "")

	requireDiscoverStatus(t, rec, http.StatusServiceUnavailable)
	if got := decodeDiscoverError(t, rec); got != "discovery_disabled" {
		t.Errorf("error.code = %q, want discovery_disabled", got)
	}
	if _, hits := cap.snapshot(); hits != 0 {
		t.Errorf("upstream hits = %d, want 0 (fail closed)", hits)
	}
}

// TestDiscoverModelsHandlerNotAllowlisted pins the runtime allow-list at the
// handler: a provider base URL that is not an exact allow-list entry answers
// 403 discovery_not_allowlisted and never contacts the upstream — not even
// to check.
func TestDiscoverModelsHandlerNotAllowlisted(t *testing.T) {
	cap := &discoveryAuthCapture{}
	srv := newDiscoverUpstream(t, cap, discoverOKResponder)
	fx := newDiscoverPGFixture(t, newDiscoverHandlerConfig([]string{"https://elsewhere.example.com"}))

	p := fx.createDiscoverProvider(t, apiPGUserAlice, models.ProviderScope{}, "disc-not-allowlisted", srv.URL, "sk-fake-not-allowlisted-key-151515")
	rec := fx.discoverModels(t, apiPGUserAlice, p.ID, "")

	requireDiscoverStatus(t, rec, http.StatusForbidden)
	if got := decodeDiscoverError(t, rec); got != "discovery_not_allowlisted" {
		t.Errorf("error.code = %q, want discovery_not_allowlisted", got)
	}
	if _, hits := cap.snapshot(); hits != 0 {
		t.Errorf("upstream hits = %d, want 0 (fail closed)", hits)
	}
}

// TestDiscoverModelsHandlerInvalidProviderEndpoint pins the endpoint-shape
// gate at the handler: a definition whose base URL cannot be a discovery
// base (ends in /models, carries a query) answers 422
// invalid_provider_endpoint without any egress. Both shapes pass provider
// creation validation (they are legal storage URLs), so only discovery can
// reject them.
func TestDiscoverModelsHandlerInvalidProviderEndpoint(t *testing.T) {
	cap := &discoveryAuthCapture{}
	srv := newDiscoverUpstream(t, cap, discoverOKResponder)
	fx := newDiscoverPGFixture(t, newDiscoverHandlerConfig([]string{srv.URL}))

	cases := []struct {
		name    string
		slug    string
		baseURL string
	}{
		{"base ending in /models", "disc-bad-endpoint-models", srv.URL + "/models"},
		{"base carrying a query", "disc-bad-endpoint-query", srv.URL + "/v1?debug=1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := fx.createDiscoverProvider(t, apiPGUserAlice, models.ProviderScope{},
				tc.slug, tc.baseURL, "sk-fake-bad-endpoint-key-161616")
			rec := fx.discoverModels(t, apiPGUserAlice, p.ID, "")
			requireDiscoverStatus(t, rec, http.StatusUnprocessableEntity)
			if got := decodeDiscoverError(t, rec); got != "invalid_provider_endpoint" {
				t.Errorf("error.code = %q, want invalid_provider_endpoint", got)
			}
		})
	}
	if _, hits := cap.snapshot(); hits != 0 {
		t.Errorf("upstream hits = %d, want 0 (fail closed)", hits)
	}
}

// TestDiscoverModelsHandlerUpstreamStatusErrorIsSanitized pins the non-2xx
// error contract at the handler: 502 upstream_status, and the response never
// echoes the upstream body, an upstream header, or the key.
func TestDiscoverModelsHandlerUpstreamStatusErrorIsSanitized(t *testing.T) {
	const (
		marker = "upstream-marker-body"
		key    = "sk-fake-upstream-error-key-171717"
	)
	cap := &discoveryAuthCapture{}
	srv := newDiscoverUpstream(t, cap, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Upstream-Secret", key)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(marker + " " + key))
	})
	fx := newDiscoverPGFixture(t, newDiscoverHandlerConfig([]string{srv.URL}))

	p := fx.createDiscoverProvider(t, apiPGUserAlice, models.ProviderScope{}, "disc-upstream-500", srv.URL, key)
	rec := fx.discoverModels(t, apiPGUserAlice, p.ID, "")

	requireDiscoverStatus(t, rec, http.StatusBadGateway)
	if got := decodeDiscoverError(t, rec); got != "upstream_status" {
		t.Errorf("error.code = %q, want upstream_status", got)
	}
	if body := rec.Body.String(); strings.Contains(body, marker) || strings.Contains(body, key) {
		t.Errorf("error response echoes the upstream body or the key: %q", body)
	}
	if got := rec.Header().Get("X-Upstream-Secret"); got != "" {
		t.Errorf("API response forwarded upstream header X-Upstream-Secret = %q, want it dropped", got)
	}
}

// TestDiscoverModelsHandlerMalformedUpstreamResponseIsSanitized pins the
// malformed-response contract at the handler: a valid-looking but wrong
// upstream body (missing data) is a 502 invalid_response — never a silently
// empty catalog — and never echoes the upstream body or the key.
func TestDiscoverModelsHandlerMalformedUpstreamResponseIsSanitized(t *testing.T) {
	const (
		marker = "upstream-malformed-marker"
		key    = "sk-fake-malformed-response-key-181818"
	)
	cap := &discoveryAuthCapture{}
	srv := newDiscoverUpstream(t, cap, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"error":"` + marker + `","detail":"` + key + `"}`))
	})
	fx := newDiscoverPGFixture(t, newDiscoverHandlerConfig([]string{srv.URL}))

	p := fx.createDiscoverProvider(t, apiPGUserAlice, models.ProviderScope{}, "disc-upstream-malformed", srv.URL, key)
	rec := fx.discoverModels(t, apiPGUserAlice, p.ID, "")

	requireDiscoverStatus(t, rec, http.StatusBadGateway)
	if got := decodeDiscoverError(t, rec); got != "invalid_response" {
		t.Errorf("error.code = %q, want invalid_response", got)
	}
	if body := rec.Body.String(); strings.Contains(body, marker) || strings.Contains(body, key) {
		t.Errorf("error response echoes the upstream body or the key: %q", body)
	}
}

// TestDiscoverModelsHandlerTimeout pins the bounded-fetch contract at the
// handler: an upstream that never answers yields 504 discovery_timeout well
// before the upstream's own stall ends (the discovery GET is bounded to 10s,
// the stall here is 30s), and the error carries no upstream content.
//
// This is the one timing-dependent test in the file: a correct
// implementation answers at ~10s, so the 25s bound only fires for an
// implementation without the bounded fetch.
func TestDiscoverModelsHandlerTimeout(t *testing.T) {
	const key = "sk-fake-timeout-case-key-191919"
	cap := &discoveryAuthCapture{}
	srv := httptest.NewServer(cap.handler(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(30 * time.Second):
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(discoveryJSONBody("too-late-model")))
	}))
	// The stalled handler must not keep the test process alive: closing the
	// client connections cancels the in-flight request even for an
	// implementation that forgot to bound the fetch.
	t.Cleanup(srv.CloseClientConnections)
	t.Cleanup(srv.Close)

	fx := newDiscoverPGFixture(t, newDiscoverHandlerConfig([]string{srv.URL}))
	p := fx.createDiscoverProvider(t, apiPGUserAlice, models.ProviderScope{}, "disc-timeout", srv.URL, key)

	start := time.Now()
	rec := fx.discoverModels(t, apiPGUserAlice, p.ID, "")
	elapsed := time.Since(start)

	if elapsed > 25*time.Second {
		t.Fatalf("discover took %v against a 30s stalled upstream, want the bounded ~10s discovery timeout", elapsed)
	}
	requireDiscoverStatus(t, rec, http.StatusGatewayTimeout)
	if got := decodeDiscoverError(t, rec); got != "discovery_timeout" {
		t.Errorf("error.code = %q, want discovery_timeout", got)
	}
	if body := rec.Body.String(); strings.Contains(body, key) {
		t.Errorf("timeout error leaks the key: %q", body)
	}
	if _, hits := cap.snapshot(); hits != 1 {
		t.Errorf("upstream hits = %d, want 1 (the request was made, then bounded)", hits)
	}
}
