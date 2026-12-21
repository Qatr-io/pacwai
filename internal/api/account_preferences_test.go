package api

// Account-preference and personal-secrets routes are part of the public API
// contract (planned feature: PATCH /api/v1/me accepts preferred_agent; the
// personal secrets surface is list/create/delete under /me/secrets).
//
// Like TestSessionWorkspaceRoutesRegistered, building the router does not
// require a database or a runner; the walk only records registered routes.
// The handler BEHAVIOUR behind these routes is pinned at the domain gate
// (internal/domain validatePreferredAgent) and the runner injection
// (internal/runner buildSessionPod) — the pure seams this package can reach
// without a cluster or a database.

import (
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestAccountPreferenceAndSecretRoutesRegistered(t *testing.T) {
	h := &Handler{}
	want := map[string]bool{
		http.MethodPatch + " /api/v1/me":                 false,
		http.MethodGet + " /api/v1/me/secrets":           false,
		http.MethodPost + " /api/v1/me/secrets":          false,
		http.MethodDelete + " /api/v1/me/secrets/{kind}": false,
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
			t.Errorf("missing account route %s", route)
		}
	}
}
