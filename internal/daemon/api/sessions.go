package api

import (
	"encoding/json"
	"net/http"

	"mctest/internal/daemon/auth"
	"mctest/internal/daemon/sessions"
)

// SessionsAPI serves agent-session registration for MCP proxies.
type SessionsAPI struct {
	Sessions *sessions.SessionManager
}

// RegisterRoutes mounts the session endpoints on mux.
func (h *SessionsAPI) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/sessions", h.register)
	mux.HandleFunc("POST /api/v1/sessions/{id}/touch", h.touch)
	mux.HandleFunc("POST /api/v1/sessions/{id}/close", h.close)
}

func (h *SessionsAPI) register(w http.ResponseWriter, r *http.Request) {
	p, ok := auth.PrincipalFrom(r.Context())
	if !ok {
		http.Error(w, "UNAUTHORIZED", http.StatusUnauthorized)
		return
	}
	var req struct {
		ExternalID string `json:"external_id"`
	}
	json.NewDecoder(r.Body).Decode(&req) // optional body
	cred := auth.Credential{ID: p.CredentialID, Class: p.Class, AllowBuild: p.AllowBuild}
	sess, err := h.Sessions.Register(cred, req.ExternalID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusCreated, sess)
}

func (h *SessionsAPI) touch(w http.ResponseWriter, r *http.Request) {
	if err := h.Sessions.Touch(r.PathValue("id")); err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *SessionsAPI) close(w http.ResponseWriter, r *http.Request) {
	if err := h.Sessions.Close(r.PathValue("id")); err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
