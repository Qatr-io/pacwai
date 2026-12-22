// Contract tests for dynamic model discovery
// (docs/provider-models-plan.md « Découverte dynamique des modèles »): the
// backend client behind POST /api/v1/model-providers/{id}/models/discover.
//
// The discovery client is the only component allowed to send a provider's
// decrypted key to an upstream URL, so these tests pin the fail-closed
// contract against real httptest servers (no mocks):
//
//   - target construction: root base and /v1 base both target /v1/models,
//     existing /v1 is never doubled;
//   - credentials: Bearer only when a key exists, never when keyless;
//     anthropic providers additionally send anthropic-version;
//   - fail closed: disabled, missing allowlist, non-allowlisted URL and
//     loopback without an explicit internal CIDR never reach the network;
//   - hardening: redirects are not followed, bodies over 1 MiB are rejected,
//     malformed/missing data and invalid UTF-8 are rejected, non-2xx never
//     echoes the upstream body or the key;
//   - result shape: exactly models/skipped/truncated on the wire; duplicates
//     and invalid IDs are counted in skipped; capacity or has_more marks the
//     result truncated (and never triggers a second upstream call).
//
// Every key used here is fake test material.
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Qatr-io/pacwai/internal/config"
	"github.com/Qatr-io/pacwai/internal/models"
)

// discoveryTestSecret is FAKE key material used to prove errors never echo
// the key or the upstream body.
const discoveryTestSecret = "sk-fake-discovery-key-000000"

// discoveryInternalCIDRs opts the httptest loopback peer into the internal
// CIDR allow-list: tests run against 127.0.0.1 over plain HTTP, which the
// contract only permits when the peer IP falls inside an explicitly allowed
// internal CIDR.
var discoveryInternalCIDRs = []string{"127.0.0.0/8"}

// newDiscoveryTestConfig builds the config for a discovery client.
func newDiscoveryTestConfig(allowlist []string, internalCIDRs []string) *config.Config {
	return &config.Config{
		ModelDiscoveryEnabled:            true,
		ModelDiscoveryAllowlist:          allowlist,
		ModelDiscoveryAllowInternalCIDRs: internalCIDRs,
	}
}

// newDiscoveryTestProvider builds a provider definition targeting baseURL.
func newDiscoveryTestProvider(providerType, baseURL string) *models.ModelProvider {
	return &models.ModelProvider{
		ID:           "mp_discovery",
		Name:         "Discovery test",
		Slug:         "discovery-test",
		ProviderType: providerType,
		BaseURL:      baseURL,
	}
}

