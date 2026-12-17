package api

import (
	"net/http"
	"strings"

	"mctest/internal/daemon/auth"
	"mctest/internal/daemon/ws"
)

// ConsoleAPI serves command execution on one instance.
type ConsoleAPI struct{ S *Server }

// RegisterRoutes mounts the console endpoints.
func (h *ConsoleAPI) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/instances/{id}/console", h.exec)
}

// exec writes one command to the running server's stdin. The lifecycle's Get
// enforces the admin/own-temp matrix; the command is capped at 4 KiB.
func (h *ConsoleAPI) exec(w http.ResponseWriter, r *http.Request) {
	inst, err := h.S.Lifecycle.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	var req struct {
		Command string `json:"command"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if len(req.Command) > MaxConsoleCommandBytes {
		http.Error(w, "INVALID_REQUEST: command exceeds 4096 bytes", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.Command) == "" {
		http.Error(w, "INVALID_REQUEST: command required", http.StatusBadRequest)
		return
	}
	proc, ok := h.S.Lifecycle.Process(inst.ID)
	if !ok {
		writeServiceError(w, auth.Coded("INVALID_STATE", "instance is not running"))
		return
	}
	console, ok := proc.(interface{ ConsoleWrite(string) error })
	if !ok {
		writeServiceError(w, auth.Coded("INVALID_STATE", "console is not available"))
		return
	}
	if err := console.ConsoleWrite(req.Command); err != nil {
		writeServiceError(w, auth.Coded("INVALID_STATE", "console write failed: %v", err))
		return
	}
	_ = h.S.Lifecycle.RecordActivity(r.Context(), inst.ID)
	if h.S.Events != nil {
		p, _ := auth.PrincipalFrom(r.Context())
		_, _ = h.S.Events.Publish(ws.Event{
			Type: "activity", InstanceID: inst.ID, Owner: inst.Owner, SessionID: p.SessionID,
			Action: "console.exec", Result: "ok", Detail: req.Command,
		})
	}
	writeJSON(w, http.StatusOK, map[string]string{"output": ""})
}
