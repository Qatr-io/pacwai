package api

import (
	"net/http"
	"strings"
)

// RootHandler dispatches the API without http.ServeMux's path cleaning. The
// IDE proxy must see the original escaped path so it can reject encoded
// traversal instead of letting an outer mux rewrite it into a different route.
// The console remains the fallback for every non-API request.
func RootHandler(apiHandler, consoleHandler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") {
			apiHandler.ServeHTTP(w, r)
			return
		}
		consoleHandler.ServeHTTP(w, r)
	})
}
