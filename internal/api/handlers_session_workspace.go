package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/Qatr-io/pacwai/internal/domain"
	"github.com/Qatr-io/pacwai/internal/org"
)

// ---------- session workspace files + push-to-seed (M2 S11b) ----------
//
// Two scope layers, both required:
//
//   - the route is project-anchored, so projectScope enforces project
//     visibility for every caller;
//   - the domain call is owner-scoped (user_id + project_id) and re-runs the
//     strict session access gate (active user, active workspace, project
//     member, workspace member, running pod), so a foreign session 404s even
//     for a project maintainer. The session stays personal; only what it
//     pushes into a seed is project-visible.
//
// Reads need ownership alone. The mutating routes (write, delete, discard,
// capture, push) additionally require canEditProject, so a project viewer
// can look at a workspace they own but never change it or push it.
//
// Nothing here puts a credential in a URL: the file path travels as an
// encoded query parameter and the content as a JSON body.

type putSessionFileReq struct {
	Content string `json:"content"`
}

type discardSessionFilesReq struct {
	Path *string `json:"path"`
}

type pushSessionSeedReq struct {
	Title              *string `json:"title"`
	Summary            *string `json:"summary"`
	AcceptanceCriteria *string `json:"acceptance_criteria"`
	SeedID             *string `json:"seed_id"`
	PolicyDefinitionID *string `json:"policy_definition_id"`
}

// requireSessionWorkspaceEdit resolves the project scope for a MUTATING
// session-workspace route: project visibility, then the edit role
// (developer, maintainer or workspace admin). Viewers are read-only.
func (h *Handler) requireSessionWorkspaceEdit(r *http.Request) (*org.Scope, *domain.ProjectWithRole, error) {
	scope, pw, err := h.projectScope(r, chi.URLParam(r, "id"))
	if err != nil {
		return nil, nil, err
	}
	if !canEditProject(scope, pw) {
		return nil, nil, org.ErrForbiddenf("project developer required")
	}
	return scope, pw, nil
}

// sessionFilePath reads the required ?path= parameter. Read, write and
// delete all name one file: the workspace root is not a file, so an empty
// path is a 422 here (the listing and discard routes accept it and mean the
// root — the domain decides what each route allows).
func sessionFilePath(r *http.Request) (string, error) {
	p := r.URL.Query().Get("path")
	if p == "" {
		return "", org.ErrInvalidf("path query parameter is required")
	}
	return p, nil
}

// emptyToNil treats "" as "not supplied" (the createSeedReq convention).
func emptyToNil(in *string) *string {
	if in == nil || *in == "" {
		return nil
	}
	return in
}

// ListSessionFiles lists one directory of the caller's session workspace
// (an empty path lists the root).
func (h *Handler) ListSessionFiles(w http.ResponseWriter, r *http.Request) {
	if _, _, err := h.projectScope(r, chi.URLParam(r, "id")); err != nil {
		writeErr(w, err)
		return
	}
	files, err := h.dom.ListSessionFiles(r.Context(), actorID(r), chi.URLParam(r, "id"),
		chi.URLParam(r, "sessionId"), r.URL.Query().Get("path"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": files})
}

// ReadSessionFile returns one file's contents from the caller's session
// workspace.
func (h *Handler) ReadSessionFile(w http.ResponseWriter, r *http.Request) {
	if _, _, err := h.projectScope(r, chi.URLParam(r, "id")); err != nil {
		writeErr(w, err)
		return
	}
	p, err := sessionFilePath(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	file, err := h.dom.ReadSessionFile(r.Context(), actorID(r), chi.URLParam(r, "id"),
		chi.URLParam(r, "sessionId"), p)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"file": file})
}

// WriteSessionFile creates or replaces one file in the caller's session
// workspace (developer+). A successful write invalidates the draft.
func (h *Handler) WriteSessionFile(w http.ResponseWriter, r *http.Request) {
	if _, _, err := h.requireSessionWorkspaceEdit(r); err != nil {
		writeErr(w, err)
		return
	}
	p, err := sessionFilePath(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	var req putSessionFileReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	file, err := h.dom.WriteSessionFile(r.Context(), actorID(r), chi.URLParam(r, "id"),
		chi.URLParam(r, "sessionId"), p, req.Content)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"file": file})
}

// DeleteSessionFile removes one file from the caller's session workspace
// (developer+; 404 when it is already gone).
func (h *Handler) DeleteSessionFile(w http.ResponseWriter, r *http.Request) {
	if _, _, err := h.requireSessionWorkspaceEdit(r); err != nil {
		writeErr(w, err)
		return
	}
	p, err := sessionFilePath(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	if err := h.dom.DeleteSessionFile(r.Context(), actorID(r), chi.URLParam(r, "id"),
		chi.URLParam(r, "sessionId"), p); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// DiscardSessionFiles throws the session's uncommitted changes away
// (developer+). The body's path is optional: absent or empty means the whole
// workspace, a value means that subtree.
func (h *Handler) DiscardSessionFiles(w http.ResponseWriter, r *http.Request) {
	if _, _, err := h.requireSessionWorkspaceEdit(r); err != nil {
		writeErr(w, err)
		return
	}
	var req discardSessionFilesReq
	if err := decodeJSONOptional(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	p := ""
	if req.Path != nil {
		p = *req.Path
	}
	if err := h.dom.DiscardSessionFiles(r.Context(), actorID(r), chi.URLParam(r, "id"),
		chi.URLParam(r, "sessionId"), p); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// CaptureSessionDraft captures the session's current workspace diff as the
// owner's review snapshot (developer+): bounded, secret-scanned and stored
// against the session. An invalidating file mutation drops it again.
func (h *Handler) CaptureSessionDraft(w http.ResponseWriter, r *http.Request) {
	if _, _, err := h.requireSessionWorkspaceEdit(r); err != nil {
		writeErr(w, err)
		return
	}
	draft, err := h.dom.CaptureSessionDraft(r.Context(), actorID(r), chi.URLParam(r, "id"),
		chi.URLParam(r, "sessionId"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"draft": draft})
}

// PushSessionSeed turns the captured draft into project work (developer+):
// a new staged seed, or an attachment to an existing one of the project.
// Only the supplied fields go to the domain — an omitted title, summary,
// acceptance criteria, seed or policy definition is "not supplied", never an
// empty override.
func (h *Handler) PushSessionSeed(w http.ResponseWriter, r *http.Request) {
	if _, _, err := h.requireSessionWorkspaceEdit(r); err != nil {
		writeErr(w, err)
		return
	}
	var req pushSessionSeedReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	sd, err := h.dom.PushSessionDraft(r.Context(), actorID(r), chi.URLParam(r, "id"),
		chi.URLParam(r, "sessionId"), domain.SessionPushFields{
			Title:              req.Title,
			Summary:            req.Summary,
			AcceptanceCriteria: req.AcceptanceCriteria,
			SeedID:             emptyToNil(req.SeedID),
			PolicyDefinitionID: emptyToNil(req.PolicyDefinitionID),
		})
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"seed": sd})
}
