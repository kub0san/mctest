package api

import (
	"fmt"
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
	// Reset performs destructive instance resets behind a preflight and a
	// mandatory pre-reset safety snapshot. Nil disables the reset route.
	Reset *instance.Reset
}

// RegisterRoutes mounts the instance endpoints on mux.
func (h *InstancesAPI) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/instances", h.list)
	mux.HandleFunc("POST /api/v1/instances", h.create)
	mux.HandleFunc("GET /api/v1/instances/{id}", h.get)
	mux.HandleFunc("DELETE /api/v1/instances/{id}", h.destroy)
	if h.Reset != nil {
		mux.HandleFunc("POST /api/v1/instances/{id}/reset", h.reset)
	}
}

// InstanceView is the wire shape for GET /instances and GET /instances/{id}:
// the instance plus its derived game connection details. Slot.Game remains
// available for compatibility; game_port/address make the connect endpoint
// discoverable without reading the on-disk mirror.
type InstanceView struct {
	instance.Instance
	GamePort int    `json:"game_port"`
	Address  string `json:"address"`
}

func instanceView(in instance.Instance) InstanceView {
	return InstanceView{
		Instance: in,
		GamePort: in.Slot.Game,
		Address:  fmt.Sprintf("127.0.0.1:%d", in.Slot.Game),
	}
}

func (h *InstancesAPI) list(w http.ResponseWriter, r *http.Request) {
	insts, err := h.Lifecycle.List(r.Context())
	if err != nil {
		writeServiceError(w, err)
		return
	}
	out := make([]InstanceView, 0, len(insts))
	for _, in := range insts {
		out = append(out, instanceView(in))
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *InstancesAPI) create(w http.ResponseWriter, r *http.Request) {
	var req instance.CreateRequest
	if !decodeJSON(w, r, &req) {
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
	writeJSON(w, http.StatusOK, instanceView(inst))
}

func (h *InstancesAPI) destroy(w http.ResponseWriter, r *http.Request) {
	op, err := h.Lifecycle.Destroy(r.Context(), r.PathValue("id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, op)
}

type resetRequest struct {
	Mode            string   `json:"mode"`
	ClearPluginData bool     `json:"clear_plugin_data"`
	ConfirmPaths    []string `json:"confirm_paths"`
}

// resetSummary is POST /instances/{id}/reset's body: what the reset did.
type resetSummary struct {
	InstanceID        string   `json:"instance_id"`
	Mode              string   `json:"mode"`
	ClearedPluginData bool     `json:"cleared_plugin_data"`
	ConfirmedPaths    []string `json:"confirmed_paths"`
}

// reset performs a destructive world reset of a stopped instance. The "world"
// mode runs WorldReset; any other mode is refused before anything is deleted.
// clear_plugin_data requires confirm_paths to name exactly the plugin data
// dirs that will be deleted.
func (h *InstancesAPI) reset(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req resetRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	mode := req.Mode
	if mode == "" {
		mode = "world"
	}
	if mode != "world" {
		fail(w, "INVALID_REQUEST: unsupported reset mode "+req.Mode)
		return
	}
	if err := h.Reset.WorldReset(r.Context(), id, req.ClearPluginData, req.ConfirmPaths); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resetSummary{
		InstanceID:        id,
		Mode:              mode,
		ClearedPluginData: req.ClearPluginData,
		ConfirmedPaths:    req.ConfirmPaths,
	})
}

// writeServiceError writes err as the §6.2 envelope with the status mapped
// from its spec code. Agent ownership failures are answered 404 exactly like
// NOT_FOUND so existence never leaks.
func writeServiceError(w http.ResponseWriter, err error) {
	auth.WriteError(w, err)
}
