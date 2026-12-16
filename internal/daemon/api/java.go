package api

import (
	"encoding/json"
	"net/http"

	"mctest/internal/daemon/auth"
	"mctest/internal/provision"
)

// JavaAPI serves the JDK registry and verified Adoptium installs.
type JavaAPI struct {
	Java *provision.JavaMgr
}

// RegisterRoutes mounts the java endpoints (install is admin-only).
func (h *JavaAPI) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/java", h.list)
	mux.HandleFunc("POST /api/v1/java/install", h.install)
}

func (h *JavaAPI) list(w http.ResponseWriter, r *http.Request) {
	runtimes, err := h.Java.Detect()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runtimes": runtimes})
}

func (h *JavaAPI) install(w http.ResponseWriter, r *http.Request) {
	p, ok := auth.PrincipalFrom(r.Context())
	if !ok {
		http.Error(w, "UNAUTHORIZED", http.StatusUnauthorized)
		return
	}
	if err := auth.AuthorizeAdmin(p); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	var req struct {
		Major int `json:"major"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Major < 8 {
		http.Error(w, "INVALID_REQUEST: major required", http.StatusBadRequest)
		return
	}
	rt, err := h.Java.InstallAdoptium(r.Context(), req.Major)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, http.StatusOK, rt)
}
