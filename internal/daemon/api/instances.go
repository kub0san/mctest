package api

import (
	"encoding/json"
	"net/http"

	"mctest/internal/daemon/auth"
	"mctest/internal/instance"
)

// InstancesAPI serves instance listing, creation, inspection and destruction.
type InstancesAPI struct {
	Lifecycle *instance.Lifecycle
	// Provisioner drives create to READY. Nil keeps the reservation-only
	// behaviour of earlier phases.
	Provisioner *instance.Provisioner
}

// RegisterRoutes mounts the instance endpoints on mux.
func (h *InstancesAPI) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/instances", h.list)
	mux.HandleFunc("POST /api/v1/instances", h.create)
	mux.HandleFunc("GET /api/v1/instances/{id}", h.get)
	mux.HandleFunc("DELETE /api/v1/instances/{id}", h.destroy)
}

func (h *InstancesAPI) list(w http.ResponseWriter, r *http.Request) {
	out, err := h.Lifecycle.List(r.Context())
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *InstancesAPI) create(w http.ResponseWriter, r *http.Request) {
	var req instance.CreateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "INVALID_REQUEST: "+err.Error(), http.StatusBadRequest)
		return
	}
	if h.Provisioner != nil {
		op, err := h.Provisioner.Start(r.Context(), req)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, op)
		return
	}
	op, err := h.Lifecycle.Create(r.Context(), req)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, op)
}

func (h *InstancesAPI) get(w http.ResponseWriter, r *http.Request) {
	inst, err := h.Lifecycle.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, inst)
}

func (h *InstancesAPI) destroy(w http.ResponseWriter, r *http.Request) {
	op, err := h.Lifecycle.Destroy(r.Context(), r.PathValue("id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, op)
}

// writeServiceError maps the service error codes onto HTTP statuses. Agent
// ownership failures are answered 404 exactly like NOT_FOUND so existence
// never leaks.
func writeServiceError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch auth.CodeOf(err) {
	case "UNAUTHORIZED":
		status = http.StatusUnauthorized
	case "FORBIDDEN", "FORBIDDEN_SCOPE":
		status = http.StatusForbidden
	case "FORBIDDEN_OWNER", "NOT_FOUND", "PROV_NOT_FOUND":
		status = http.StatusNotFound
	case "INVALID_STATE":
		status = http.StatusConflict
	case "QUOTA_EXCEEDED":
		status = http.StatusTooManyRequests
	case "PORT_UNAVAILABLE", "RECOVERY_UNCONFIRMED", "CONFLICT":
		status = http.StatusConflict
	case "PATH_ESCAPE", "INVALID_REQUEST", "VALIDATION", "UNRESOLVABLE_IDENTITY", "CORRUPT_USERCACHE":
		status = http.StatusBadRequest
	case "FORBIDDEN_PATH":
		status = http.StatusForbidden
	case "AMBIGUOUS_BUILD_OUTPUT", "BYTECODE_INCOMPATIBLE":
		status = http.StatusUnprocessableEntity
	case "SERVER_RUNNING":
		status = http.StatusConflict
	case "TOO_LARGE":
		status = http.StatusRequestEntityTooLarge
	case "TIMEOUT":
		status = http.StatusGatewayTimeout
	case "PROVISIONING_FAILED":
		status = http.StatusBadGateway
	}
	http.Error(w, err.Error(), status)
}
