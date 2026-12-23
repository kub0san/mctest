package api

import (
	"net/http"
	"strings"

	"mctest/internal/daemon/auth"
	"mctest/internal/daemon/ws"
)

// limitStream enforces the WS stream cap before the upgrade; a full cap is the
// standard error envelope, never an unbounded accept. A nil cap is unbounded.
func (s *Server) limitStream(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.Streams.Acquire() {
			fail(w, "QUOTA_EXCEEDED: too many open streams")
			return
		}
		defer s.Streams.Release()
		next(w, r)
	}
}

// routes builds the v1 table. Public patterns (health, ticket-authenticated WS)
// are more specific than "/api/v1/" so they bypass the bearer middleware but
// still pass the Host/Origin guard.
func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/health", s.health)
	mux.HandleFunc("GET /api/v1/events", s.limitStream((&ws.EventsHandler{Bus: s.Events, Tickets: s.Tickets}).Serve))
	mux.HandleFunc("GET /api/v1/instances/{id}/console/stream",
		s.limitStream((&ws.ConsoleHandler{Tickets: s.Tickets, Instances: s.Lifecycle, DataRoot: s.DataRoot}).Serve))

	authed := http.NewServeMux()
	(&SystemAPI{S: s}).RegisterRoutes(authed)
	(&AuthAPI{Auth: s.Auth}).RegisterRoutes(authed)
	(&SessionsAPI{Sessions: s.Sessions}).RegisterRoutes(authed)
	(&InstancesAPI{Lifecycle: s.Lifecycle, Provisioner: s.Provisioner, Reset: s.Reset}).RegisterRoutes(authed)
	(&LifecycleAPI{Lifecycle: s.Lifecycle}).RegisterRoutes(authed)
	(&OperationsAPI{Lifecycle: s.Lifecycle}).RegisterRoutes(authed)
	(&ConsoleAPI{S: s}).RegisterRoutes(authed)
	if s.Baselines != nil {
		(&SnapshotsAPI{Lifecycle: s.Lifecycle, Baselines: s.Baselines}).RegisterRoutes(authed)
		(&BaselinesAPI{Lifecycle: s.Lifecycle, Baselines: s.Baselines}).RegisterRoutes(authed)
	}
	(&LogsAPI{S: s}).RegisterRoutes(authed)
	if s.Diagnostics != nil {
		(&DiagnosticsAPI{S: s, D: s.Diagnostics}).RegisterRoutes(authed)
	}
	(&FilesAPI{S: s}).RegisterRoutes(authed)
	if s.Java != nil {
		(&JavaAPI{Java: s.Java}).RegisterRoutes(authed)
	}
	if s.Hub != nil {
		(&HubAPI{Hub: s.Hub}).RegisterRoutes(authed)
	}
	(&ActivityAPI{S: s}).RegisterRoutes(authed)
	(&SettingsAPI{S: s}).RegisterRoutes(authed)
	if s.Provisioning != nil {
		s.Provisioning.RegisterRoutes(authed)
	}
	if s.Projects != nil {
		(&ProjectsAPI{Projects: s.Projects}).RegisterRoutes(authed)
	}
	if s.Eula != nil {
		(&EulaAPI{Eula: s.Eula}).RegisterRoutes(authed)
	}
	if s.Recovery != nil {
		(&RecoveryAPI{Recovery: s.Recovery}).RegisterRoutes(authed)
	}
	authed.HandleFunc("POST /api/v1/ws-ticket", (&ws.TicketHandler{Tickets: s.Tickets, Instances: s.Lifecycle}).Serve)

	mux.Handle("/api/v1/", auth.Middleware(s.Auth, s.Port)(s.withSession(authed)))
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A shutdown rejects new work immediately; health stays up so the
		// supervisor can tell a draining daemon from a dead one. The shutdown
		// route itself stays reachable so a second request can report 409.
		if s.shuttingDown.Load() && r.URL.Path != "/api/v1/health" && r.URL.Path != "/api/v1/shutdown" {
			fail(w, "SHUTTING_DOWN")
			return
		}
		mux.ServeHTTP(w, r)
	})
	return limitBody(auth.Protect(s.Port)(handler))
}

// withSession resolves X-Mctest-Session: the session row is authoritative,
// must be open and must belong to the presented credential. Agent principals
// must present one outside the session endpoints themselves (which are scoped
// by path id plus credential ownership), so an instance can never be created
// with an empty session id and become an owner that session cleanup cannot
// reach.
func (s *Server) withSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := auth.PrincipalFrom(r.Context())
		if !ok {
			fail(w, "UNAUTHORIZED")
			return
		}
		if sid := r.Header.Get("X-Mctest-Session"); sid != "" {
			sess, err := s.Sessions.Validate(sid)
			if err != nil || sess.CredentialID != p.CredentialID {
				fail(w, "UNAUTHORIZED: invalid session")
				return
			}
			p.SessionID = sid
			r = r.WithContext(auth.WithPrincipal(r.Context(), p))
			_ = s.Sessions.Touch(sid)
		} else if p.Class == "agent" && !strings.HasPrefix(r.URL.Path, "/api/v1/sessions") {
			fail(w, "FORBIDDEN_SCOPE: agent requests require X-Mctest-Session")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requireAdmin writes the 403 and reports whether the principal may continue.
func requireAdmin(w http.ResponseWriter, r *http.Request) (auth.Principal, bool) {
	p, ok := auth.PrincipalFrom(r.Context())
	if !ok {
		fail(w, "UNAUTHORIZED")
		return p, false
	}
	if err := auth.AuthorizeAdmin(p); err != nil {
		fail(w, err.Error())
		return p, false
	}
	return p, true
}
