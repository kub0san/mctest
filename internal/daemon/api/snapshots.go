package api

import (
	"context"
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
	// before any operation is recorded.
	if _, err := h.Lifecycle.Get(r.Context(), id); err != nil {
		writeServiceError(w, err)
		return
	}
	// The copy runs as a detached operation: a client timeout must not cancel it.
	op, err := h.Lifecycle.RunDetachedLocked(r.Context(), id, "snapshot_capture", func(ctx context.Context) error {
		_, err := h.Baselines.CaptureStopped(ctx, id, baseline.KindSnapshot)
		return err
	})
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, op)
}
