// Strict PUT catalog decoding and response sanitization for the provider
// model catalog endpoint PUT /api/v1/model-providers/{id}/models
// (docs/provider-models-plan.md). Wire contract pinned here:
//
//   - models is required and must be a JSON array; missing, null and
//     non-array values are rejected;
//   - unknown fields at the top level and inside entries are rejected;
//   - every entry requires id, enabled and is_default (an explicit null
//     counts as missing) and wrong-typed values are rejected;
//   - the body is exactly one JSON value: trailing data after the first
//     complete value is rejected;
//   - an empty array is a valid catalog;
//   - providerView / model serialization carries the catalog but never
//     api_key / token / encrypted-key material.
//
// The decoding/serialization cases are pure unit tests driving the same seams
// the handler uses (decodeJSON -> decodeProviderModelsRequest, newProviderView,
// writeProviderList); no database is involved. The authorization gate
// (providerAccess) is exercised separately by TestPutModelProviderModelsAuthorization,
// an opt-in Postgres-backed HTTP test (PACWAI_TEST_DB_URL, fixture in
// providers_models_pg_test.go). Catalog normalization —
// trimming IDs, clearing is_default on disabled entries, rejecting duplicate
// IDs and multiple enabled defaults — is DOMAIN responsibility, pinned in
// internal/domain/provider_models_test.go (plus the opt-in pg suite). The
// API layer forwards entries verbatim; these tests assert that boundary.
package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/Qatr-io/pacwai/internal/models"
)

// providerModelSecret is fake key material used to prove serialization never
// emits the encrypted blob — nor its base64 form, which is how encoding/json
// renders a []byte field.
const providerModelSecret = "sk-live-do-not-leak-9f3a"

// decodePutModelsBody mirrors the request-decoding seam of
// PutModelProviderModels: decodeJSON into putProviderModelsReq (strict:
// unknown fields rejected) followed by decodeProviderModelsRequest.
func decodePutModelsBody(t *testing.T, body string) ([]models.ProviderModel, error) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, "/api/v1/model-providers/mp_test/models", strings.NewReader(body))
	var raw putProviderModelsReq
	if err := decodeJSON(req, &raw); err != nil {
		return nil, err
	}
	return decodeProviderModelsRequest(raw)
}

func TestPutProviderModelsRouteRegistered(t *testing.T) {
	h := &Handler{}
	routes, ok := h.Routes().(chi.Routes)
	if !ok {
		t.Fatal("API router does not expose chi route metadata")
	}
	const want = http.MethodPut + " /api/v1/model-providers/{id}/models"
	found := false
	if err := chi.Walk(routes, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if method+" "+strings.TrimSuffix(route, "/") == want {
			found = true
		}
		return nil
	}); err != nil {
		t.Fatalf("walking API routes: %v", err)
	}
	if !found {
		t.Errorf("missing route %s", want)
	}
}

