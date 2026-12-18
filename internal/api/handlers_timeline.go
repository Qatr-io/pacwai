package api

import (
	"net/http"
	"net/url"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/Qatr-io/pacwai/internal/org"
)

// ---------- seed timeline (M2 S8) ----------
//
// Read endpoints behind the console's Seed page: the run timeline (all
// stages, oldest first), one run's event stream, and a run's approval
// history. Scope is the seed's project (projectScope enforces project
// visibility — private projects stay member-only); the run-scoped reads
// also verify run-belongs-to-seed so a foreign run id 404s.

// Event-page bounds (S8 review M-2): the pod write path is unthrottled,
// so the events read is capped. The console renders the first page;
// keyset paging (?after=<last id>) is the escape hatch for verbose runs.
const (
	defaultEventLimit = 500
	maxEventLimit     = 1000
)

// queryInt64 reads an optional int64 query param (def when absent).
func queryInt64(q url.Values, key string, def int64) (int64, error) {
	v := q.Get(key)
	if v == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, org.ErrInvalidf("invalid %s %q", key, v)
	}
	return n, nil
}

// ListSeedRuns returns a seed's run timeline.
func (h *Handler) ListSeedRuns(w http.ResponseWriter, r *http.Request) {
	_, _, sd, err := h.seedScope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	runs, err := h.dom.ListSeedRuns(r.Context(), sd.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs})
}

// ListRunEvents returns one run's event timeline (append order),
// keyset-paginated: ?after=<id> (exclusive, default 0 = from the
// beginning) and ?limit= (1..1000, default 500).
func (h *Handler) ListRunEvents(w http.ResponseWriter, r *http.Request) {
	_, _, sd, err := h.seedScope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	runID := chi.URLParam(r, "runId")
	if err := h.dom.EnsureRunInSeed(r.Context(), sd.ID, runID); err != nil {
		writeErr(w, err)
		return
	}
	q := r.URL.Query()
	after, err := queryInt64(q, "after", 0)
	if err != nil {
		writeErr(w, err)
		return
	}
	limit, err := queryInt64(q, "limit", defaultEventLimit)
	if err != nil {
		writeErr(w, err)
		return
	}
	if after < 0 || limit < 1 || limit > maxEventLimit {
		writeErr(w, org.ErrInvalidf("after must be >= 0 and limit between 1 and %d", maxEventLimit))
		return
	}
	events, err := h.dom.ListRunEvents(r.Context(), runID, after, int(limit))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events})
}

// ListRunApprovals returns the approvals opened on a run (gate history).
func (h *Handler) ListRunApprovals(w http.ResponseWriter, r *http.Request) {
	_, _, sd, err := h.seedScope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	runID := chi.URLParam(r, "runId")
	if err := h.dom.EnsureRunInSeed(r.Context(), sd.ID, runID); err != nil {
		writeErr(w, err)
		return
	}
	approvals, err := h.dom.ListRunApprovals(r.Context(), runID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"approvals": approvals})
}