// discoveryJSONBody builds a canned upstream models response.
func discoveryJSONBody(ids ...string) string {
	var b strings.Builder
	b.WriteString(`{"data":[`)
	for i, id := range ids {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"id":%q}`, id)
	}
	b.WriteString("]}")
	return b.String()
}

// discoveryOKServer is an upstream that answers a valid models response and
// counts every request it serves.
func discoveryOKServer(t *testing.T, hits *int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(hits, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(discoveryJSONBody("gpt-5", "claude-sonnet-4-5")))
	}))
}

// TestDiscoverProviderModelsRouteRegistered pins the action route: POST
// /api/v1/model-providers/{id}/models/discover. The route is intentionally
// POST (never triggered by prefetch or navigation) and sits next to the
// existing PUT models route.
func TestDiscoverProviderModelsRouteRegistered(t *testing.T) {
	h := &Handler{}
	routes, ok := h.Routes().(chi.Routes)
	if !ok {
		t.Fatal("API router does not expose chi route metadata")
	}
	const want = http.MethodPost + " /api/v1/model-providers/{id}/models/discover"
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

// TestModelDiscoveryClientHappyPath pins the success contract end to end:
// exact GET path (<root base>/v1/models), Bearer auth with the effective key,
// the decoded catalog in upstream order, and a result that serializes to
// exactly {"models":[...],"skipped":0,"truncated":false}.
func TestModelDiscoveryClientHappyPath(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		if r.Method != http.MethodGet {
			t.Errorf("method = %s, want GET", r.Method)
		}
		if r.URL.Path != "/v1/models" {
			t.Errorf("path = %q, want /v1/models", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+discoveryTestSecret {
			t.Errorf("Authorization = %q, want Bearer auth with the effective key", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(discoveryJSONBody("gpt-5", "claude-sonnet-4-5")))
	}))
	defer srv.Close()

	cfg := newDiscoveryTestConfig([]string{srv.URL}, discoveryInternalCIDRs)
	client := newModelDiscoveryClient(cfg)
	res, err := client.Discover(context.Background(),
		newDiscoveryTestProvider(models.ProviderTypeOpenAICompatible, srv.URL), discoveryTestSecret)
	if err != nil {
		t.Fatalf("Discover() = %v, want nil", err)
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Errorf("upstream hits = %d, want 1", got)
	}
	if len(res.Models) != 2 || res.Models[0] != "gpt-5" || res.Models[1] != "claude-sonnet-4-5" {
		t.Errorf("models = %#v, want the two upstream IDs in order", res.Models)
	}
	if res.Skipped != 0 {
		t.Errorf("skipped = %d, want 0", res.Skipped)
	}
	if res.Truncated {
		t.Error("truncated = true, want false")
	}

	// Pin the wire shape of the result: exactly models/skipped/truncated.
	raw, merr := json.Marshal(res)
	if merr != nil {
		t.Fatalf("marshal result: %v", merr)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode result JSON: %v", err)
	}
	if len(doc) != 3 {
		t.Errorf("result JSON = %s, want exactly the models/skipped/truncated keys", raw)
	}
	if err := json.Unmarshal(doc["models"], &res.Models); err != nil { // decode models as []string
		t.Errorf("models field is not a JSON array of strings: %v", err)
	}
	var skipped int
	if err := json.Unmarshal(doc["skipped"], &skipped); err != nil {
		t.Errorf("skipped field is not a JSON number: %v", err)
	}
	var truncated bool
	if err := json.Unmarshal(doc["truncated"], &truncated); err != nil {
		t.Errorf("truncated field is not a JSON boolean: %v", err)
	}
}

// TestModelDiscoveryClientV1BaseIsNotDoubled pins the /v1 base rule: a base
// already ending in /v1 targets <base>/models, never <base>/v1/models.
func TestModelDiscoveryClientV1BaseIsNotDoubled(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		if r.URL.Path != "/v1/models" {
			t.Errorf("path = %q, want /v1/models (never doubled)", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(discoveryJSONBody("gpt-5")))
	}))
	defer srv.Close()

	cfg := newDiscoveryTestConfig([]string{srv.URL + "/v1"}, discoveryInternalCIDRs)
	client := newModelDiscoveryClient(cfg)
	res, err := client.Discover(context.Background(),
		newDiscoveryTestProvider(models.ProviderTypeOpenAICompatible, srv.URL+"/v1"), discoveryTestSecret)
	if err != nil {
		t.Fatalf("Discover() = %v, want nil", err)
	}
	if len(res.Models) != 1 || res.Models[0] != "gpt-5" {
		t.Errorf("models = %#v, want [gpt-5]", res.Models)
	}
}

// TestModelDiscoveryClientKeylessSendsNoAuthorization pins the keyless case:
// a definition without a key (or a cleared override) sends no Authorization
// header at all — never an empty or placeholder credential.
func TestModelDiscoveryClientKeylessSendsNoAuthorization(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		if got := r.Header.Get("Authorization"); got != "" {
			t.Errorf("keyless discovery sent Authorization = %q, want no credential", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(discoveryJSONBody("gpt-5")))
	}))
	defer srv.Close()

	cfg := newDiscoveryTestConfig([]string{srv.URL}, discoveryInternalCIDRs)
	client := newModelDiscoveryClient(cfg)
	res, err := client.Discover(context.Background(),
		newDiscoveryTestProvider(models.ProviderTypeOpenAICompatible, srv.URL), "")
	if err != nil {
		t.Fatalf("Discover() = %v, want nil", err)
	}
	if len(res.Models) != 1 || res.Models[0] != "gpt-5" {
		t.Errorf("models = %#v, want [gpt-5]", res.Models)
	}
}

// TestModelDiscoveryClientAnthropicSendsVersionHeader pins the Anthropic
// flavor: Bearer auth plus the pinned anthropic-version header.
func TestModelDiscoveryClientAnthropicSendsVersionHeader(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		if got := r.Header.Get("Authorization"); got != "Bearer "+discoveryTestSecret {
			t.Errorf("Authorization = %q, want Bearer auth with the effective key", got)
		}
		if got := r.Header.Get("anthropic-version"); got != "2026-10-21" {
			t.Errorf("anthropic-version = %q, want 2026-10-21", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(discoveryJSONBody("claude-sonnet-4-5")))
	}))
	defer srv.Close()

	cfg := newDiscoveryTestConfig([]string{srv.URL}, discoveryInternalCIDRs)
	client := newModelDiscoveryClient(cfg)
	res, err := client.Discover(context.Background(),
		newDiscoveryTestProvider(models.ProviderTypeAnthropic, srv.URL), discoveryTestSecret)
	if err != nil {
		t.Fatalf("Discover() = %v, want nil", err)
	}
	if len(res.Models) != 1 || res.Models[0] != "claude-sonnet-4-5" {
		t.Errorf("models = %#v, want [claude-sonnet-4-5]", res.Models)
	}
}

// TestModelDiscoveryClientDedupesAndCountsSkipped pins the merge hygiene:
// IDs are trimmed and validated with the shared rules (plus the discovery-
// specific Unicode Cf rejection); duplicates after trim and invalid IDs are
// dropped and counted in skipped, while distinct IDs survive case-sensitively
// in upstream order.
func TestModelDiscoveryClientDedupesAndCountsSkipped(t *testing.T) {
	body := `{"data":[
		{"id":"gpt-5"},
		{"id":" gpt-5 "},
		{"id":"GPT-5"},
		{"id":""},
		{"id":"#bad"},
		{"id":"claude\u200b"},
		{"id":"   "},
		{"id":"ok-model"}
	]}`
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	cfg := newDiscoveryTestConfig([]string{srv.URL}, discoveryInternalCIDRs)
	client := newModelDiscoveryClient(cfg)
	res, err := client.Discover(context.Background(),
		newDiscoveryTestProvider(models.ProviderTypeOpenAICompatible, srv.URL), discoveryTestSecret)
	if err != nil {
		t.Fatalf("Discover() = %v, want nil", err)
	}
	want := []string{"gpt-5", "GPT-5", "ok-model"}
	if len(res.Models) != len(want) || res.Models[0] != want[0] || res.Models[1] != want[1] || res.Models[2] != want[2] {
		t.Errorf("models = %#v, want %#v", res.Models, want)
	}
	if res.Skipped != 5 {
		t.Errorf("skipped = %d, want 5 (one duplicate, five invalid IDs)", res.Skipped)
	}
	if res.Truncated {
		t.Error("truncated = true, want false")
	}
}

// TestModelDiscoveryClientExtraUpstreamFieldsIgnored pins that upstream entry
// fields beyond id are ignored, not rejected.
func TestModelDiscoveryClientExtraUpstreamFieldsIgnored(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5","owned_by":"openai"}]}`))
	}))
	defer srv.Close()

	cfg := newDiscoveryTestConfig([]string{srv.URL}, discoveryInternalCIDRs)
	client := newModelDiscoveryClient(cfg)
	res, err := client.Discover(context.Background(),
		newDiscoveryTestProvider(models.ProviderTypeOpenAICompatible, srv.URL), discoveryTestSecret)
	if err != nil {
		t.Fatalf("Discover() = %v, want nil", err)
	}
	if len(res.Models) != 1 || res.Models[0] != "gpt-5" {
		t.Errorf("models = %#v, want [gpt-5]", res.Models)
	}
}

