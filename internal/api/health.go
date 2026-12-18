package api

import (
	"context"
	"net/http"
	"time"
)

// Health reports process and database liveness for K8s probes.
// It is intentionally unauthenticated: probes run without a session,
// and a failing DB ping is the whole point of the endpoint.
func (h *Handler) Health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := h.pool.Ping(ctx); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": map[string]string{
				"code":    "database_unavailable",
				"message": "database ping failed",
			},
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}
