package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// ---------- approvals (M2 S4) ----------

// approvalAction maps the {action} URL param to a decision.
func approvalAction(action string) (string, error) {
	switch action {
	case "approve":
		return models.ApprovalApproved, nil
	case "decline":
		return models.ApprovalDeclined, nil
	case "changes_requested":
		return models.ApprovalChangesRequested, nil
	default:
		return "", org.ErrInvalidf("invalid action %q (approve|decline|changes_requested)", action)
	}
}

// ListWSApprovals lists a workspace's approvals (soonest deadline first;
// ?status= filters, unknown values are a 422 from the domain).
func (h *Handler) ListWSApprovals(w http.ResponseWriter, r *http.Request) {
	scope, err := h.resolveScope(r, chi.URLParam(r, "ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	approvals, err := h.dom.ListWSApprovals(r.Context(), scope.Workspace.ID,
		r.URL.Query().Get("status"), actorID(r), scope.IsWSAdmin())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"approvals": approvals})
}

type decideApprovalReq struct {
	DecisionNote *string `json:"decision_note"`
}

// DecideApproval records one decision on a pending approval
// (POST /approvals/{id}/{action}). The JSON body is optional:
// {"decision_note": "..."} — an empty body means no note.
func (h *Handler) DecideApproval(w http.ResponseWriter, r *http.Request) {
	decision, err := approvalAction(chi.URLParam(r, "action"))
	if err != nil {
		writeErr(w, err)
		return
	}
	var req decideApprovalReq
	if err := decodeJSONOptional(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	// The approval anchors the scope: unknown → 404, then workspace
	// membership is enforced (ref accepts wsp_ ids).
	c, err := h.dom.GetApprovalContext(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	scope, err := h.resolveScope(r, c.WorkspaceID)
	if err != nil {
		writeErr(w, err)
		return
	}
	ap, err := h.dom.DecideApproval(r.Context(), c.Approval.ID, actorID(r), decision,
		req.DecisionNote, scope.IsWSAdmin())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"approval": ap})
}
