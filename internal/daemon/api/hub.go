package api

import (
	"context"
	"net/http"
	"time"

	"mctest/internal/daemon/hub"
)

// HubAPI serves the Craftwire hub status and ensure endpoints. An unavailable
// hub is not an error: instances can still run without it, so status never
// fails on a missing hub.
type HubAPI struct {
	Hub *hub.Hub
}

// hubStatusTimeout bounds the hub handshake so a stuck listener cannot hang
// the HTTP handler.
const hubStatusTimeout = 3 * time.Second

// RegisterRoutes mounts the hub endpoints on mux.
func (h *HubAPI) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/hub", h.status)
	mux.HandleFunc("POST /api/v1/hub/ensure", h.ensure)
}

// status reports the observed state of the Craftwire hub port.
func (h *HubAPI) status(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), hubStatusTimeout)
	defer cancel()
	st := h.Hub.Status(ctx)
	writeHubStatus(w, st)
}

// ensure starts the hub when the port is free and reports the resulting state.
// A hub that is already listening (owned by another process) is reported as a
// conflict, never replaced. Admin-only: spawning a detached hub process is a
// control-plane action (§7 matrix), so agents may only read hub status.
func (h *HubAPI) ensure(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdmin(w, r); !ok {
		return
	}
	// A cold hub may need its whole start budget (npx craftwire serve), so
	// ensure is not bounded by the short status timeout; the extra status
	// timeout covers the initial probe before the spawn.
	ctx, cancel := context.WithTimeout(r.Context(), h.Hub.StartBudget()+hubStatusTimeout)
	defer cancel()
	st, err := h.Hub.Ensure(ctx)
	if err != nil {
		fail(w, err.Error())
		return
	}
	writeHubStatus(w, st)
}

func writeHubStatus(w http.ResponseWriter, st hub.Status) {
	writeJSON(w, http.StatusOK, map[string]any{
		"port":        st.Port,
		"endpoint":    st.Endpoint,
		"listening":   st.Listening,
		"healthy":     st.Healthy,
		"compatible":  st.Compatible,
		"owned":       st.Owned,
		"spawned":     st.Spawned,
		"version":     st.Version,
		"instances":   st.Instances,
		"detail":      st.Detail,
	})
}
