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
	mux.HandleFunc("GET /api/v1/sessions", h.list)
	mux.HandleFunc("POST /api/v1/sessions", h.register)
	mux.HandleFunc("POST /api/v1/sessions/{id}/touch", h.touch)
	mux.HandleFunc("POST /api/v1/sessions/{id}/close", h.close)
}

func (h *SessionsAPI) list(w http.ResponseWriter, r *http.Request) {
	p, ok := auth.PrincipalFrom(r.Context())
	if !ok {
		fail(w, "UNAUTHORIZED")
		return
	}
	// Agents see only their own sessions; admins and internal principals see
	// every row (same rule as touch/close ownership).
	credentialID := p.CredentialID
	if p.Internal || p.Class == "admin" {
		credentialID = ""
	}
	out, err := h.Sessions.List(credentialID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *SessionsAPI) register(w http.ResponseWriter, r *http.Request) {
	p, ok := auth.PrincipalFrom(r.Context())
	if !ok {
		fail(w, "UNAUTHORIZED")
		return
	}
	// MCP runs with agent credentials only (design §16.3): an admin-class
	// credential must never register an MCP session, since an admin principal
	// bypasses instance ownership and could list/destroy every owner instance.
	if p.Class == "admin" {
		fail(w, "FORBIDDEN_SCOPE: MCP sessions require an agent credential")
		return
	}
	var req struct {
		ExternalID string `json:"external_id"`
	}
	json.NewDecoder(r.Body).Decode(&req) // optional body
	cred := auth.Credential{ID: p.CredentialID, Class: p.Class, AllowBuild: p.AllowBuild}
	sess, err := h.Sessions.Register(cred, req.ExternalID)
	if err != nil {
		fail(w, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, sess)
}

func (h *SessionsAPI) touch(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !h.authorize(w, r, id) {
		return
	}
	if err := h.Sessions.Touch(id); err != nil {
		fail(w, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *SessionsAPI) close(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !h.authorize(w, r, id) {
		return
	}
	if err := h.Sessions.Close(id); err != nil {
		fail(w, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// authorize enforces that a session is only touched or closed by the
// credential that owns it (admins and internal principals may manage any).
func (h *SessionsAPI) authorize(w http.ResponseWriter, r *http.Request, id string) bool {
	p, ok := auth.PrincipalFrom(r.Context())
	if !ok {
		fail(w, "UNAUTHORIZED")
		return false
	}
	if p.Internal || p.Class == "admin" {
		return true
	}
	sess, err := h.Sessions.Get(id)
	if err != nil {
		fail(w, err.Error())
		return false
	}
	if sess.CredentialID != p.CredentialID {
		// Same shape as NOT_FOUND: never leak whether another agent's session
		// exists.
		fail(w, "NOT_FOUND")
		return false
	}
	return true
}
