package api

import (
	"net/http"

	"mctest/internal/baseline"
	"mctest/internal/instance"
)

// SnapshotsAPI captures a world snapshot of one stopped instance.
type SnapshotsAPI struct {
	Lifecycle *instance.Lifecycle
	Baselines *baseline.Baselines
}

// RegisterRoutes mounts the snapshot endpoint on mux.
func (h *SnapshotsAPI) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/instances/{id}/snapshot", h.create)
}

func (h *SnapshotsAPI) create(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// Get enforces the owner matrix (agents: own temporary instances only)
	// before the capture reads any files.
	if _, err := h.Lifecycle.Get(r.Context(), id); err != nil {
		writeServiceError(w, err)
		return
	}
	bl, err := h.Baselines.CaptureStopped(r.Context(), id, baseline.KindSnapshot)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, bl)
}