func TestPutModelProviderModelsDecodingRejectsMalformedCatalogs(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"missing models field", `{}`},
		{"null models", `{"models":null}`},
		{"models is an object", `{"models":{}}`},
		{"models is a string", `{"models":"gpt-5"}`},
		{"models is a number", `{"models":5}`},
		{"unknown top-level field", `{"models":[],"scope":"instance"}`},
		{"unknown entry field", `{"models":[{"id":"gpt-5","enabled":true,"is_default":false,"owned_by":"me"}]}`},
		{"entry missing id", `{"models":[{"enabled":true,"is_default":false}]}`},
		{"entry missing enabled", `{"models":[{"id":"gpt-5","is_default":false}]}`},
		{"entry missing is_default", `{"models":[{"id":"gpt-5","enabled":true}]}`},
		{"entry is an empty object", `{"models":[{}]}`},
		{"entry is null", `{"models":[null]}`},
		{"entry is a string", `{"models":["gpt-5"]}`},
		{"id is explicitly null", `{"models":[{"id":null,"enabled":true,"is_default":false}]}`},
		{"enabled is explicitly null", `{"models":[{"id":"gpt-5","enabled":null,"is_default":false}]}`},
		{"id has the wrong type", `{"models":[{"id":5,"enabled":true,"is_default":false}]}`},
		{"enabled has the wrong type", `{"models":[{"id":"gpt-5","enabled":"yes","is_default":false}]}`},
		{"is_default has the wrong type", `{"models":[{"id":"gpt-5","enabled":true,"is_default":"true"}]}`},
		{"empty body", ``},
		{"malformed JSON", `{"models":[`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			entries, err := decodePutModelsBody(t, c.body)
			if err == nil {
				t.Fatalf("decode accepted %s, got entries %#v", c.body, entries)
			}
			// Wire contract: every rejection surfaces as a 422 "invalid"
			// response, whatever its internal error type.
			rec := httptest.NewRecorder()
			writeErr(rec, err)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Errorf("writeErr status = %d, want 422", rec.Code)
			}
			var body struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode error body: %v", err)
			}
			if body.Error.Code != "invalid" {
				t.Errorf("error code = %q, want %q", body.Error.Code, "invalid")
			}
		})
	}
}

// TestPutModelProviderModelsDecodingRejectsTrailingData pins that a PUT
// models body must contain exactly one JSON value: anything after the first
// complete value — a smuggled second object, a bare array, garbage text — is
// a malformed request and must be rejected with the same 422 "invalid"
// contract as the cases above. Silently dropping the second value would let
// a client believe a smuggled fragment was decoded.
//
// This case originally targeted a known gap: json.Decoder.Decode accepts the
// first JSON value and silently ignores the rest, so decodeJSONBytes used to
// accept trailing data. The gap is now closed in production code (a second
// Decode that must return io.EOF, mapped to org.ErrInvalidf -> 422
// "invalid"); this test pins that contract against regression.
func TestPutModelProviderModelsDecodingRejectsTrailingData(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"second JSON object after a valid catalog", `{"models":[]}{"models":[]}`},
		{"second object after a populated catalog", `{"models":[{"id":"gpt-5","enabled":true,"is_default":false}]} {"models":[]}`},
		{"trailing bare array", `{"models":[]} []`},
		{"trailing garbage text", `{"models":[]}garbage`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			entries, err := decodePutModelsBody(t, c.body)
			if err == nil {
				t.Fatalf("decode accepted trailing data in %s, got entries %#v", c.body, entries)
			}
			// Wire contract: trailing data is a malformed body -> 422 "invalid".
			rec := httptest.NewRecorder()
			writeErr(rec, err)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Errorf("writeErr status = %d, want 422", rec.Code)
			}
			var body struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode error body: %v", err)
			}
			if body.Error.Code != "invalid" {
				t.Errorf("error code = %q, want %q", body.Error.Code, "invalid")
			}
		})
	}
}

