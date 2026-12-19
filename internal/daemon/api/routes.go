package api

import (
	"net/http"

	"mctest/internal/daemon/auth"
	"mctest/internal/daemon/ws"
)

// routes builds the v1 table. Public patterns (health, ticket-authenticated WS)
// are more specific than "/api/v1/" so they bypass the bearer middleware but
// still pass the Host/Origin guard.
func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/health", s.health)
	mux.HandleFunc("GET /api/v1/events", (&ws.EventsHandler{Bus: s.Events, Tickets: s.Tickets}).Serve)
	mux.HandleFunc("GET /api/v1/instances/{id}/console/stream",
		(&ws.ConsoleHandler{Tickets: s.Tickets, Instances: s.Lifecycle, DataRoot: s.DataRoot}).Serve)

	authed := http.NewServeMux()
	(&SystemAPI{S: s}).RegisterRoutes(authed)
	(&AuthAPI{Auth: s.Auth}).RegisterRoutes(authed)
	(&SessionsAPI{Sessions: s.Sessions}).RegisterRoutes(authed)
	(&InstancesAPI{Lifecycle: s.Lifecycle, Provisioner: s.Provisioner}).RegisterRoutes(authed)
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
			http.Error(w, "SHUTTING_DOWN", http.StatusServiceUnavailable)
			return
		}
		mux.ServeHTTP(w, r)
	})
	return limitBody(auth.Protect(s.Port)(handler))
}

// withSession resolves X-Mctest-Session when a principal presents one: the
// session row is authoritative, must be open and must belong to the presented
// credential. It is optional here because POST /sessions runs before the agent
// has one; ownership checks later require the resulting Principal.SessionID.
func (s *Server) withSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := auth.PrincipalFrom(r.Context())
		if !ok {
			http.Error(w, "UNAUTHORIZED", http.StatusUnauthorized)
			return
		}
		if sid := r.Header.Get("X-Mctest-Session"); sid != "" {
			sess, err := s.Sessions.Validate(sid)
			if err != nil || sess.CredentialID != p.CredentialID {
				http.Error(w, "UNAUTHORIZED: invalid session", http.StatusUnauthorized)
				return
			}
			p.SessionID = sid
			r = r.WithContext(auth.WithPrincipal(r.Context(), p))
			_ = s.Sessions.Touch(sid)
		}
		next.ServeHTTP(w, r)
	})
}

// requireAdmin writes the 403 and reports whether the principal may continue.
func requireAdmin(w http.ResponseWriter, r *http.Request) (auth.Principal, bool) {
	p, ok := auth.PrincipalFrom(r.Context())
	if !ok {
		http.Error(w, "UNAUTHORIZED", http.StatusUnauthorized)
		return p, false
	}
	if err := auth.AuthorizeAdmin(p); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return p, false
	}
	return p, true
}
