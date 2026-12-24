package api

import (
	"net/http"

	"mctest/internal/daemon"
)

// DiagnosticsAPI serves the doctor report and bounded log search for one
// instance. Both routes are owner-scoped exactly like GET /instances/{id}/logs.
type DiagnosticsAPI struct {
	S *Server
	D *daemon.Diagnostics
}

// RegisterRoutes mounts the diagnostics endpoints.
func (h *DiagnosticsAPI) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/instances/{id}/diagnostics", h.doctor)
	mux.HandleFunc("GET /api/v1/instances/{id}/logs/search", h.searchLogs)
}

func (h *DiagnosticsAPI) doctor(w http.ResponseWriter, r *http.Request) {
	inst, err := h.S.Lifecycle.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	rep, err := h.D.Doctor(r.Context(), inst.ID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

// searchLogs reads q and cursor; q is required so an empty query cannot dump
// the whole log through the search path.
func (h *DiagnosticsAPI) searchLogs(w http.ResponseWriter, r *http.Request) {
	inst, err := h.S.Lifecycle.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	q := r.URL.Query().Get("q")
	if q == "" {
		fail(w, "INVALID_REQUEST: q is required")
		return
	}
	cursor, err := queryInt64(r, "cursor", 0)
	if err != nil {
		fail(w, "INVALID_REQUEST: cursor must be a non-negative integer")
		return
	}
	limit, err := queryInt(r, "limit", logLimitDefault, logLimitMax)
	if err != nil {
		fail(w, "INVALID_REQUEST: limit must be a positive integer")
		return
	}
	chunk, err := h.D.SearchLogs(r.Context(), inst.ID, q, cursor, limit)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, chunk)
}
