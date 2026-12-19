package api

import (
	"net/http"
	"runtime"
	"time"
)

// SystemAPI serves daemon identity and platform information.
type SystemAPI struct{ S *Server }

// SystemInfo is GET /system/info's body.
type SystemInfo struct {
	Version       string `json:"version"`
	Commit        string `json:"commit"`
	GoVersion     string `json:"go_version"`
	Platform      string `json:"platform"`
	UptimeSeconds int64  `json:"uptime_seconds"`
	StartedAt     string `json:"started_at"`
	DaemonPort    int    `json:"daemon_port"`
}

// RegisterRoutes mounts the system endpoints.
func (h *SystemAPI) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/system/info", h.info)
	mux.HandleFunc("POST /api/v1/shutdown", h.shutdown)
}

func (h *SystemAPI) info(w http.ResponseWriter, r *http.Request) {
	start := h.S.StartedAt
	if start.IsZero() {
		start = time.Now()
	}
	writeJSON(w, http.StatusOK, SystemInfo{
		Version:       h.S.version(),
		Commit:        h.S.commit(),
		GoVersion:     runtime.Version(),
		Platform:      runtime.GOOS + "/" + runtime.GOARCH,
		UptimeSeconds: int64(h.S.uptime().Seconds()),
		StartedAt:     start.UTC().Format(time.RFC3339),
		DaemonPort:    h.S.Port,
	})
}

// shutdown drains the daemon: it marks every new operation as rejected (503)
// and runs the wired Shutdown callback, which cancels the serving context so
// the daemon can finish its graceful stop and exit. The handler returns 202
// immediately; the CLI waits for the process to exit. Admin-only: shutting a
// daemon down is a control-plane action.
func (h *SystemAPI) shutdown(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdmin(w, r); !ok {
		return
	}
	if h.S.Shutdown == nil {
		http.Error(w, "SHUTDOWN_UNAVAILABLE", http.StatusNotImplemented)
		return
	}
	if !h.S.shuttingDown.CompareAndSwap(false, true) {
		http.Error(w, "SHUTDOWN_IN_PROGRESS", http.StatusConflict)
		return
	}
	go func() { _ = h.S.Shutdown() }()
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "shutting_down"})
}