func TestPutModelProviderModelsDecodingAcceptsValidCatalogs(t *testing.T) {
	t.Run("empty array is a valid catalog", func(t *testing.T) {
		entries, err := decodePutModelsBody(t, `{"models":[]}`)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(entries) != 0 {
			t.Errorf("entries = %#v, want an empty catalog", entries)
		}
	})

	t.Run("entries keep order and flags verbatim", func(t *testing.T) {
		body := `{
			"models": [
				{"id": "claude-sonnet-4-5", "enabled": true,  "is_default": false},
				{"id": "gpt-5",             "enabled": false, "is_default": true},
				{"id": "  mistral-large  ", "enabled": true,  "is_default": false}
			]
		}`
		// The API layer is a strict wire decoder only: it preserves order and
		// forwards every flag as sent. Clearing is_default on disabled entries
		// and trimming IDs is domain normalization (normalizeProviderModels),
		// so a disabled entry with is_default:true must survive decoding.
		want := []models.ProviderModel{
			{ID: "claude-sonnet-4-5", Enabled: true, IsDefault: false},
			{ID: "gpt-5", Enabled: false, IsDefault: true},
			{ID: "  mistral-large  ", Enabled: true, IsDefault: false},
		}
		got, err := decodePutModelsBody(t, body)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("decode() = %#v,\n\twant %#v", got, want)
		}
	})

	t.Run("multiple enabled defaults are delegated to the domain", func(t *testing.T) {
		// Rejection lives in the domain under the provider mutation lock
		// (422 "multiple enabled explicit defaults are not allowed", pinned in
		// internal/domain/provider_models_test.go). normalizeProviderModels is
		// unexported and SetModelProviderModels requires a database, so the
		// API-level contract is: the catalog decodes and is forwarded for the
		// domain to reject — the API must not grow a divergent duplicate rule.
		body := `{"models":[
			{"id":"claude-sonnet-4-5","enabled":true,"is_default":true},
			{"id":"gpt-5","enabled":true,"is_default":true}
		]}`
		got, err := decodePutModelsBody(t, body)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(got) != 2 {
			t.Errorf("entries = %#v, want both defaults forwarded to the domain", got)
		}
	})
}

// assertNoKeyMaterial walks a serialized provider document and fails on any
// key that could carry key material (api_key, token, encrypted-key fields) or
// any string value equal to the plaintext secret or its base64 form.
// api_key_set is deliberately allowed: it is a boolean presence flag, never
// key material.
func assertNoKeyMaterial(t *testing.T, raw string, doc map[string]any) {
	t.Helper()
	forbidden := map[string]bool{
		"api_key":           true,
		"api_key_encrypted": true,
		"api_key_enc":       true,
		"encrypted_key":     true,
		"key_encrypted":     true,
		"token":             true,
	}
	b64 := base64.StdEncoding.EncodeToString([]byte(providerModelSecret))
	if strings.Contains(raw, providerModelSecret) || strings.Contains(raw, b64) {
		t.Errorf("serialized provider leaks key material: %s", raw)
	}
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch tv := v.(type) {
		case map[string]any:
			for k, child := range tv {
				if forbidden[k] {
					t.Errorf("serialized provider contains forbidden key %q at %s", k, path)
				}
				walk(fmt.Sprintf("%s.%s", path, k), child)
			}
		case []any:
			for i, child := range tv {
				walk(fmt.Sprintf("%s[%d]", path, i), child)
			}
		case string:
			if tv == providerModelSecret || tv == b64 {
				t.Errorf("serialized provider leaks key material at %s", path)
			}
		}
	}
	walk("$", doc)
}

