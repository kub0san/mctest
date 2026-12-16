package api

import (
	"net/http"

	"mctest/internal/instance"
)

// LifecycleAPI serves start/stop/restart for one instance.
type LifecycleAPI struct {
	Lifecycle *instance.Lifecycle
}

// RegisterRoutes mounts the lifecycle endpoints on mux.
func (h *LifecycleAPI) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/instances/{id}/start", h.start)
	mux.HandleFunc("POST /api/v1/instances/{id}/stop", h.stop)
	mux.HandleFunc("POST /api/v1/instances/{id}/restart", h.restart)
}

func (h *LifecycleAPI) start(w http.ResponseWriter, r *http.Request) {
	op, err := h.Lifecycle.Start(r.Context(), r.PathValue("id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, op)
}

func (h *LifecycleAPI) stop(w http.ResponseWriter, r *http.Request) {
	op, err := h.Lifecycle.Stop(r.Context(), r.PathValue("id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, op)
}

func (h *LifecycleAPI) restart(w http.ResponseWriter, r *http.Request) {
	op, err := h.Lifecycle.Restart(r.Context(), r.PathValue("id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, op)
}
