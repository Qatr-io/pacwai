package api

import (
	"net/http"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestProviderRoutesRegistered(t *testing.T) {
	h := &Handler{}
	want := map[string]bool{
		http.MethodGet + " /api/v1/model-provider-presets": false,

		http.MethodGet + " /api/v1/projects/{id}/model-providers":                              false,
		http.MethodPost + " /api/v1/projects/{id}/model-providers":                             false,
		http.MethodGet + " /api/v1/projects/{id}/model-providers/effective":                    false,
		http.MethodPut + " /api/v1/projects/{id}/model-providers/{providerId}/key-override":    false,
		http.MethodDelete + " /api/v1/projects/{id}/model-providers/{providerId}/key-override": false,

		http.MethodGet + " /api/v1/me/model-providers":                              false,
		http.MethodPost + " /api/v1/me/model-providers":                             false,
		http.MethodGet + " /api/v1/me/model-providers/effective":                    false,
		http.MethodPut + " /api/v1/me/model-providers/{providerId}/key-override":    false,
		http.MethodDelete + " /api/v1/me/model-providers/{providerId}/key-override": false,

		http.MethodGet + " /api/v1/workspaces/{ref}/model-providers/effective":                    false,
		http.MethodPut + " /api/v1/workspaces/{ref}/model-providers/{providerId}/key-override":    false,
		http.MethodDelete + " /api/v1/workspaces/{ref}/model-providers/{providerId}/key-override": false,

		http.MethodPut + " /api/v1/instance/model-providers/{providerId}/key-override":    false,
		http.MethodDelete + " /api/v1/instance/model-providers/{providerId}/key-override": false,
	}

	routes, ok := h.Routes().(chi.Routes)
	if !ok {
		t.Fatal("API router does not expose chi route metadata")
	}
	if err := chi.Walk(routes, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		route = strings.TrimSuffix(route, "/")
		key := method + " " + route
		if _, ok := want[key]; ok {
			want[key] = true
		}
		return nil
	}); err != nil {
		t.Fatalf("walking API routes: %v", err)
	}

	var missing []string
	for route, found := range want {
		if !found {
			missing = append(missing, route)
		}
	}
	sort.Strings(missing)
	for _, route := range missing {
		t.Errorf("missing provider route %s", route)
	}
}
