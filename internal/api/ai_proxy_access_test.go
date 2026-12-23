package api

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Qatr-io/pacwai/internal/auth"
	"github.com/Qatr-io/pacwai/internal/org"
)

const aiProxyAccessTestToken = auth.AIPrefix + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestRequireAIProxyResolvesStateBeforeHandler(t *testing.T) {
	wantState := &aiProxyUpstreamState{
		BaseURL:      "https://upstream.example/v1",
		ProviderType: "openai_compatible",
		Credential:   "current-upstream-credential",
	}
	var gotToken string
	h := &Handler{
		aiProxyResolver: func(_ *http.Request, token string) (*aiProxyUpstreamState, error) {
			gotToken = token
			return wantState, nil
		},
	}

	nextCalled := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nextCalled = true
		gotState, ok := aiProxyStateFromRequest(r)
		if !ok || gotState != wantState {
			t.Errorf("handler state = (%p, %t), want the resolved state %p", gotState, ok, wantState)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/ai-proxy/messages", nil)
	req.Header.Set("Authorization", "Bearer "+aiProxyAccessTestToken)
	rec := httptest.NewRecorder()

	h.requireAIProxy(next).ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body = %q", rec.Code, rec.Body.String())
	}
	if !nextCalled {
		t.Fatal("handler was not called after successful AI proxy resolution")
	}
	if gotToken != aiProxyAccessTestToken {
		t.Errorf("resolver token = %q, want the parsed opaque token", gotToken)
	}
}

func TestRequireAIProxyLogsRefusalWithoutCredential(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)

	h := &Handler{aiProxyResolver: func(_ *http.Request, _ string) (*aiProxyUpstreamState, error) {
		return nil, org.ErrConflictf("reservation expired")
	}}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/ai-proxy/messages?token=must-not-be-logged", nil)
	req.Header.Set("Authorization", "Bearer "+aiProxyAccessTestToken)
	rec := httptest.NewRecorder()
	h.requireAIProxy(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("handler must not be called after a refused resolution")
	})).ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if got := logs.String(); strings.Contains(got, aiProxyAccessTestToken) || strings.Contains(got, "must-not-be-logged") {
		t.Fatalf("authorization log contains a credential or query: %q", got)
	}
	if !strings.Contains(logs.String(), "reservation expired") {
		t.Fatalf("authorization log does not contain the resolver error: %q", logs.String())
	}
}

func TestRequireAIProxyFailsClosed(t *testing.T) {
	t.Run("invalid token never invokes resolver", func(t *testing.T) {
		resolverCalls := 0
		h := &Handler{
			aiProxyResolver: func(_ *http.Request, _ string) (*aiProxyUpstreamState, error) {
				resolverCalls++
				return &aiProxyUpstreamState{}, nil
			},
		}
		nextCalled := false
		req := httptest.NewRequest(http.MethodPost, "/api/v1/ai-proxy/messages", nil)
		req.Header.Set("Authorization", "Bearer login-token")
		rec := httptest.NewRecorder()

		h.requireAIProxy(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { nextCalled = true })).ServeHTTP(rec, req)

		if rec.Code != http.StatusUnauthorized || nextCalled || resolverCalls != 0 {
			t.Fatalf("status = %d, nextCalled = %t, resolverCalls = %d; want 401, false, 0", rec.Code, nextCalled, resolverCalls)
		}
	})

	t.Run("resolver rejection does not reach handler", func(t *testing.T) {
		h := &Handler{
			aiProxyResolver: func(_ *http.Request, _ string) (*aiProxyUpstreamState, error) {
				return nil, org.ErrConflictf("reservation expired")
			},
		}
		nextCalled := false
		req := httptest.NewRequest(http.MethodPost, "/api/v1/ai-proxy/messages", nil)
		req.Header.Set("X-Api-Key", aiProxyAccessTestToken)
		rec := httptest.NewRecorder()

		h.requireAIProxy(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { nextCalled = true })).ServeHTTP(rec, req)

		if rec.Code != http.StatusUnauthorized || nextCalled {
			t.Fatalf("status = %d, nextCalled = %t; want 401, false", rec.Code, nextCalled)
		}
	})

	t.Run("raw resolver failure is unavailable", func(t *testing.T) {
		h := &Handler{aiProxyResolver: func(_ *http.Request, _ string) (*aiProxyUpstreamState, error) {
			return nil, errors.New("database unavailable")
		}}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/ai-proxy/messages", nil)
		req.Header.Set("Authorization", "Bearer "+aiProxyAccessTestToken)
		rec := httptest.NewRecorder()
		h.requireAIProxy(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Fatal("handler must not be called after an infrastructure failure")
		})).ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
	})

	t.Run("nil state is unavailable", func(t *testing.T) {
		h := &Handler{aiProxyResolver: func(_ *http.Request, _ string) (*aiProxyUpstreamState, error) {
			return nil, nil
		}}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/ai-proxy/messages", nil)
		req.Header.Set("Authorization", "Bearer "+aiProxyAccessTestToken)
		rec := httptest.NewRecorder()
		h.requireAIProxy(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Fatal("handler must not be called without resolved state")
		})).ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
	})

	t.Run("missing resolver is unavailable", func(t *testing.T) {
		h := &Handler{}
		nextCalled := false
		req := httptest.NewRequest(http.MethodPost, "/api/v1/ai-proxy/messages", nil)
		req.Header.Set("Authorization", "Bearer "+aiProxyAccessTestToken)
		rec := httptest.NewRecorder()

		h.requireAIProxy(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { nextCalled = true })).ServeHTTP(rec, req)

		if rec.Code != http.StatusServiceUnavailable || nextCalled {
			t.Fatalf("status = %d, nextCalled = %t; want 503, false", rec.Code, nextCalled)
		}
	})
}
