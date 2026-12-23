// Instance-admin AI endpoint policy (instance settings slice).
//
//	GET/PUT /api/v1/instance/settings/ai-endpoints  {endpoints:[{provider_id,base_url}]}
//
// Like the session-storage and git-clone settings, this is one DEDICATED
// route under the /instance group's requireInstanceAdmin middleware — there
// is no generic key/value settings API. The policy persists in PostgreSQL
// (instance_setting, dedicated key), so every independently wired handler
// stack reads the same state; nothing is cached in the process.
//
// The JSON shape is exact: {endpoints:[{provider_id,base_url}]} — no
// enabled/allowed fields, membership in the list IS the allow decision. PUT
// is a FULL ATOMIC REPLACEMENT: an explicit [] is the valid deny-all policy,
// a missing/null endpoints field is invalid (422), and every entry is
// validated and canonicalized through config.CanonicalAIBaseURL before the
// row is written; provider IDs also reject whitespace/control characters. A
// rejected PUT leaves the prior policy untouched.

package api

import (
	"net/http"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

type putInstanceAIEndpointsRequest struct {
	// Endpoints is a pointer so a MISSING (or null) endpoints field is
	// rejected as required rather than silently reading as an empty policy;
	// an explicit [] is the valid deny-all replacement.
	Endpoints *[]models.AIAgentEndpoint `json:"endpoints"`
}

// GetInstanceAIEndpoints returns the instance AI endpoint policy. A fresh
// installation (no instance_setting row) reports the EMPTY, non-nil list —
// the fail-closed initial state; the GET never creates a row. Stored values
// are re-validated and re-canonicalized on read, so a policy written outside
// the API that no longer validates fails closed instead of authorizing an
// endpoint.
func (h *Handler) GetInstanceAIEndpoints(w http.ResponseWriter, r *http.Request) {
	settings, err := h.dom.GetInstanceAIEndpoints(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, settings)
}

// PutInstanceAIEndpoints replaces the endpoint policy atomically with a
// validated list. Provider IDs need not exist in model_provider (the
// endpoint policy and the provider catalog are separate concerns); each
// entry must carry a non-empty provider_id without whitespace/control
// characters and a valid HTTPS base URL (duplicate provider IDs are rejected),
// and the whole list
// is rejected as one unit on any invalid entry (422) so a bad entry never
// half-applies. Valid base URLs are canonicalized before returning and
// persisting; endpoint order is preserved.
func (h *Handler) PutInstanceAIEndpoints(w http.ResponseWriter, r *http.Request) {
	var req putInstanceAIEndpointsRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if req.Endpoints == nil {
		writeErr(w, org.ErrInvalidf("endpoints is required"))
		return
	}
	settings, err := h.dom.PutInstanceAIEndpoints(r.Context(), *req.Endpoints)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, settings)
}