// TestModelDiscoveryClientTruncation pins the capacity/has_more contract:
// has_more marks the result truncated without triggering a second upstream
// call (no implicit pagination), at most 512 IDs are returned, and exceeding
// the capacity marks the result truncated.
func TestModelDiscoveryClientTruncation(t *testing.T) {
	t.Run("has_more is reported as truncated", func(t *testing.T) {
		var hits int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			atomic.AddInt32(&hits, 1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5"}],"has_more":true}`))
		}))
		defer srv.Close()

		cfg := newDiscoveryTestConfig([]string{srv.URL}, discoveryInternalCIDRs)
		client := newModelDiscoveryClient(cfg)
		res, err := client.Discover(context.Background(),
			newDiscoveryTestProvider(models.ProviderTypeOpenAICompatible, srv.URL), discoveryTestSecret)
		if err != nil {
			t.Fatalf("Discover() = %v, want nil", err)
		}
		if len(res.Models) != 1 || res.Models[0] != "gpt-5" {
			t.Errorf("models = %#v, want [gpt-5]", res.Models)
		}
		if !res.Truncated {
			t.Error("truncated = false, want true (has_more signals omitted results)")
		}
		if got := atomic.LoadInt32(&hits); got != 1 {
			t.Errorf("upstream hits = %d, want 1 (no implicit pagination)", got)
		}
	})

	t.Run("exactly 512 IDs fit without truncation", func(t *testing.T) {
		ids := make([]string, 512)
		for i := range ids {
			ids[i] = fmt.Sprintf("model-%03d", i)
		}
		var hits int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			atomic.AddInt32(&hits, 1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(discoveryJSONBody(ids...)))
		}))
		defer srv.Close()

		cfg := newDiscoveryTestConfig([]string{srv.URL}, discoveryInternalCIDRs)
		client := newModelDiscoveryClient(cfg)
		res, err := client.Discover(context.Background(),
			newDiscoveryTestProvider(models.ProviderTypeOpenAICompatible, srv.URL), discoveryTestSecret)
		if err != nil {
			t.Fatalf("Discover() = %v, want nil", err)
		}
		if len(res.Models) != 512 {
			t.Errorf("len(models) = %d, want 512", len(res.Models))
		}
		if res.Truncated {
			t.Error("truncated = true, want false at exactly the capacity")
		}
		if res.Skipped != 0 {
			t.Errorf("skipped = %d, want 0", res.Skipped)
		}
	})

	t.Run("over capacity is truncated at 512", func(t *testing.T) {
		ids := make([]string, 600)
		for i := range ids {
			ids[i] = fmt.Sprintf("model-%03d", i)
		}
		var hits int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			atomic.AddInt32(&hits, 1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(discoveryJSONBody(ids...)))
		}))
		defer srv.Close()

		cfg := newDiscoveryTestConfig([]string{srv.URL}, discoveryInternalCIDRs)
		client := newModelDiscoveryClient(cfg)
		res, err := client.Discover(context.Background(),
			newDiscoveryTestProvider(models.ProviderTypeOpenAICompatible, srv.URL), discoveryTestSecret)
		if err != nil {
			t.Fatalf("Discover() = %v, want nil", err)
		}
		if len(res.Models) != 512 {
			t.Errorf("len(models) = %d, want 512 (the capacity)", len(res.Models))
		}
		if !res.Truncated {
			t.Error("truncated = false, want true (capacity omitted results)")
		}
	})
}

