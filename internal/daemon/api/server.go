// Package api hosts the daemon's HTTP handlers and the v1 server. The route
// table is owned by the plan's route matrix: only registered groups exist.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"mctest/internal/baseline"
	"mctest/internal/buildinfo"
	"mctest/internal/daemon"
	"mctest/internal/daemon/auth"
	"mctest/internal/daemon/eula"
	"mctest/internal/daemon/hub"
	"mctest/internal/daemon/sessions"
	"mctest/internal/daemon/ws"
	"mctest/internal/instance"
	"mctest/internal/project"
	"mctest/internal/provision"
)

const (
	// MaxBodyBytes bounds every HTTP request body (1 MiB).
	MaxBodyBytes = 1 << 20
	// MaxConsoleCommandBytes bounds one console command (4 KiB).
	MaxConsoleCommandBytes = 4 << 10
)

// Server is the v1 daemon API composition root: one struct wires the services,
// the WS transport and the settings file together.
type Server struct {
	Java         *provision.JavaMgr
	Auth         *auth.Authenticator
	Sessions     *sessions.SessionManager
	Lifecycle    *instance.Lifecycle
	Provisioner  *instance.Provisioner
	Reset        *instance.Reset
	Provisioning *ProvisioningAPI
	Baselines    *baseline.Baselines
	Projects     *project.Projects
	Recovery     *daemon.Recovery
	Diagnostics  *daemon.Diagnostics
	Eula         *eula.Eula
	Tickets      *ws.TicketIssuer
	Events       *ws.EventBus
	Hub          *hub.Hub
	Streams      ws.StreamLimit
	ConfigPath   string
	DataRoot     string
	Port         int
	StartedAt    time.Time
	Version      string
	Commit       string

	// Shutdown, when set, is invoked by POST /api/v1/shutdown after the daemon
	// is marked shutting down (new operations get 503). It must stop accepting
	// requests and let the daemon's deferred cleanup stop every instance; nil
	// disables the route. The daemon wires it to its serving-context cancel.
	Shutdown     func() error
	shuttingDown atomic.Bool
}

// Handler builds the full route table.
func (s *Server) Handler() http.Handler { return s.routes() }

func (s *Server) version() string {
	if s.Version != "" {
		return s.Version
	}
	return buildinfo.Version
}

func (s *Server) commit() string {
	if s.Commit != "" {
		return s.Commit
	}
	return buildinfo.Commit
}

func (s *Server) uptime() time.Duration {
	start := s.StartedAt
	if start.IsZero() {
		start = time.Now()
	}
	return time.Since(start)
}

// Listen binds 127.0.0.1:<port> (the singleton mechanism) without serving.
// A busy port means another daemon: bind this BEFORE any recovery so a second
// daemon can never reconcile against a live one's database.
func (s *Server) Listen(ctx context.Context) (net.Listener, error) {
	addr := fmt.Sprintf("127.0.0.1:%d", s.Port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		if isAddrInUse(err) {
			return nil, fmt.Errorf("mctest daemon already running on %s: check GET http://%s/api/v1/health", addr, addr)
		}
		return nil, err
	}
	return ln, nil
}

// httpServer builds the daemon's HTTP server with bounded request and idle
// timeouts (#186). WriteTimeout stays unset because WS streams and operation
// waits legitimately hold responses for minutes.
func (s *Server) httpServer() *http.Server {
	return &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

// Serve serves an already-bound listener until ctx is canceled.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	srv := s.httpServer()
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

// ListenAndServe binds 127.0.0.1:<port> (the singleton mechanism) and serves
// until ctx is canceled. A busy port means another daemon: the error says so
// and points at the health check instead of pretending the port is free.
func (s *Server) ListenAndServe(ctx context.Context) error {
	ln, err := s.Listen(ctx)
	if err != nil {
		return err
	}
	return s.Serve(ctx, ln)
}

func isAddrInUse(err error) bool {
	if errors.Is(err, syscall.EADDRINUSE) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "only one usage of each socket address") ||
		strings.Contains(msg, "address already in use")
}

// Health is GET /health's body.
type Health struct {
	Status        string `json:"status"`
	Version       string `json:"version"`
	Commit        string `json:"commit"`
	UptimeSeconds int64  `json:"uptime_seconds"`
	Time          string `json:"time"`
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, Health{
		Status:        "ok",
		Version:       s.version(),
		Commit:        s.commit(),
		UptimeSeconds: int64(s.uptime().Seconds()),
		Time:          time.Now().UTC().Format(time.RFC3339),
	})
}

// decodeJSON reads one bounded JSON body. Over the 1 MiB cap is 413, a malformed
// body is 400; it returns false after writing the error.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxBodyBytes))
	if err := dec.Decode(v); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			fail(w, "REQUEST_TOO_LARGE: body exceeds 1 MiB")
		} else {
			fail(w, "INVALID_REQUEST: "+err.Error())
		}
		return false
	}
	return true
}

// limitBody caps every request body, including handlers that decode directly.
func limitBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, MaxBodyBytes)
		}
		next.ServeHTTP(w, r)
	})
}
