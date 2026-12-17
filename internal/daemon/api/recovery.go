package api

import (
	"net/http"

	"mctest/internal/daemon"
	"mctest/internal/daemon/auth"
)

// RecoveryAPI serves the startup-recovery status and the admin confirmation
// that clears the RECOVERED start gate.
type RecoveryAPI struct {
	Recovery *daemon.Recovery
}

// RegisterRoutes mounts the recovery endpoints on mux.
func (h *RecoveryAPI) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/recovery", h.get)
	mux.HandleFunc("POST /api/v1/recovery/confirm", h.confirm)
}

func (h *RecoveryAPI) get(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdmin(w, r); !ok {
		return
	}
	writeJSON(w, http.StatusOK, h.Recovery.Status())
}

func (h *RecoveryAPI) confirm(w http.ResponseWriter, r *http.Request) {
	p, ok := requireAdmin(w, r)
	if !ok {
		return
	}
	class := p.Class
	if p.Internal {
		class = "admin"
	}
	if err := h.Recovery.Confirm(r.Context(), auth.Credential{ID: p.CredentialID, Class: class}); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, h.Recovery.Status())
}