// TestModelDiscoveryClientNon2xxNeverLeaksUpstream pins the error-hygiene
// contract: any non-2xx upstream answer is an error, and neither the upstream
// body nor the key is ever echoed in it.
func TestModelDiscoveryClientNon2xxNeverLeaksUpstream(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusTooManyRequests, http.StatusUnauthorized} {
		t.Run(fmt.Sprintf("status %d", status), func(t *testing.T) {
			var hits int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				atomic.AddInt32(&hits, 1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = w.Write([]byte("upstream-marker-body " + discoveryTestSecret))
			}))
			defer srv.Close()

			cfg := newDiscoveryTestConfig([]string{srv.URL}, discoveryInternalCIDRs)
			client := newModelDiscoveryClient(cfg)
			_, err := client.Discover(context.Background(),
				newDiscoveryTestProvider(models.ProviderTypeOpenAICompatible, srv.URL), discoveryTestSecret)
			if err == nil {
				t.Fatalf("Discover() with upstream %d = nil, want an error", status)
			}
			if got := atomic.LoadInt32(&hits); got != 1 {
				t.Errorf("upstream hits = %d, want 1", got)
			}
			if strings.Contains(err.Error(), "upstream-marker-body") || strings.Contains(err.Error(), discoveryTestSecret) {
				t.Errorf("Discover() error leaks upstream body or key: %v", err)
			}
		})
	}
}

