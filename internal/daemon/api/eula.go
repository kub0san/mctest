package api

import (
	"net/http"

	"mctest/internal/daemon/auth"
	"mctest/internal/daemon/eula"
)

// EulaAPI serves EULA status and the admin-only acceptance.
type EulaAPI struct {
	Eula *eula.Eula
}

// RegisterRoutes mounts the EULA endpoints.
func (h *EulaAPI) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/eula", h.status)
	mux.HandleFunc("POST /api/v1/eula/accept", h.accept)
}

func (h *EulaAPI) status(w http.ResponseWriter, r *http.Request) {
	st, err := h.Eula.Status()
	if err != nil {
		fail(w, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (h *EulaAPI) accept(w http.ResponseWriter, r *http.Request) {
	p, ok := auth.PrincipalFrom(r.Context())
	if !ok {
		fail(w, "UNAUTHORIZED")
		return
	}
	acc, err := h.Eula.Accept(auth.Credential{ID: p.CredentialID, Class: p.Class})
	if err != nil {
		fail(w, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, acc)
}
