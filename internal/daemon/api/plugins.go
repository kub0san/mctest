package api

import (
	"net/http"

	"mctest/internal/instance"
)

// PluginsAPI serves an instance's plugin inventory with readiness evidence.
type PluginsAPI struct {
	Plugins *instance.PluginSource
}

// RegisterRoutes mounts the plugins endpoint.
func (h *PluginsAPI) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/instances/{id}/plugins", h.list)
}

func (h *PluginsAPI) list(w http.ResponseWriter, r *http.Request) {
	out, err := h.Plugins.List(r.Context(), r.PathValue("id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