// TestModelDiscoveryClientRedirectIsNotFollowed pins the redirect contract:
// a 3xx answer is an error and the client never requests the redirect target
// (CheckRedirect returns http.ErrUseLastResponse).
func TestModelDiscoveryClientRedirectIsNotFollowed(t *testing.T) {
	var targetHits int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&targetHits, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(discoveryJSONBody("sneaked-model")))
	}))
	defer target.Close()

	var srcHits int32
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&srcHits, 1)
		w.Header().Set("Location", target.URL+"/v1/models")
		w.WriteHeader(http.StatusFound)
	}))
	defer src.Close()

	cfg := newDiscoveryTestConfig([]string{src.URL}, discoveryInternalCIDRs)
	client := newModelDiscoveryClient(cfg)
	_, err := client.Discover(context.Background(),
		newDiscoveryTestProvider(models.ProviderTypeOpenAICompatible, src.URL), discoveryTestSecret)
	if err == nil {
		t.Fatal("Discover() with a 302 upstream = nil, want an error")
	}
	if got := atomic.LoadInt32(&targetHits); got != 0 {
		t.Errorf("redirect target hits = %d, want 0 (redirects must not be followed)", got)
	}
	if got := atomic.LoadInt32(&srcHits); got != 1 {
		t.Errorf("source hits = %d, want 1", got)
	}
}

// TestModelDiscoveryClientRejectsOversizedBody pins the 1 MiB read cap: a
// VALID JSON models response larger than 1 MiB must be rejected. Without the
// cap this call would succeed (truncated at 512), so only the size limit can
// produce the error — a client that forgets the cap fails here.
func TestModelDiscoveryClientRejectsOversizedBody(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"data":[`)
	for i := 0; i < 100_000; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"id":"model-%06d"}`, i)
	}
	b.WriteString("]}")
	body := b.String()
	if len(body) <= 1<<20 {
		t.Fatalf("test fixture is %d bytes, want more than 1 MiB", len(body))
	}

	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	cfg := newDiscoveryTestConfig([]string{srv.URL}, discoveryInternalCIDRs)
	client := newModelDiscoveryClient(cfg)
	_, err := client.Discover(context.Background(),
		newDiscoveryTestProvider(models.ProviderTypeOpenAICompatible, srv.URL), discoveryTestSecret)
	if err == nil {
		t.Fatal("Discover() with a >1 MiB valid body = nil, want the response-too-large error")
	}
}

