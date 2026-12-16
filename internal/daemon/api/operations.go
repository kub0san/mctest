package api

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"mctest/internal/instance"
)

// OperationsAPI serves operation polling and bounded waits.
type OperationsAPI struct {
	Lifecycle *instance.Lifecycle
}

// RegisterRoutes mounts the operation endpoints on mux.
func (h *OperationsAPI) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/operations/{id}", h.get)
	mux.HandleFunc("POST /api/v1/operations/{id}/wait", h.wait)
}

func (h *OperationsAPI) get(w http.ResponseWriter, r *http.Request) {
	op, err := h.Lifecycle.Poll(r.Context(), r.PathValue("id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, op)
}

// wait polls the operation until it finishes or timeout_ms elapses. Rows are
// polled through the authorized service, so ownership is checked every time.
func (h *OperationsAPI) wait(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TimeoutMS int `json:"timeout_ms"`
	}
	json.NewDecoder(r.Body).Decode(&req) // optional body
	timeout := time.Duration(req.TimeoutMS) * time.Millisecond
	if timeout <= 0 || timeout > 30*time.Second {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	id := r.PathValue("id")
	for {
		op, err := h.Lifecycle.Poll(ctx, id)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		if op.Terminal() {
			writeJSON(w, http.StatusOK, op)
			return
		}
		select {
		case <-ctx.Done():
			http.Error(w, "TIMEOUT: operation did not finish in time", http.StatusGatewayTimeout)
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
}
