package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// S11b routes are part of the public API contract. Building the router does
// not require a database or a runner; the walk only records registered routes.
func TestSessionWorkspaceRoutesRegistered(t *testing.T) {
	h := &Handler{}
	want := map[string]bool{
		http.MethodGet + " /api/v1/projects/{id}/agent-sessions/{sessionId}/files":          false,
		http.MethodGet + " /api/v1/projects/{id}/agent-sessions/{sessionId}/files/content":  false,
		http.MethodPut + " /api/v1/projects/{id}/agent-sessions/{sessionId}/files":          false,
		http.MethodDelete + " /api/v1/projects/{id}/agent-sessions/{sessionId}/files":       false,
		http.MethodPost + " /api/v1/projects/{id}/agent-sessions/{sessionId}/files/discard": false,
		http.MethodPost + " /api/v1/projects/{id}/agent-sessions/{sessionId}/push/draft":    false,
		http.MethodPost + " /api/v1/projects/{id}/agent-sessions/{sessionId}/push":          false,
	}
	routes, ok := h.Routes().(chi.Routes)
	if !ok {
		t.Fatal("API router does not expose chi route metadata")
	}
	chi.Walk(routes, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		route = strings.TrimSuffix(route, "/")
		key := method + " " + route
		if _, ok := want[key]; ok {
			want[key] = true
		}
		return nil
	})
	for route, found := range want {
		if !found {
			t.Errorf("missing S11b route %s", route)
		}
	}
}