// TestModelDiscoveryClientRejectsMalformedBodies pins the strict response
// contract: only the OpenAI/Anthropic `data: [{id: string}, …]` shape is
// accepted. Missing/null/non-array data, non-object entries, non-string IDs,
// malformed JSON, empty bodies and invalid UTF-8 are all errors — never a
// silently empty catalog.
func TestModelDiscoveryClientRejectsMalformedBodies(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"not JSON", "this is not json"},
		{"empty body", ""},
		{"data missing", `{}`},
		{"data null", `{"data":null}`},
		{"data not an array", `{"data":{}}`},
		{"entries not objects", `{"data":["gpt-5"]}`},
		{"id missing", `{"data":[{}]}`},
		{"id not a string", `{"data":[{"id":5}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hits int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				atomic.AddInt32(&hits, 1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			cfg := newDiscoveryTestConfig([]string{srv.URL}, discoveryInternalCIDRs)
			client := newModelDiscoveryClient(cfg)
			_, err := client.Discover(context.Background(),
				newDiscoveryTestProvider(models.ProviderTypeOpenAICompatible, srv.URL), discoveryTestSecret)
			if err == nil {
				t.Fatalf("Discover() accepted malformed body %q, want an error", tc.body)
			}
		})
	}

	t.Run("invalid UTF-8 body is rejected", func(t *testing.T) {
		// Go source must be valid UTF-8, so the invalid byte is built at
		// runtime. A plain json.Unmarshal would replace it with U+FFFD and
		// could accept the ID; the contract requires an explicit rejection.
		body := `{"data":[{"id":"gpt` + string([]byte{0xff}) + `5"}]}`
		var hits int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			atomic.AddInt32(&hits, 1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}))
		defer srv.Close()

		cfg := newDiscoveryTestConfig([]string{srv.URL}, discoveryInternalCIDRs)
		client := newModelDiscoveryClient(cfg)
		_, err := client.Discover(context.Background(),
			newDiscoveryTestProvider(models.ProviderTypeOpenAICompatible, srv.URL), discoveryTestSecret)
		if err == nil {
			t.Fatal("Discover() accepted an invalid-UTF-8 body, want an error")
		}
	})
}

// TestModelDiscoveryClientFailsClosedWhenDisabled pins the master switch:
// with discovery disabled the client errors out WITHOUT contacting the
// upstream — not even to check.
func TestModelDiscoveryClientFailsClosedWhenDisabled(t *testing.T) {
	var hits int32
	srv := discoveryOKServer(t, &hits)
	defer srv.Close()

	cfg := newDiscoveryTestConfig([]string{srv.URL}, discoveryInternalCIDRs)
	cfg.ModelDiscoveryEnabled = false
	client := newModelDiscoveryClient(cfg)
	_, err := client.Discover(context.Background(),
		newDiscoveryTestProvider(models.ProviderTypeOpenAICompatible, srv.URL), discoveryTestSecret)
	if err == nil {
		t.Fatal("Discover() with discovery disabled = nil, want the discovery-disabled error")
	}
	if got := atomic.LoadInt32(&hits); got != 0 {
		t.Errorf("upstream hits = %d, want 0 (fail closed before any egress)", got)
	}
}

// TestModelDiscoveryClientFailsClosedWhenNotAllowlisted pins the exact-URL
// allow-list at runtime: a provider URL that is not on the list fails closed
// with no upstream contact — including a same-host, different-port URL (no
// loose matching) and a missing allow-list entirely (absence of configuration
// fails closed even though Load would have rejected it).
func TestModelDiscoveryClientFailsClosedWhenNotAllowlisted(t *testing.T) {
	t.Run("different port is not allowlisted", func(t *testing.T) {
		var hits int32
		srv := discoveryOKServer(t, &hits)
		defer srv.Close()
		var otherHits int32
		other := discoveryOKServer(t, &otherHits)
		defer other.Close()

		// Allow-list the first server; discover against the second one.
		cfg := newDiscoveryTestConfig([]string{srv.URL}, discoveryInternalCIDRs)
		client := newModelDiscoveryClient(cfg)
		_, err := client.Discover(context.Background(),
			newDiscoveryTestProvider(models.ProviderTypeOpenAICompatible, other.URL), discoveryTestSecret)
		if err == nil {
			t.Fatal("Discover() against a non-allowlisted URL = nil, want the not-allowlisted error")
		}
		if got := atomic.LoadInt32(&otherHits); got != 0 {
			t.Errorf("non-allowlisted upstream hits = %d, want 0 (fail closed)", got)
		}
		if got := atomic.LoadInt32(&hits); got != 0 {
			t.Errorf("allowlisted upstream hits = %d, want 0", got)
		}
	})

	t.Run("missing allowlist fails closed even when enabled", func(t *testing.T) {
		var hits int32
		srv := discoveryOKServer(t, &hits)
		defer srv.Close()

		cfg := newDiscoveryTestConfig(nil, discoveryInternalCIDRs)
		client := newModelDiscoveryClient(cfg)
		_, err := client.Discover(context.Background(),
			newDiscoveryTestProvider(models.ProviderTypeOpenAICompatible, srv.URL), discoveryTestSecret)
		if err == nil {
			t.Fatal("Discover() with no allowlist = nil, want a fail-closed error")
		}
		if got := atomic.LoadInt32(&hits); got != 0 {
			t.Errorf("upstream hits = %d, want 0 (fail closed)", got)
		}
	})
}

// TestModelDiscoveryClientLoopbackRequiresInternalCIDRs pins the resolved-IP
// gate on the test peer itself: 127.0.0.1 is refused by default (loopback is
// never a public IP), accepted only when the operator explicitly allows the
// internal CIDR covering it, and still refused when the configured internal
// CIDRs do not cover the peer.
func TestModelDiscoveryClientLoopbackRequiresInternalCIDRs(t *testing.T) {
	t.Run("loopback blocked without internal CIDRs", func(t *testing.T) {
		var hits int32
		srv := discoveryOKServer(t, &hits)
		defer srv.Close()

		cfg := newDiscoveryTestConfig([]string{srv.URL}, nil)
		client := newModelDiscoveryClient(cfg)
		_, err := client.Discover(context.Background(),
			newDiscoveryTestProvider(models.ProviderTypeOpenAICompatible, srv.URL), discoveryTestSecret)
		if err == nil {
			t.Fatal("Discover() against loopback without internal CIDRs = nil, want a fail-closed error")
		}
		if got := atomic.LoadInt32(&hits); got != 0 {
			t.Errorf("upstream hits = %d, want 0 (loopback is never dialed by default)", got)
		}
	})

	t.Run("loopback allowed with matching internal CIDR", func(t *testing.T) {
		var hits int32
		srv := discoveryOKServer(t, &hits)
		defer srv.Close()

		cfg := newDiscoveryTestConfig([]string{srv.URL}, discoveryInternalCIDRs)
		client := newModelDiscoveryClient(cfg)
		res, err := client.Discover(context.Background(),
			newDiscoveryTestProvider(models.ProviderTypeOpenAICompatible, srv.URL), discoveryTestSecret)
		if err != nil {
			t.Fatalf("Discover() = %v, want nil", err)
		}
		if len(res.Models) != 2 {
			t.Errorf("models = %#v, want the 2 upstream IDs", res.Models)
		}
	})

	t.Run("internal CIDR that does not cover the peer is still blocked", func(t *testing.T) {
		var hits int32
		srv := discoveryOKServer(t, &hits)
		defer srv.Close()

		cfg := newDiscoveryTestConfig([]string{srv.URL}, []string{"10.0.0.0/8"})
		client := newModelDiscoveryClient(cfg)
		_, err := client.Discover(context.Background(),
			newDiscoveryTestProvider(models.ProviderTypeOpenAICompatible, srv.URL), discoveryTestSecret)
		if err == nil {
			t.Fatal("Discover() with a non-covering internal CIDR = nil, want a fail-closed error")
		}
		if got := atomic.LoadInt32(&hits); got != 0 {
			t.Errorf("upstream hits = %d, want 0", got)
		}
	})
}

// TestModelDiscoveryClientTimeoutRespectsContext pins that the discovery call
// is bounded and aborts when the caller's context deadline fires: the
// upstream stalls for 5s, the caller allows 500ms, and Discover must return
// an error promptly instead of waiting out the stall (the handler's 5s cap
// keeps a ctx-ignoring client failing this test cleanly rather than hanging).
func TestModelDiscoveryClientTimeoutRespectsContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(discoveryJSONBody("gpt-5")))
	}))
	defer srv.Close()

	cfg := newDiscoveryTestConfig([]string{srv.URL}, discoveryInternalCIDRs)
	client := newModelDiscoveryClient(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := client.Discover(ctx,
		newDiscoveryTestProvider(models.ProviderTypeOpenAICompatible, srv.URL), discoveryTestSecret)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("Discover() with a 500ms deadline and a stalled upstream = nil, want the timeout error (took %v)", elapsed)
	}
	if elapsed > 3*time.Second {
		t.Errorf("Discover() took %v despite a 500ms deadline, want it to abort promptly", elapsed)
	}
}

// TestModelDiscoveryClientRejectsInvalidProviderEndpoint pins that a provider
// definition without a usable base URL fails closed before any egress.
func TestModelDiscoveryClientRejectsInvalidProviderEndpoint(t *testing.T) {
	var hits int32
	srv := discoveryOKServer(t, &hits)
	defer srv.Close()

	cfg := newDiscoveryTestConfig([]string{srv.URL}, discoveryInternalCIDRs)
	client := newModelDiscoveryClient(cfg)
	_, err := client.Discover(context.Background(),
		newDiscoveryTestProvider(models.ProviderTypeOpenAICompatible, ""), discoveryTestSecret)
	if err == nil {
		t.Fatal("Discover() with an empty provider base URL = nil, want an error")
	}
	if got := atomic.LoadInt32(&hits); got != 0 {
		t.Errorf("upstream hits = %d, want 0 (fail closed)", got)
	}
}
