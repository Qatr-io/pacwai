package api

// Postgres-backed HTTP contract tests for the instance-admin AI endpoint
// settings API. The no-database route test remains executable when
// PACWAI_TEST_DB_URL is unset; the contract test inherits the fixture's
// disposable-database guard.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

const instanceAIEndpointsPath = "/api/v1/instance/settings/ai-endpoints"

// TestInstanceAIEndpointsRoutesRegistered is intentionally database-free so
// the missing production routes produce an observable RED in ordinary go test
// runs.
func TestInstanceAIEndpointsRoutesRegistered(t *testing.T) {
	h := &Handler{}
	want := map[string]bool{
		http.MethodGet + " " + instanceAIEndpointsPath: false,
		http.MethodPut + " " + instanceAIEndpointsPath: false,
	}

	routes, ok := h.Routes().(chi.Routes)
	if !ok {
		t.Fatal("API router does not expose chi route metadata")
	}
	if err := chi.Walk(routes, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		key := method + " " + strings.TrimSuffix(route, "/")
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

func TestInstanceAIEndpointsSettingsAPI(t *testing.T) {
	fx := newInstanceSettingsPGFixture(t)

	// Only instance administrators may read or replace this security policy.
	issStatus(t, fx.do(t, http.MethodGet, instanceAIEndpointsPath, issUserBob, ""), http.StatusForbidden)
	issStatus(t, fx.do(t, http.MethodPut, instanceAIEndpointsPath, issUserBob,
		`{"endpoints":[]}`), http.StatusForbidden)

	// A fresh installation has no instance_setting row and reports the exact
	// empty policy, not null or an object containing policy metadata.
	rec := fx.do(t, http.MethodGet, instanceAIEndpointsPath, issUserAlice, "")
	issStatus(t, rec, http.StatusOK)
	aiEndpointsAssertJSON(t, rec, map[string]any{"endpoints": []any{}})
	aiEndpointsAssertPersisted(t, fx, []map[string]any{})

	// PUT is a full atomic replacement. Values that CanonicalAIBaseURL accepts
	// are canonicalized before being returned and persisted. The exact response
	// and persisted documents also prove there are no enabled/allowed fields.
	valid := `{"endpoints":[` +
		`{"provider_id":"openai","base_url":" HTTPS://OpenAI.Example:443/v1/ "},` +
		`{"provider_id":"azure","base_url":"https://Azure.Example:8443/api/v1/"}]}`
	wantPolicy := aiEndpointsPolicy(
		aiEndpoint{"openai", "https://openai.example/v1"},
		aiEndpoint{"azure", "https://azure.example:8443/api/v1"},
	)
	rec = fx.do(t, http.MethodPut, instanceAIEndpointsPath, issUserAlice, valid)
	issStatus(t, rec, http.StatusOK)
	aiEndpointsAssertJSON(t, rec, wantPolicy)
	aiEndpointsAssertPersisted(t, fx, []map[string]any{wantPolicy})

	rec = fx.do(t, http.MethodGet, instanceAIEndpointsPath, issUserAlice, "")
	issStatus(t, rec, http.StatusOK)
	aiEndpointsAssertJSON(t, rec, wantPolicy)

	// A second independently wired handler stack must read the persisted value
	// from PostgreSQL rather than state cached in the first stack.
	router2, token2 := fx.rebuildStack(t)
	req := httptest.NewRequest(http.MethodGet, instanceAIEndpointsPath, nil)
	req.Header.Set("Authorization", "Bearer "+token2)
	rec2 := httptest.NewRecorder()
	router2.ServeHTTP(rec2, req)
	issStatus(t, rec2, http.StatusOK)
	aiEndpointsAssertJSON(t, rec2, wantPolicy)

	// Reject the complete document and leave the previous policy unchanged.
	// This covers required/null/wrong-typed fields, unknown fields, duplicates,
	// empty provider IDs, and invalid/non-HTTPS/non-canonical base URLs.
	for _, body := range []string{
		`{}`,
		`null`,
		`{"endpoints":null}`,
		`{"endpoints":{}}`,
		`{"endpoints":[null]}`,
		`{"endpoints":[{"base_url":"https://openai.example/v1"}]}`,
		`{"endpoints":[{"provider_id":"openai"}]}`,
		`{"endpoints":[{"provider_id":1,"base_url":"https://openai.example/v1"}]}`,
		`{"endpoints":[{"provider_id":"openai","base_url":1}]}`,
		`{"endpoints":[{"provider_id":"","base_url":"https://openai.example/v1"}]}`,
		`{"endpoints":[{"provider_id":"openai","base_url":""}]}`,
		`{"endpoints":[{"provider_id":"openai","base_url":"https://openai.example/v1"},{"provider_id":"openai","base_url":"https://other.example/v1"}]}`,
		`{"endpoints":[],"enabled":true}`,
		`{"endpoints":[{"provider_id":"openai","base_url":"https://openai.example/v1","allowed":true}]}`,
		`{"endpoints":[{"provider_id":"openai","base_url":"https://openai.example/v1","enabled":true}]}`,
		`{"endpoints":[{"provider_id":"openai","base_url":"http://openai.example/v1"}]}`,
		`{"endpoints":[{"provider_id":"openai","base_url":"not-a-url"}]}`,
		`{"endpoints":[{"provider_id":"openai","base_url":"https://user:pass@openai.example/v1"}]}`,
		`{"endpoints":[{"provider_id":"openai","base_url":"https://openai.example/v1?a=b"}]}`,
		`{"endpoints":[{"provider_id":"openai","base_url":"https://openai.example/v1#fragment"}]}`,
		`{"endpoints":[{"provider_id":"openai","base_url":"https://openai.example/v%31"}]}`,
		`{"endpoints":[{"provider_id":"openai","base_url":"https://openai.example/./v1"}]}`,
		`{"endpoints":[{"provider_id":"openai","base_url":"https://openai.example:notaport/v1"}]}`,
	} {
		issStatus(t, fx.do(t, http.MethodPut, instanceAIEndpointsPath, issUserAlice, body), http.StatusUnprocessableEntity)
		aiEndpointsAssertPolicy(t, fx, wantPolicy)
	}

	// An explicit empty array is a valid deny-all replacement, not the same as
	// an omitted endpoints field. It replaces and persists the prior list.
	rec = fx.do(t, http.MethodPut, instanceAIEndpointsPath, issUserAlice, `{"endpoints":[]}`)
	issStatus(t, rec, http.StatusOK)
	emptyPolicy := map[string]any{"endpoints": []any{}}
	aiEndpointsAssertJSON(t, rec, emptyPolicy)
	aiEndpointsAssertPersisted(t, fx, []map[string]any{emptyPolicy})
	aiEndpointsAssertPolicy(t, fx, emptyPolicy)
}

type aiEndpoint struct {
	providerID string
	baseURL    string
}

func aiEndpointsPolicy(endpoints ...aiEndpoint) map[string]any {
	items := make([]any, 0, len(endpoints))
	for _, endpoint := range endpoints {
		items = append(items, map[string]any{
			"provider_id": endpoint.providerID,
			"base_url":    endpoint.baseURL,
		})
	}
	return map[string]any{"endpoints": items}
}

func aiEndpointsAssertJSON(t *testing.T, rec *httptest.ResponseRecorder, want map[string]any) {
	t.Helper()
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response %d: %v (body: %s)", rec.Code, err, rec.Body.String())
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("response %d = %#v, want %#v", rec.Code, got, want)
	}
}

func aiEndpointsAssertPolicy(t *testing.T, fx *issPGFixture, want map[string]any) {
	t.Helper()

	rec := fx.do(t, http.MethodGet, instanceAIEndpointsPath, issUserAlice, "")
	issStatus(t, rec, http.StatusOK)
	aiEndpointsAssertJSON(t, rec, want)

	router2, token2 := fx.rebuildStack(t)
	req := httptest.NewRequest(http.MethodGet, instanceAIEndpointsPath, nil)
	req.Header.Set("Authorization", "Bearer "+token2)
	rec2 := httptest.NewRecorder()
	router2.ServeHTTP(rec2, req)
	issStatus(t, rec2, http.StatusOK)
	aiEndpointsAssertJSON(t, rec2, want)
}

// aiEndpointsAssertPersisted checks the exact instance_setting contents. The
// isolated fixture schema starts without settings rows, so any row belongs to
// the API under test; exact decoding rejects enabled/allowed extensions.
func aiEndpointsAssertPersisted(t *testing.T, fx *issPGFixture, want []map[string]any) {
	t.Helper()
	rows, err := fx.pool.Query(context.Background(), `SELECT value FROM instance_setting ORDER BY key`)
	if err != nil {
		t.Fatalf("query instance_setting: %v", err)
	}
	defer rows.Close()

	var got []map[string]any
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatalf("scan instance_setting: %v", err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("decode persisted instance_setting %s: %v", raw, err)
		}
		got = append(got, doc)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate instance_setting rows: %v", err)
	}
	if got == nil {
		got = []map[string]any{}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("instance_setting rows = %#v, want %#v", got, want)
	}
}
