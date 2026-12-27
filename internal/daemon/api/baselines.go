package api

import (
	"context"
	"net/http"

	"mctest/internal/baseline"
	"mctest/internal/daemon/auth"
	"mctest/internal/instance"
)

// BaselinesAPI lists, creates and reads baselines. Visibility follows the
// permissions matrix: admins see everything, agents only their own.
type BaselinesAPI struct {
	Lifecycle *instance.Lifecycle
	Baselines *baseline.Baselines
}

// RegisterRoutes mounts the baseline endpoints on mux.
func (h *BaselinesAPI) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/baselines", h.list)
	mux.HandleFunc("POST /api/v1/baselines", h.create)
	mux.HandleFunc("GET /api/v1/baselines/{id}", h.get)
	mux.HandleFunc("POST /api/v1/baselines/{id}/restore", h.restore)
}

func (h *BaselinesAPI) restore(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	owner, all, err := baselineScope(r)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	var req struct {
		InstanceID string `json:"instance_id"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.InstanceID == "" {
		fail(w, "INVALID_REQUEST: instance_id required")
		return
	}
	// Get enforces the owner matrix before touching any file.
	inst, err := h.Lifecycle.Get(r.Context(), req.InstanceID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	// The baseline owner is checked exactly like get: an agent never learns
	// whether another owner's baseline exists (blended 404).
	bl, err := h.Baselines.Get(r.Context(), id)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if !all && bl.Owner != owner {
		writeServiceError(w, auth.Coded("NOT_FOUND", "baseline not found"))
		return
	}
	if inst.State != instance.STOPPED {
		writeServiceError(w, auth.Coded("INVALID_STATE", "instance %s is %s; restore requires STOPPED", req.InstanceID, inst.State))
		return
	}
	// The restore runs as a detached operation: a client timeout must not
	// cancel it mid-swap.
	op, err := h.Lifecycle.RunDetachedLocked(r.Context(), req.InstanceID, "baseline_restore", func(ctx context.Context) error {
		return h.Baselines.RestoreTo(ctx, id, req.InstanceID)
	})
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, op)
}

// baselineScope resolves the caller's visibility: owner "" means all rows.
func baselineScope(r *http.Request) (owner string, all bool, err error) {
	p, ok := auth.PrincipalFrom(r.Context())
	if !ok {
		return "", false, auth.Coded("UNAUTHORIZED", "authentication required")
	}
	if p.Internal || p.Class == "admin" {
		return "", true, nil
	}
	if p.Class != "agent" {
		return "", false, auth.Coded("FORBIDDEN_SCOPE", "agent credential required")
	}
	return instance.OwnerOf(p), false, nil
}

func (h *BaselinesAPI) list(w http.ResponseWriter, r *http.Request) {
	owner, _, err := baselineScope(r)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	// ?instance= narrows the listing to one instance; the owner scope above
	// still decides which rows the caller may see.
	out, err := h.Baselines.ListByInstance(r.Context(), owner, r.URL.Query().Get("instance"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

type createBaselineRequest struct {
	InstanceID string `json:"instance_id"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
}

func (h *BaselinesAPI) create(w http.ResponseWriter, r *http.Request) {
	var req createBaselineRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.InstanceID == "" {
		fail(w, "INVALID_REQUEST: instance_id is required")
		return
	}
	kind := req.Kind
	if kind == "" {
		kind = baseline.KindBaseline
	}
	if kind != baseline.KindBaseline && kind != baseline.KindSnapshot {
		fail(w, "INVALID_REQUEST: kind must be snapshot or baseline")
		return
	}
	if _, err := h.Lifecycle.Get(r.Context(), req.InstanceID); err != nil {
		writeServiceError(w, err)
		return
	}
	// The copy runs as a detached operation: a client timeout must not cancel it.
	op, err := h.Lifecycle.RunDetachedLocked(r.Context(), req.InstanceID, "baseline_capture", func(ctx context.Context) error {
		_, err := h.Baselines.CaptureStoppedNamed(ctx, req.InstanceID, kind, req.Name)
		return err
	})
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, op)
}

func (h *BaselinesAPI) get(w http.ResponseWriter, r *http.Request) {
	owner, all, err := baselineScope(r)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	bl, err := h.Baselines.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	// Same shape as NOT_FOUND: an agent never learns whether another
	// owner's baseline exists.
	if !all && bl.Owner != owner {
		writeServiceError(w, auth.Coded("NOT_FOUND", "baseline not found"))
		return
	}
	writeJSON(w, http.StatusOK, bl)
}
