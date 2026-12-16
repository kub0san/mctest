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