func TestProviderViewSerializationCarriesModelsButNeverKeys(t *testing.T) {
	p := &models.ModelProvider{
		ID:              "mp_instance",
		Name:            "Instance gateway",
		Slug:            "instance-gw",
		ProviderType:    "openai-compatible",
		BaseURL:         "https://gw.example/v1",
		APIKeyEncrypted: []byte(providerModelSecret),
		Models: []models.ProviderModel{
			{ID: "claude-sonnet-4-5", Enabled: true, IsDefault: false},
			{ID: "gpt-5", Enabled: false, IsDefault: true},
		},
	}
	raw, err := json.Marshal(newProviderView(p))
	if err != nil {
		t.Fatalf("marshal providerView: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode providerView: %v", err)
	}
	catalog, ok := doc["models"].([]any)
	if !ok || len(catalog) != 2 {
		t.Fatalf("models = %v, want the 2-entry catalog", doc["models"])
	}
	first, _ := catalog[0].(map[string]any)
	if first["id"] != "claude-sonnet-4-5" || first["enabled"] != true || first["is_default"] != false {
		t.Errorf("first model = %v, want {id:claude-sonnet-4-5 enabled:true is_default:false}", first)
	}
	if doc["api_key_set"] != true {
		t.Errorf("api_key_set = %v, want true for a provider with an encrypted key", doc["api_key_set"])
	}
	assertNoKeyMaterial(t, string(raw), doc)

	t.Run("keyless provider reports api_key_set false", func(t *testing.T) {
		raw, err := json.Marshal(newProviderView(&models.ModelProvider{ID: "mp_keyless", Name: "Keyless"}))
		if err != nil {
			t.Fatalf("marshal providerView: %v", err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("decode providerView: %v", err)
		}
		if doc["api_key_set"] != false {
			t.Errorf("api_key_set = %v, want false", doc["api_key_set"])
		}
		if catalog, ok := doc["models"].([]any); !ok || len(catalog) != 0 {
			t.Errorf("models = %v, want an empty JSON array", doc["models"])
		}
		assertNoKeyMaterial(t, string(raw), doc)
	})
}

func TestWriteProviderListNeverLeaksKeyMaterial(t *testing.T) {
	providers := []models.ModelProvider{
		{
			ID: "mp_with_key", Name: "With key", Slug: "with-key", ProviderType: "openai-compatible",
			APIKeyEncrypted: []byte(providerModelSecret),
			Models:          []models.ProviderModel{{ID: "gpt-5", Enabled: true, IsDefault: true}},
		},
		{
			ID: "mp_keyless", Name: "Keyless", Slug: "keyless", ProviderType: "openai-compatible",
		},
	}
	rec := httptest.NewRecorder()
	writeProviderList(rec, providers)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	raw := rec.Body.String()
	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("decode list body: %v", err)
	}
	list, _ := doc["model_providers"].([]any)
	if len(list) != 2 {
		t.Fatalf("model_providers = %v, want 2 entries", doc["model_providers"])
	}
	first, _ := list[0].(map[string]any)
	if first["api_key_set"] != true {
		t.Errorf("first provider api_key_set = %v, want true", first["api_key_set"])
	}
	if ms, ok := first["models"].([]any); !ok || len(ms) != 1 {
		t.Errorf("first provider models = %v, want the 1-entry catalog", first["models"])
	}
	second, _ := list[1].(map[string]any)
	if second["api_key_set"] != false {
		t.Errorf("second provider api_key_set = %v, want false", second["api_key_set"])
	}
	assertNoKeyMaterial(t, raw, doc)
}

func TestEffectiveProviderViewNeverLeaksKeyMaterial(t *testing.T) {
	e := models.EffectiveModelProvider{
		ModelProvider: models.ModelProvider{
			ID: "mp_eff", Name: "Effective", Slug: "eff", ProviderType: "openai",
			APIKeyEncrypted: []byte(providerModelSecret),
			Models:          []models.ProviderModel{{ID: "gpt-5", Enabled: true, IsDefault: true}},
		},
		OriginScope: "instance",
		APIKeySet:   true,
		KeySource:   "override",
	}
	raw, err := json.Marshal(e)
	if err != nil {
		t.Fatalf("marshal effective provider: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode effective provider: %v", err)
	}
	if doc["api_key_set"] != true {
		t.Errorf("api_key_set = %v, want true", doc["api_key_set"])
	}
	if ms, ok := doc["models"].([]any); !ok || len(ms) != 1 {
		t.Errorf("models = %v, want the 1-entry catalog", doc["models"])
	}
	assertNoKeyMaterial(t, string(raw), doc)
}

