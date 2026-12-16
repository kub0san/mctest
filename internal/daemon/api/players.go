package api

import (
	"net/http"

	"mctest/internal/instance"
)

// PlayersAPI serves the online players parsed from the console `list` output.
type PlayersAPI struct {
	Players *instance.PlayerSource
}

// RegisterRoutes mounts the players endpoint.
func (h *PlayersAPI) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/instances/{id}/players", h.list)
}

func (h *PlayersAPI) list(w http.ResponseWriter, r *http.Request) {
	out, err := h.Players.List(r.Context(), r.PathValue("id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
