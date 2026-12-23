package api

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

var aiProxyRouteContract = map[string]string{
	"/api/v1/ai-proxy/messages":         "messages",
	"/api/v1/ai-proxy/responses":        "responses",
	"/api/v1/ai-proxy/chat/completions": "chat/completions",
}

func TestAIProxyRoutesRegisteredWithDedicatedMiddleware(t *testing.T) {
	routes, ok := (&Handler{}).Routes().(chi.Routes)
	if !ok {
		t.Fatal("API router does not expose chi route metadata")
	}

	seen := make(map[string]bool, len(aiProxyRouteContract))
	if err := chi.Walk(routes, func(method, route string, _ http.Handler, middlewares ...func(http.Handler) http.Handler) error {
		if !strings.Contains(route, "/ai-proxy") {
			return nil
		}
		key := method + " " + route
		if _, want := aiProxyRouteContract[route]; !want || method != http.MethodPost {
			t.Errorf("unexpected AI proxy route %s", key)
			return nil
		}
		seen[key] = true

		var dedicated int
		for _, middleware := range middlewares {
			if middleware == nil {
				continue
			}
			fn := runtime.FuncForPC(reflect.ValueOf(middleware).Pointer())
			name := ""
			if fn != nil {
				name = fn.Name()
			}
			if strings.Contains(name, "requireAIProxy") {
				dedicated++
			}
			if strings.Contains(name, "loadActor") || strings.Contains(name, "requireGSA") ||
				(strings.Contains(name, "Authenticator") && strings.Contains(name, "Middleware")) {
				t.Errorf("AI proxy route %s inherits session/GSA middleware %s", key, name)
			}
		}
		if dedicated != 1 {
			t.Errorf("AI proxy route %s has %d requireAIProxy middlewares, want exactly 1", key, dedicated)
		}
		return nil
	}); err != nil {
		t.Fatalf("walking API routes: %v", err)
	}

	for route := range aiProxyRouteContract {
		key := http.MethodPost + " " + route
		if !seen[key] {
			t.Errorf("missing AI proxy route %s", key)
		}
	}
}

func TestAIProxyRoutesRejectMissingOrInvalidTokenBeforeSessionAuth(t *testing.T) {
	router := (&Handler{}).Routes()
	for path := range aiProxyRouteContract {
		for _, tc := range []struct {
			name   string
			header http.Header
		}{
			{name: "missing token"},
			{name: "login token", header: http.Header{"Authorization": []string{"Bearer login-token"}}},
			{name: "PAT token", header: http.Header{"X-Api-Key": []string{"pat-token"}}},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, path, nil)
				for name, values := range tc.header {
					for _, value := range values {
						req.Header.Add(name, value)
					}
				}
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				if rec.Code != http.StatusUnauthorized {
					t.Fatalf("POST %s with %s: status = %d, want 401; body = %q", path, tc.name, rec.Code, rec.Body.String())
				}
			})
		}
	}
}