// TestPutModelProviderModelsAuthorization exercises the providerAccess gate
// of PUT /api/v1/model-providers/{id}/models through the production stack:
// the real chi router, real session-JWT authentication, loadActor, and a
// migrated Postgres fixture (one isolated schema per run, dropped on
// cleanup). It is OPT-IN via PACWAI_TEST_DB_URL and skips when unset; the
// fixture lives in providers_models_pg_test.go.
//
// The gate contract pinned here — the gate anchors on the definition's exact
// local scope, never on the actor's context rights:
//
//   - instance definitions: instance admins edit them; everyone else gets
//     404 (existence is not revealed to non-admins);
//   - workspace definitions: workspace admins — and instance admins, who are
//     elevated to workspace admin — edit them; plain workspace members get
//     403 "model provider admin required";
//   - project definitions: project maintainers edit them; other actors
//     (workspace members without the maintainer role) get 403;
//   - personal definitions: only the owner; anyone else — including the
//     instance admin — gets 404;
//   - child scopes cannot edit inherited definitions: a project maintainer
//     cannot touch the workspace definition inherited into their project.
//
// Denied PUTs must leave the stored catalog untouched. The DB-free wire
// contract — strict decoding and key-free responses — is pinned by the tests
// above; the catalog normalization rules themselves live in the domain pg
// suite.
func TestPutModelProviderModelsAuthorization(t *testing.T) {
	fx := newPutModelsPGFixture(t)

	const catalog = `{"models":[
		{"id":"gpt-5","enabled":true,"is_default":true},
		{"id":"claude-sonnet-4-5","enabled":true,"is_default":false}
	]}`
	// A second catalog used where a PUT must differ from what ran before.
	const otherCatalog = `{"models":[{"id":"mistral-large","enabled":true,"is_default":true}]}`

	// storedCatalog reloads a provider straight from the database.
	storedCatalog := func(t *testing.T, id string) []models.ProviderModel {
		t.Helper()
		got, err := fx.dom.GetModelProvider(context.Background(), id)
		if err != nil {
			t.Fatalf("reload provider %s: %v", id, err)
		}
		return got.Models
	}

	// assertDeny asserts the wire contract of a rejected PUT (status + error
	// code).
	assertDeny := func(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) {
		t.Helper()
		if rec.Code != wantStatus {
			t.Fatalf("status = %d, want %d (body: %s)", rec.Code, wantStatus, rec.Body.String())
		}
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode error body: %v", err)
		}
		if body.Error.Code != wantCode {
			t.Errorf("error code = %q, want %q", body.Error.Code, wantCode)
		}
	}

	// assertUnchanged asserts the denied PUT did not alter the stored catalog.
	assertUnchanged := func(t *testing.T, id string, before []models.ProviderModel) {
		t.Helper()
		if after := storedCatalog(t, id); !reflect.DeepEqual(before, after) {
			t.Errorf("denied PUT changed the stored catalog: before %#v, after %#v", before, after)
		}
	}

	t.Run("instance admin may edit the instance provider", func(t *testing.T) {
		rec := fx.putModels(t, apiPGUserAlice, fx.inst.ID, catalog)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
		}
		var body struct {
			ModelProvider struct {
				ID        string                 `json:"id"`
				Models    []models.ProviderModel `json:"models"`
				APIKeySet bool                   `json:"api_key_set"`
			} `json:"model_provider"`
			Models       []models.ProviderModel `json:"models"`
			DefaultModel string                 `json:"default_model"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if len(body.Models) != 2 || body.Models[0].ID != "gpt-5" || !body.Models[0].IsDefault ||
			body.DefaultModel != "gpt-5" {
			t.Errorf("response = %+v (default_model %q), want the 2-entry catalog defaulting to gpt-5",
				body.Models, body.DefaultModel)
		}
		if body.ModelProvider.ID != fx.inst.ID {
			t.Errorf("model_provider.id = %q, want %q", body.ModelProvider.ID, fx.inst.ID)
		}
		if body.ModelProvider.APIKeySet {
			t.Error("keyless provider reports api_key_set = true")
		}
		// The catalog is persisted, not merely echoed.
		stored := storedCatalog(t, fx.inst.ID)
		if len(stored) != 2 || stored[0].ID != "gpt-5" || !stored[0].IsDefault {
			t.Errorf("stored catalog = %+v, want the PUT catalog", stored)
		}
	})

	t.Run("non-admin is denied the instance provider", func(t *testing.T) {
		// The instance branch of providerAccess hides the definition from
		// non-admins entirely: 404, not 403 — existence must not leak.
		before := storedCatalog(t, fx.inst.ID)
		rec := fx.putModels(t, apiPGUserBob, fx.inst.ID, otherCatalog)
		assertDeny(t, rec, http.StatusNotFound, "not_found")
		assertUnchanged(t, fx.inst.ID, before)
	})

	t.Run("owner may edit their own personal provider", func(t *testing.T) {
		rec := fx.putModels(t, apiPGUserBob, fx.bobPersonal.ID, catalog)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
		}
		stored := storedCatalog(t, fx.bobPersonal.ID)
		if len(stored) != 2 || stored[0].ID != "gpt-5" || !stored[0].IsDefault {
			t.Errorf("stored catalog = %+v, want the PUT catalog", stored)
		}
	})

	t.Run("another user's personal provider is not found", func(t *testing.T) {
		// Personal definitions are owner-only: even the instance admin gets
		// the same 404 as any stranger.
		before := storedCatalog(t, fx.bobPersonal.ID)
		rec := fx.putModels(t, apiPGUserAlice, fx.bobPersonal.ID, otherCatalog)
		assertDeny(t, rec, http.StatusNotFound, "not_found")
		assertUnchanged(t, fx.bobPersonal.ID, before)
	})

	t.Run("workspace admin may edit the workspace provider", func(t *testing.T) {
		rec := fx.putModels(t, apiPGUserDave, fx.wsProv.ID, catalog)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
		}
		stored := storedCatalog(t, fx.wsProv.ID)
		if len(stored) != 2 || stored[0].ID != "gpt-5" {
			t.Errorf("stored catalog = %+v, want the PUT catalog", stored)
		}
	})

	t.Run("instance admin is elevated to workspace admin", func(t *testing.T) {
		rec := fx.putModels(t, apiPGUserAlice, fx.wsProv.ID, otherCatalog)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
		}
		stored := storedCatalog(t, fx.wsProv.ID)
		if len(stored) != 1 || stored[0].ID != "mistral-large" {
			t.Errorf("stored catalog = %+v, want the elevated admin's PUT catalog", stored)
		}
	})

	t.Run("workspace member is forbidden on the workspace provider", func(t *testing.T) {
		before := storedCatalog(t, fx.wsProv.ID)
		rec := fx.putModels(t, apiPGUserBob, fx.wsProv.ID, catalog)
		assertDeny(t, rec, http.StatusForbidden, "forbidden")
		assertUnchanged(t, fx.wsProv.ID, before)
	})

	t.Run("project maintainer may edit the project provider", func(t *testing.T) {
		rec := fx.putModels(t, apiPGUserCarol, fx.prjProv.ID, catalog)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
		}
		stored := storedCatalog(t, fx.prjProv.ID)
		if len(stored) != 2 || stored[0].ID != "gpt-5" {
			t.Errorf("stored catalog = %+v, want the PUT catalog", stored)
		}
	})

	t.Run("non-maintainer is forbidden on the project provider", func(t *testing.T) {
		// Bob can see prj-one (workspace visibility) but holds no project
		// role: the project branch of the gate refuses him with 403.
		before := storedCatalog(t, fx.prjProv.ID)
		rec := fx.putModels(t, apiPGUserBob, fx.prjProv.ID, otherCatalog)
		assertDeny(t, rec, http.StatusForbidden, "forbidden")
		assertUnchanged(t, fx.prjProv.ID, before)
	})

	t.Run("inherited workspace definition stays read-only from a child scope", func(t *testing.T) {
		// Carol maintains prj-one, and the ws-alpha definition is inherited
		// (visible) in that project — but the gate anchors on the
		// definition's own scope: project maintainer rights never reach
		// workspace administration.
		before := storedCatalog(t, fx.wsProv.ID)
		rec := fx.putModels(t, apiPGUserCarol, fx.wsProv.ID, catalog)
		assertDeny(t, rec, http.StatusForbidden, "forbidden")
		assertUnchanged(t, fx.wsProv.ID, before)
	})
}
