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
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (h *EulaAPI) accept(w http.ResponseWriter, r *http.Request) {
	p, ok := auth.PrincipalFrom(r.Context())
	if !ok {
		http.Error(w, "UNAUTHORIZED", http.StatusUnauthorized)
		return
	}
	acc, err := h.Eula.Accept(auth.Credential{ID: p.CredentialID, Class: p.Class})
	if err != nil {
		code := http.StatusInternalServerError
		if auth.CodeOf(err) == "FORBIDDEN_SCOPE" {
			code = http.StatusForbidden
		}
		http.Error(w, err.Error(), code)
		return
	}
	writeJSON(w, http.StatusOK, acc)
}
