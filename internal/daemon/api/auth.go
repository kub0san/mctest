// Package api hosts the daemon's HTTP handlers. The full route table is owned
// by the router task; handlers here stay thin and delegate to services.
package api

import (
	"encoding/json"
	"net/http"

	"mctest/internal/daemon/auth"
)

// AuthAPI serves credential management (admin-only routes).
type AuthAPI struct {
	Auth *auth.Authenticator
}

// RegisterRoutes mounts the auth endpoints on mux.
func (h *AuthAPI) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/auth/credentials", h.admin(h.listCredentials))
	mux.HandleFunc("POST /api/v1/auth/agents", h.admin(h.createAgent))
	mux.HandleFunc("DELETE /api/v1/auth/credentials/{id}", h.admin(h.revoke))
	mux.HandleFunc("POST /api/v1/auth/credentials/{id}/rotate", h.admin(h.rotate))
}

func (h *AuthAPI) admin(next func(http.ResponseWriter, *http.Request, auth.Principal)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok := auth.PrincipalFrom(r.Context())
		if !ok {
			http.Error(w, "UNAUTHORIZED", http.StatusUnauthorized)
			return
		}
		if err := auth.AuthorizeAdmin(p); err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		next(w, r, p)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func (h *AuthAPI) listCredentials(w http.ResponseWriter, r *http.Request, _ auth.Principal) {
	list, err := h.Auth.ListCredentials()
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"credentials": list})
}

func (h *AuthAPI) createAgent(w http.ResponseWriter, r *http.Request, _ auth.Principal) {
	var req struct {
		Name       string `json:"name"`
		AllowBuild bool   `json:"allow_build"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Name == "" {
		http.Error(w, "INVALID_REQUEST: name required", http.StatusBadRequest)
		return
	}
	token, err := h.Auth.MintAgent(req.Name, req.AllowBuild)
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	// The token is returned exactly once; a copy also lands in the agent's file.
	writeJSON(w, http.StatusCreated, map[string]string{"ID": "agent-" + req.Name, "Token": token})
}

func (h *AuthAPI) revoke(w http.ResponseWriter, r *http.Request, _ auth.Principal) {
	if err := h.Auth.Revoke(r.PathValue("id")); err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *AuthAPI) rotate(w http.ResponseWriter, r *http.Request, _ auth.Principal) {
	token, err := h.Auth.Rotate(r.PathValue("id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"Token": token})
}
