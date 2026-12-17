package api

import (
	"net/http"

	"mctest/internal/project"
)

// ProjectsAPI serves the project registry, builds and deploys.
type ProjectsAPI struct {
	Projects *project.Projects
}

// RegisterRoutes mounts the project endpoints.
func (h *ProjectsAPI) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/projects", h.list)
	mux.HandleFunc("POST /api/v1/projects/{id}/build", h.build)
	mux.HandleFunc("POST /api/v1/instances/{id}/deploy", h.deploy)
}

func (h *ProjectsAPI) list(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"projects": h.Projects.List()})
}

func (h *ProjectsAPI) build(w http.ResponseWriter, r *http.Request) {
	art, err := h.Projects.Build(r.Context(), r.PathValue("id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	// The full log stays on the operation record; the response carries the
	// artifact identity.
	art.Log = ""
	writeJSON(w, http.StatusOK, art)
}

func (h *ProjectsAPI) deploy(w http.ResponseWriter, r *http.Request) {
	var req struct {
		JarPath string `json:"jar_path"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.JarPath == "" {
		http.Error(w, "INVALID_REQUEST: jar_path required", http.StatusBadRequest)
		return
	}
	if err := h.Projects.Deploy(r.Context(), r.PathValue("id"), req.JarPath); err != nil {
		writeServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
