package api

// Instance-admin settings (plan §1): the two DEDICATED settings routes of
// the session persistent-storage slice.
//
//	GET/PUT /api/v1/instance/settings/session-storage  {enabled,min_storage_size,max_storage_size}
//	GET/PUT /api/v1/instance/settings/git-clone        {allowed_hosts}
//
// There is deliberately no generic key/value settings API: each setting
// has its own route, its own request shape and its own validation. Both
// routes sit under the /instance group's requireInstanceAdmin middleware —
// these are instance-level security/capacity decisions, never workspace
// decisions. The values persist in PostgreSQL (instance_setting,
// migration 0017), so every independently wired handler stack reads the
// same state; nothing is cached in the process.
//
// The provider model catalog is NOT touched here: PUT
// /model-providers/{id}/models remains the unique catalog write path.

import (
	"net/http"

	"github.com/Qatr-io/pacwai/internal/org"
)

// ---------- session-storage: enabled / min_storage_size / max_storage_size ----------

type putInstanceSessionStorageRequest struct {
	// Enabled is a pointer so a MISSING enabled field ({} ) is rejected as
	// required rather than silently reading as false; an explicit false is
	// the valid deactivation.
	Enabled *bool `json:"enabled"`
	// MinStorageSize / MaxStorageSize are pointers so an absent/null bound
	// is distinguishable from a value: both are required when enabled, and
	// both must be absent/null when disabled (the domain enforces the exact
	// rule and normalizes the quantities).
	MinStorageSize *string `json:"min_storage_size"`
	MaxStorageSize *string `json:"max_storage_size"`
}

// GetInstanceSessionStorageSettings returns the instance's persistent-
// session storage policy. A fresh installation reports the INITIAL state
// {enabled:false, min:null, max:null} — a GET never resurrects fixed
// defaults; the bounds are normalized Kubernetes quantities when enabled.
func (h *Handler) GetInstanceSessionStorageSettings(w http.ResponseWriter, r *http.Request) {
	settings, err := h.dom.GetInstanceSessionStorageSettings(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, settings)
}

// PutInstanceSessionStorageSettings validates and persists the instance
// policy as a FULL ATOMIC REPLACEMENT: enabled=true requires both bounds
// (positive, min<=max, normalized server-side — "2048Mi" stores as "2Gi");
// enabled=false requires both bounds absent/null and stores {false,null,
// null}. Any invalid PUT is rejected as a whole (422) and leaves the stored
// value untouched; neither a lowering of the maximum nor a deactivation
// modifies an existing PVC.
func (h *Handler) PutInstanceSessionStorageSettings(w http.ResponseWriter, r *http.Request) {
	var req putInstanceSessionStorageRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if req.Enabled == nil {
		writeErr(w, org.ErrInvalidf("enabled is required"))
		return
	}
	settings, err := h.dom.PutInstanceSessionStorageSettings(r.Context(), *req.Enabled, req.MinStorageSize, req.MaxStorageSize)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, settings)
}

// ---------- git-clone: allowed_hosts ----------

type putInstanceGitCloneRequest struct {
	// AllowedHosts is a pointer so a MISSING field is rejected as required
	// while an explicit empty array is the valid atomic fail-closed
	// replacement (plan §1).
	AllowedHosts *[]string `json:"allowed_hosts"`
}

// GetInstanceGitCloneSettings returns the HTTPS host allowlist for cloning
// with the personal PAT. The initial list is EMPTY: no host may receive the
// PAT until an admin has authorized it (fail-closed). Entries are canonical
// exact hosts ("host" or "host:port").
func (h *Handler) GetInstanceGitCloneSettings(w http.ResponseWriter, r *http.Request) {
	settings, err := h.dom.GetInstanceGitCloneSettings(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, settings)
}

// PutInstanceGitCloneSettings replaces the allowlist atomically with a
// validated list. Every entry must be a canonical exact host — no scheme,
// wildcard, path, credentials or whitespace (422 otherwise); the stored
// list is rejected as a whole, so a single bad entry never half-applies.
func (h *Handler) PutInstanceGitCloneSettings(w http.ResponseWriter, r *http.Request) {
	var req putInstanceGitCloneRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if req.AllowedHosts == nil {
		writeErr(w, org.ErrInvalidf("allowed_hosts is required"))
		return
	}
	settings, err := h.dom.PutInstanceGitCloneSettings(r.Context(), *req.AllowedHosts)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, settings)
}
