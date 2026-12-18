// S5-b' internal report endpoints: the sandboxed agent pod (S5-c K8s
// runner) reports timeline entries and artifacts with a run-scoped GSA
// token (design §6 — the pod holds no session and no PAT).
package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/Qatr-io/pacwai/internal/auth"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// gsaCtxKey types the context slot for GSA claims, mirroring the
// ctxKeyType/ctxKeyActor pattern in internal/auth (a dedicated type keeps
// the GSA claims from colliding with the actor context keys).
type gsaCtxKey int

const ctxKeyGSA gsaCtxKey = iota

// gsaClaims returns the run-scoped GSA claims injected by requireGSA.
func gsaClaims(ctx context.Context) (*auth.GSAClaims, error) {
	c, ok := ctx.Value(ctxKeyGSA).(*auth.GSAClaims)
	if !ok || c == nil {
		return nil, errors.New("no gsa claims")
	}
	return c, nil
}

// requireGSA authenticates internal runner requests with a run-scoped GSA
// token: Bearer gsa_… only (no session cookie, no PAT). The run-SCOPE
// check is NOT here: chi.URLParam is only populated for handlers (route
// middleware sees an empty RouteContext), so gsaRunMatch enforces it in
// the handlers below.
func (h *Handler) requireGSA(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hdr := r.Header.Get("Authorization")
		if !strings.HasPrefix(hdr, "Bearer ") {
			http.Error(w, `{"error":{"code":"unauthenticated","message":"missing or invalid credentials"}}`, http.StatusUnauthorized)
			return
		}
		token := strings.TrimSpace(strings.TrimPrefix(hdr, "Bearer "))
		claims, err := h.gsa.Parse(token)
		if err != nil {
			// Same opaque 401 as a missing credential — do not leak why
			// (expiry vs signature vs typ) to the caller.
			http.Error(w, `{"error":{"code":"unauthenticated","message":"missing or invalid credentials"}}`, http.StatusUnauthorized)
			return
		}
		ctx := context.WithValue(r.Context(), ctxKeyGSA, claims)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// gsaRunMatch enforces the token's run scope against the URL's run_id: a
// token for run A can never write to run B. The RunID != "" guard keeps the
// comparison fail-closed should these handlers ever be mounted on a route
// without the {run_id} param (both sides would be "" and match). Handler-
// side because chi.URLParam is empty in route middleware — see requireGSA.
func gsaRunMatch(r *http.Request) bool {
	claims, err := gsaClaims(r.Context())
	return err == nil && claims != nil && claims.RunID != "" && claims.RunID == chi.URLParam(r, "run_id")
}

// reportRunEventReq is the body of POST /internal/runs/{run_id}/events.
// Payload is a free-form JSON object stored as-is (the timeline consumer
// interprets it per kind) — map[string]any keeps it schema-free without a
// second decode pass.
type reportRunEventReq struct {
	Kind    string         `json:"kind"`
	Payload map[string]any `json:"payload"`
}

// ReportRunEvent appends one timeline entry to the URL's run (pod report,
// S5-b').
func (h *Handler) ReportRunEvent(w http.ResponseWriter, r *http.Request) {
	if !gsaRunMatch(r) {
		writeErr(w, org.ErrForbiddenf("token run does not match the URL"))
		return
	}
	var req reportRunEventReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if req.Kind != models.RunEventLog && req.Kind != models.RunEventStageOutput {
		writeErr(w, org.ErrInvalidf("kind must be %q or %q", models.RunEventLog, models.RunEventStageOutput))
		return
	}
	// run_event.payload is jsonb NOT NULL — a missing payload would be a
	// DB-level failure, so reject it here.
	if req.Payload == nil {
		writeErr(w, org.ErrInvalidf("payload is required"))
		return
	}
	if err := h.dom.ReportRunEvent(r.Context(), chi.URLParam(r, "run_id"), req.Kind, req.Payload); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// reportRunArtifactReq is the body of POST /internal/runs/{run_id}/artifact.
type reportRunArtifactReq struct {
	Output map[string]any `json:"output"`
}

// ReportRunArtifact stores the pod-reported artifact on the URL's run
// (pod report, S5-b'). The engine's success path rewrites the same value
// when it applies the run outcome (idempotent).
func (h *Handler) ReportRunArtifact(w http.ResponseWriter, r *http.Request) {
	if !gsaRunMatch(r) {
		writeErr(w, org.ErrForbiddenf("token run does not match the URL"))
		return
	}
	var req reportRunArtifactReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if len(req.Output) == 0 {
		writeErr(w, org.ErrInvalidf("output must be a non-empty object"))
		return
	}
	if err := h.dom.ReportRunArtifact(r.Context(), chi.URLParam(r, "run_id"), req.Output); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
