package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mctest/internal/baseline"
	"mctest/internal/daemon/auth"
	"mctest/internal/daemon/hub"
	"mctest/internal/daemon/sessions"
	"mctest/internal/daemon/ws"
	"mctest/internal/instance"
	"mctest/internal/provision"
	"mctest/internal/store"
)

func newTestAPI(t *testing.T) (http.Handler, *auth.Authenticator, *sessions.SessionManager, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	a, err := auth.NewAuthenticator(s.DB(), filepath.Join(dir, "credentials"))
	if err != nil {
		t.Fatal(err)
	}
	sm := sessions.NewSessionManager(s.DB(), 10)

	mux := http.NewServeMux()
	(&AuthAPI{Auth: a}).RegisterRoutes(mux)
	(&SessionsAPI{Sessions: sm}).RegisterRoutes(mux)
	(&HubAPI{Hub: hub.New(hub.DefaultPort)}).RegisterRoutes(mux)
	h := auth.Middleware(a, 24817)(mux)

	tok, err := os.ReadFile(filepath.Join(dir, "credentials", "ui.token"))
	if err != nil {
		t.Fatal(err)
	}
	return h, a, sm, strings.TrimSpace(string(tok))
}

func do(t *testing.T, h http.Handler, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, "http://127.0.0.1:24817"+path, &buf)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestAgentCredentialAndSessionFlow(t *testing.T) {
	h, a, _, admin := newTestAPI(t)

	rr := do(t, h, http.MethodPost, "/api/v1/auth/agents", admin, map[string]any{"name": "opencode", "allow_build": false})
	if rr.Code != http.StatusCreated {
		t.Fatalf("create agent: %d %s", rr.Code, rr.Body)
	}
	var created struct{ ID, Token string }
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	agentCred, err := a.Verify(created.Token)
	if err != nil || agentCred.Class != "agent" {
		t.Fatalf("agent token: %v %+v", err, agentCred)
	}

	// Agents cannot mint other agents.
	if rr := do(t, h, http.MethodPost, "/api/v1/auth/agents", created.Token, map[string]any{"name": "x"}); rr.Code != http.StatusForbidden {
		t.Fatalf("agent minting: %d, want 403", rr.Code)
	}

	// Agent registers a session; owner is derived server-side.
	rr = do(t, h, http.MethodPost, "/api/v1/sessions", created.Token, map[string]any{"external_id": "ext-1"})
	if rr.Code != http.StatusCreated {
		t.Fatalf("register session: %d %s", rr.Code, rr.Body)
	}
	var sess sessions.Session
	if err := json.Unmarshal(rr.Body.Bytes(), &sess); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sess.Owner, "agent:"+agentCred.ID+":") {
		t.Fatalf("owner = %q", sess.Owner)
	}

	// Close it, then it no longer validates.
	if rr := do(t, h, http.MethodPost, "/api/v1/sessions/"+sess.ID+"/close", created.Token, nil); rr.Code != http.StatusNoContent {
		t.Fatalf("close: %d %s", rr.Code, rr.Body)
	}
}

// TestSessionListScopedToCredential: GET /sessions is "agent: own" in the
// route matrix - an agent sees only its credential's rows, admins see all.
func TestSessionListScopedToCredential(t *testing.T) {
	d := newAPIDaemon(t)
	tokA := d.mintAgent(t, "la", false)
	sessA := d.openSession(t, tokA)
	tokB := d.mintAgent(t, "lb", false)
	sessB := d.openSession(t, tokB)

	list := func(token string) []sessions.Session {
		t.Helper()
		rr := d.request(t, http.MethodGet, "/api/v1/sessions", token, "", nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET /sessions: %d %s", rr.Code, rr.Body)
		}
		var out []sessions.Session
		if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	if own := list(tokA); len(own) != 1 || own[0].ID != sessA {
		t.Fatalf("agent A sessions = %+v, want only %s", own, sessA)
	}
	all := list(d.Admin)
	seen := map[string]bool{}
	for _, s := range all {
		seen[s.ID] = true
	}
	if !seen[sessA] || !seen[sessB] {
		t.Fatalf("admin sessions = %+v, want %s and %s", all, sessA, sessB)
	}
}

// TestMCPRejectsAdminCredential: the MCP proxy path (POST /api/v1/sessions)
// refuses an admin-class credential; only agent credentials may register a
// session (#18).
func TestMCPRejectsAdminCredential(t *testing.T) {
	h, _, _, admin := newTestAPI(t)

	// Admin credential is rejected outright.
	rr := do(t, h, http.MethodPost, "/api/v1/sessions", admin, map[string]any{"external_id": "ext-admin"})
	if rr.Code != http.StatusForbidden {
		t.Fatalf("admin session: %d %s, want 403", rr.Code, rr.Body)
	}
	if !strings.Contains(rr.Body.String(), "FORBIDDEN_SCOPE") {
		t.Fatalf("admin session body = %q, want FORBIDDEN_SCOPE", rr.Body.String())
	}

	// Agent credential still registers a session.
	rr = do(t, h, http.MethodPost, "/api/v1/auth/agents", admin, map[string]any{"name": "opencode", "allow_build": false})
	if rr.Code != http.StatusCreated {
		t.Fatalf("create agent: %d %s", rr.Code, rr.Body)
	}
	var created struct{ ID, Token string }
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if rr := do(t, h, http.MethodPost, "/api/v1/sessions", created.Token, map[string]any{"external_id": "ext-agent"}); rr.Code != http.StatusCreated {
		t.Fatalf("agent session: %d %s, want 201", rr.Code, rr.Body)
	}
}

// TestSessionHeaderOwnership: X-Mctest-Session is authoritative only when it
// names an open session of the authenticated credential; anything else is 401.
func TestSessionHeaderOwnership(t *testing.T) {
	d := newAPIDaemon(t)
	tokA := d.mintAgent(t, "sa", false)
	sessA := d.openSession(t, tokA)
	tokB := d.mintAgent(t, "sb", false)
	sessB := d.openSession(t, tokB)

	if rr := d.request(t, http.MethodGet, "/api/v1/instances", tokA, sessA, nil); rr.Code != http.StatusOK {
		t.Fatalf("own session: %d %s", rr.Code, rr.Body)
	}
	if rr := d.request(t, http.MethodGet, "/api/v1/instances", tokA, sessB, nil); rr.Code != http.StatusUnauthorized {
		t.Fatalf("foreign session: %d, want 401", rr.Code)
	}
	if rr := d.request(t, http.MethodGet, "/api/v1/instances", tokA, "bogus", nil); rr.Code != http.StatusUnauthorized {
		t.Fatalf("unknown session: %d, want 401", rr.Code)
	}
	// A session is never an admin credential: presenting an agent session as
	// the admin principal is rejected, not silently ignored.
	if rr := d.request(t, http.MethodGet, "/api/v1/instances", d.Admin, sessA, nil); rr.Code != http.StatusUnauthorized {
		t.Fatalf("agent session as admin: %d, want 401", rr.Code)
	}
	if err := d.Sessions.Close(sessA); err != nil {
		t.Fatal(err)
	}
	if rr := d.request(t, http.MethodGet, "/api/v1/instances", tokA, sessA, nil); rr.Code != http.StatusUnauthorized {
		t.Fatalf("closed session: %d, want 401", rr.Code)
	}
}

// TestAgentRequiresSessionHeader: outside the session endpoints an agent must
// present its session, so no instance can be created under an empty-session
// owner; and a touch never revives an expired lease.
func TestAgentRequiresSessionHeader(t *testing.T) {
	d := newAPIDaemon(t)
	tok := d.mintAgent(t, "hdr", false)
	sess := d.openSession(t, tok)

	if rr := d.request(t, http.MethodGet, "/api/v1/instances", tok, "", nil); rr.Code != http.StatusForbidden ||
		!strings.Contains(rr.Body.String(), "FORBIDDEN_SCOPE") {
		t.Fatalf("agent without session: %d %s, want 403 FORBIDDEN_SCOPE", rr.Code, rr.Body)
	}
	// The session endpoints stay reachable: they are scoped by path id and
	// credential ownership.
	if rr := d.request(t, http.MethodGet, "/api/v1/sessions", tok, "", nil); rr.Code != http.StatusOK {
		t.Fatalf("agent GET /sessions without header: %d %s, want 200", rr.Code, rr.Body)
	}
	if rr := d.request(t, http.MethodGet, "/api/v1/instances", tok, sess, nil); rr.Code != http.StatusOK {
		t.Fatalf("agent with session: %d %s, want 200", rr.Code, rr.Body)
	}

	// An expired lease is not renewed by touch (the sweeper may not have run).
	expired := time.Now().Add(-time.Minute).UTC().Format("2006-01-02T15:04:05.000Z07:00")
	if _, err := d.Store.DB().Exec(`UPDATE sessions SET lease_expires_at=? WHERE id=?`, expired, sess); err != nil {
		t.Fatal(err)
	}
	if rr := d.request(t, http.MethodPost, "/api/v1/sessions/"+sess+"/touch", tok, "", nil); rr.Code != http.StatusUnauthorized {
		t.Fatalf("touch expired session: %d %s, want 401", rr.Code, rr.Body)
	}
	var lease string
	if err := d.Store.DB().QueryRow(`SELECT lease_expires_at FROM sessions WHERE id=?`, sess).Scan(&lease); err != nil {
		t.Fatal(err)
	}
	if lease != expired {
		t.Fatalf("lease = %s after touch, want the expired %s unchanged", lease, expired)
	}
}

// ---------------------------------------------------------------------------
// Full daemon harness: real store, auth, sessions, lifecycle, WS transport and
// the v1 server behind an httptest listener.

type fakeProc struct {
	mu       sync.Mutex
	lines    []string
	killed   bool
	block    bool
	done     chan struct{}
	writeLog func(line string)
}

func (p *fakeProc) PID() uint32 { return 4242 }
func (p *fakeProc) WaitExit(timeout time.Duration) error {
	p.mu.Lock()
	block := p.block
	done := p.done
	p.mu.Unlock()
	if !block {
		return nil
	}
	if timeout == 0 {
		return errors.New("running")
	}
	if done == nil {
		return nil
	}
	<-done
	return nil
}
func (p *fakeProc) KillJob() error               { p.mu.Lock(); p.killed = true; p.mu.Unlock(); return nil }
func (p *fakeProc) Close()                       {}
func (p *fakeProc) ConsoleWrite(line string) error {
	p.mu.Lock()
	hook := p.writeLog
	p.lines = append(p.lines, line)
	p.mu.Unlock()
	if hook != nil {
		hook(line)
	}
	return nil
}

type testDaemon struct {
	t         *testing.T
	dir       string
	DataRoot  string
	Store     *store.Store
	Auth      *auth.Authenticator
	Sessions  *sessions.SessionManager
	Lifecycle *instance.Lifecycle
	Tickets   *ws.TicketIssuer
	Events    *ws.EventBus
	S         *Server
	HTTP      *httptest.Server
	Admin     string
	Proc      *fakeProc

	mu        sync.Mutex
	now       time.Time
	lastWSURL string
}

func newAPIDaemon(t *testing.T) *testDaemon {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	a, err := auth.NewAuthenticator(st.DB(), filepath.Join(dir, "credentials"))
	if err != nil {
		t.Fatal(err)
	}
	d := &testDaemon{
		t:        t,
		dir:      dir,
		DataRoot: dir,
		Store:    st,
		Auth:     a,
		Sessions: sessions.NewSessionManager(st.DB(), 10),
		Proc:     &fakeProc{},
		now:      time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
	}
	clock := func() time.Time {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.now
	}
	ports, err := instance.NewPorts(8)
	if err != nil {
		t.Fatal(err)
	}
	d.Lifecycle = instance.NewLifecycle(st.DB(), ports, instance.LifecycleConfig{
		MaxConcurrentInstances: 10,
		RAMBudgetMB:            64 * 1024,
		DiskBudgetBytes:        1 << 40,
		StartProcess: func(context.Context, instance.Instance) (instance.Process, error) {
			return d.Proc, nil
		},
	})
	d.Tickets = ws.NewTicketIssuer()
	d.Tickets.Clock = clock
	a.OnStreamCancel = d.Tickets.CancelStreams
	d.Events = ws.NewEventBus(st.DB())
	d.Events.Clock = clock
	d.S = &Server{
		Auth:       a,
		Sessions:   d.Sessions,
		Lifecycle:  d.Lifecycle,
		Tickets:    d.Tickets,
		Events:     d.Events,
		Baselines:  &baseline.Baselines{DB: st.DB(), Root: filepath.Join(dir, "baselines"), DataRoot: dir},
		Java:       provision.NewJavaMgr([]string{t.TempDir()}, ""),
		ConfigPath: filepath.Join(dir, "config.toml"),
		DataRoot:   dir,
		Port:       24817,
		StartedAt:  time.Now(),
	}
	d.HTTP = httptest.NewServer(d.S.Handler())
	t.Cleanup(d.HTTP.Close)

	tok, err := os.ReadFile(filepath.Join(dir, "credentials", "ui.token"))
	if err != nil {
		t.Fatal(err)
	}
	d.Admin = strings.TrimSpace(string(tok))
	return d
}

func (d *testDaemon) request(t *testing.T, method, path, token, session string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, d.HTTP.URL+path, &buf)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if session != "" {
		req.Header.Set("X-Mctest-Session", session)
	}
	rr := httptest.NewRecorder()
	d.S.Handler().ServeHTTP(rr, req)
	return rr
}

func (d *testDaemon) mintAgent(t *testing.T, name string, allowBuild bool) string {
	t.Helper()
	tok, err := d.Auth.MintAgent(name, allowBuild)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func (d *testDaemon) openSession(t *testing.T, token string) string {
	t.Helper()
	rr := d.request(t, http.MethodPost, "/api/v1/sessions", token, "", map[string]string{"external_id": "ext"})
	if rr.Code != http.StatusCreated {
		t.Fatalf("open session: %d %s", rr.Code, rr.Body)
	}
	var sess sessions.Session
	if err := json.Unmarshal(rr.Body.Bytes(), &sess); err != nil {
		t.Fatal(err)
	}
	return sess.ID
}

func (d *testDaemon) createInstance(t *testing.T, token, session string) string {
	t.Helper()
	rr := d.request(t, http.MethodPost, "/api/v1/instances", token, session, map[string]any{"Autostart": false})
	if rr.Code != http.StatusAccepted {
		t.Fatalf("create instance: %d %s", rr.Code, rr.Body)
	}
	var op instance.Operation
	if err := json.Unmarshal(rr.Body.Bytes(), &op); err != nil {
		t.Fatal(err)
	}
	return op.InstanceID
}

func (d *testDaemon) PostTicket(t *testing.T, scope string) (string, error) {
	t.Helper()
	rr := d.request(t, http.MethodPost, "/api/v1/ws-ticket", d.Admin, "", map[string]string{"scope": scope})
	if rr.Code != http.StatusOK {
		return "", fmt.Errorf("ws-ticket: %d %s", rr.Code, rr.Body)
	}
	var tk ws.Ticket
	if err := json.Unmarshal(rr.Body.Bytes(), &tk); err != nil {
		return "", err
	}
	return tk.Value, nil
}

func (d *testDaemon) AdvanceClock(dt time.Duration) {
	d.mu.Lock()
	d.now = d.now.Add(dt)
	d.mu.Unlock()
}

func (d *testDaemon) LastWSURL() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastWSURL
}

// freePort reserves and releases one loopback port.
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return port
}

func TestSecondDaemonAlreadyRunning(t *testing.T) {
	d := newAPIDaemon(t)
	port := freePort(t)
	d.S.Port = port

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- d.S.ListenAndServe(ctx) }()

	healthURL := fmt.Sprintf("http://127.0.0.1:%d/api/v1/health", port)
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := http.Get(healthURL)
		if err == nil {
			resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("first daemon never became healthy: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	err := d.S.ListenAndServe(context.Background())
	if err == nil {
		t.Fatal("second daemon must fail to bind")
	}
	for _, want := range []string{"already running", "/api/v1/health"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("second daemon error %q must contain %q", err, want)
		}
	}
	cancel()
	select {
	case <-errCh:
	case <-time.After(5 * time.Second):
		t.Fatal("first daemon did not shut down")
	}
}

// TestHTTPPermissionMatrix covers the instance-scoped P1.7 routes for every
// principal class: admin, agent-own, agent-other, revoked, missing.
func TestHTTPPermissionMatrix(t *testing.T) {
	d := newAPIDaemon(t)
	agentA := d.mintAgent(t, "a", false)
	sessA := d.openSession(t, agentA)
	agentB := d.mintAgent(t, "b", false)
	sessB := d.openSession(t, agentB)
	idA := d.createInstance(t, agentA, sessA)

	root := filepath.Join(d.DataRoot, "instances", idA, "server")
	if err := os.MkdirAll(filepath.Join(root, "logs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "server.properties"), []byte("motd=test\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	revoked := d.mintAgent(t, "gone", false)
	if err := d.Auth.Revoke("agent-gone"); err != nil {
		t.Fatal(err)
	}

	routes := []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{"console", http.MethodPost, "/api/v1/instances/" + idA + "/console", map[string]string{"command": "list"}},
		{"logs", http.MethodGet, "/api/v1/instances/" + idA + "/logs", nil},
		{"files", http.MethodGet, "/api/v1/instances/" + idA + "/files?path=.", nil},
		{"files-content", http.MethodGet, "/api/v1/instances/" + idA + "/files/content?path=server.properties", nil},
	}
	for _, tc := range routes {
		t.Run(tc.name, func(t *testing.T) {
			if rr := d.request(t, tc.method, tc.path, d.Admin, "", tc.body); rr.Code == http.StatusUnauthorized || rr.Code == http.StatusForbidden || rr.Code == http.StatusNotFound {
				t.Fatalf("admin denied: %d %s", rr.Code, rr.Body)
			}
			if rr := d.request(t, tc.method, tc.path, agentA, sessA, tc.body); rr.Code == http.StatusUnauthorized || rr.Code == http.StatusForbidden || rr.Code == http.StatusNotFound {
				t.Fatalf("own agent denied: %d %s", rr.Code, rr.Body)
			}
			if rr := d.request(t, tc.method, tc.path, agentB, sessB, tc.body); rr.Code != http.StatusNotFound {
				t.Fatalf("other agent: %d, want 404 (blended with NOT_FOUND): %s", rr.Code, rr.Body)
			}
			if rr := d.request(t, tc.method, tc.path, revoked, "", tc.body); rr.Code != http.StatusUnauthorized {
				t.Fatalf("revoked credential: %d, want 401: %s", rr.Code, rr.Body)
			}
			if rr := d.request(t, tc.method, tc.path, "", "", tc.body); rr.Code != http.StatusUnauthorized {
				t.Fatalf("missing principal: %d, want 401", rr.Code)
			}
		})
	}

	// The console ticket is scoped to the instance the principal may access.
	t.Run("ws-ticket console scope", func(t *testing.T) {
		body := map[string]string{"scope": "console:" + idA}
		if rr := d.request(t, http.MethodPost, "/api/v1/ws-ticket", agentA, sessA, body); rr.Code != http.StatusOK {
			t.Fatalf("own console ticket: %d %s", rr.Code, rr.Body)
		}
		if rr := d.request(t, http.MethodPost, "/api/v1/ws-ticket", agentB, sessB, body); rr.Code != http.StatusNotFound {
			t.Fatalf("other console ticket: %d, want 404", rr.Code)
		}
		if rr := d.request(t, http.MethodPost, "/api/v1/ws-ticket", "", "", body); rr.Code != http.StatusUnauthorized {
			t.Fatalf("missing principal ticket: %d, want 401", rr.Code)
		}
		if rr := d.request(t, http.MethodPost, "/api/v1/ws-ticket", revoked, "", body); rr.Code != http.StatusUnauthorized {
			t.Fatalf("revoked ticket: %d, want 401", rr.Code)
		}
	})
}

// TestShutdownEndpoint: POST /api/v1/shutdown marks the daemon shutting down
// (new operations 503, health still up), runs the wired shutdown callback and
// rejects a second shutdown with 409. Agents cannot shut the daemon down.
func TestShutdownEndpoint(t *testing.T) {
	d := newAPIDaemon(t)
	var called atomic.Bool
	d.S.Shutdown = func() error { called.Store(true); return nil }

	if rr := d.request(t, http.MethodPost, "/api/v1/shutdown", d.Admin, "", nil); rr.Code != http.StatusAccepted {
		t.Fatalf("shutdown = %d %s, want 202", rr.Code, rr.Body)
	}
	// The callback runs in a goroutine after the 202: wait for it instead of
	// racing the scheduler.
	deadline := time.Now().Add(2 * time.Second)
	for !called.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !called.Load() {
		t.Fatal("shutdown callback did not run")
	}
	if rr := d.request(t, http.MethodGet, "/api/v1/instances", d.Admin, "", nil); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("instance list during shutdown = %d, want 503", rr.Code)
	}
	if rr := d.request(t, http.MethodGet, "/api/v1/health", "", "", nil); rr.Code != http.StatusOK {
		t.Fatalf("health during shutdown = %d, want 200", rr.Code)
	}
	if rr := d.request(t, http.MethodPost, "/api/v1/shutdown", d.Admin, "", nil); rr.Code != http.StatusConflict {
		t.Fatalf("second shutdown = %d, want 409", rr.Code)
	}

	d2 := newAPIDaemon(t)
	agent := d2.mintAgent(t, "ops", false)
	if rr := d2.request(t, http.MethodPost, "/api/v1/shutdown", agent, "", nil); rr.Code != http.StatusForbidden {
		t.Fatalf("agent shutdown = %d, want 403", rr.Code)
	}
	if rr := d2.request(t, http.MethodPost, "/api/v1/shutdown", "", "", nil); rr.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous shutdown = %d, want 401", rr.Code)
	}
}

// TestAdminOnlyRoutes: settings read/write are admin-only.
func TestAdminOnlyRoutes(t *testing.T) {
	d := newAPIDaemon(t)
	agent := d.mintAgent(t, "a", false)
	revoked := d.mintAgent(t, "gone", false)
	if err := d.Auth.Revoke("agent-gone"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/api/v1/settings", nil},
		{http.MethodPatch, "/api/v1/settings", map[string]any{"max_concurrent_instances": 4}},
	} {
		if rr := d.request(t, tc.method, tc.path, d.Admin, "", tc.body); rr.Code != http.StatusOK {
			t.Fatalf("%s %s admin: %d %s", tc.method, tc.path, rr.Code, rr.Body)
		}
		if rr := d.request(t, tc.method, tc.path, agent, "", tc.body); rr.Code != http.StatusForbidden {
			t.Fatalf("%s %s agent: %d, want 403", tc.method, tc.path, rr.Code)
		}
		if rr := d.request(t, tc.method, tc.path, revoked, "", tc.body); rr.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s revoked: %d, want 401", tc.method, tc.path, rr.Code)
		}
		if rr := d.request(t, tc.method, tc.path, "", "", tc.body); rr.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s missing: %d, want 401", tc.method, tc.path, rr.Code)
		}
	}
}

// TestHubEnsureAdminOnly: POST /hub/ensure is admin-only (§7 matrix); an
// agent is denied with the standard error envelope before the hub is touched.
func TestHubEnsureAdminOnly(t *testing.T) {
	h, a, _, _ := newTestAPI(t)
	agent, err := a.MintAgent("a", false)
	if err != nil {
		t.Fatal(err)
	}
	rr := do(t, h, http.MethodPost, "/api/v1/hub/ensure", agent, nil)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("agent hub ensure = %d %s, want 403", rr.Code, rr.Body)
	}
	var env auth.Envelope
	if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
		t.Fatalf("error body is not the envelope: %q: %v", rr.Body, err)
	}
	if env.Code != "FORBIDDEN_SCOPE" {
		t.Fatalf("envelope code = %q, want FORBIDDEN_SCOPE", env.Code)
	}
	if rr := do(t, h, http.MethodPost, "/api/v1/hub/ensure", "", nil); rr.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous hub ensure = %d, want 401", rr.Code)
	}
}

// TestAnyPrincipalRoutes: system info, events tickets and activity accept any
// authenticated principal; activity is filtered to the agent's own rows.
func TestAnyPrincipalRoutes(t *testing.T) {
	d := newAPIDaemon(t)
	agentA := d.mintAgent(t, "a", false)
	sessA := d.openSession(t, agentA)
	revoked := d.mintAgent(t, "gone", false)
	if err := d.Auth.Revoke("agent-gone"); err != nil {
		t.Fatal(err)
	}
	ownerA := "agent:agent-a:" + sessA
	if _, err := d.Events.Publish(ws.Event{Type: "activity", Owner: ownerA, Action: "mine"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Events.Publish(ws.Event{Type: "activity", Owner: "agent:agent-b:other", Action: "theirs"}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/api/v1/system/info", nil},
		{http.MethodPost, "/api/v1/ws-ticket", map[string]string{"scope": "events"}},
		{http.MethodGet, "/api/v1/activity", nil},
	} {
		if rr := d.request(t, tc.method, tc.path, d.Admin, "", tc.body); rr.Code != http.StatusOK {
			t.Fatalf("%s %s admin: %d %s", tc.method, tc.path, rr.Code, rr.Body)
		}
		if rr := d.request(t, tc.method, tc.path, agentA, sessA, tc.body); rr.Code != http.StatusOK {
			t.Fatalf("%s %s agent: %d %s", tc.method, tc.path, rr.Code, rr.Body)
		}
		if rr := d.request(t, tc.method, tc.path, revoked, "", tc.body); rr.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s revoked: %d, want 401", tc.method, tc.path, rr.Code)
		}
		if rr := d.request(t, tc.method, tc.path, "", "", tc.body); rr.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s missing: %d, want 401", tc.method, tc.path, rr.Code)
		}
	}

	var page ActivityPage
	rr := d.request(t, http.MethodGet, "/api/v1/activity", agentA, sessA, nil)
	if err := json.Unmarshal(rr.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].Owner != ownerA {
		t.Fatalf("agent activity page = %+v, want only its own row", page.Items)
	}
}

// TestHealthWithoutPrincipal: /health is unauthenticated but Host/Origin checked.
func TestHealthWithoutPrincipal(t *testing.T) {
	d := newAPIDaemon(t)
	if rr := d.request(t, http.MethodGet, "/api/v1/health", "", "", nil); rr.Code != http.StatusOK {
		t.Fatalf("health: %d", rr.Code)
	}
	req := httptest.NewRequest(http.MethodGet, d.HTTP.URL+"/api/v1/health", nil)
	req.Header.Set("Origin", "http://evil.com")
	rr := httptest.NewRecorder()
	d.S.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("foreign origin health: %d, want 403", rr.Code)
	}
}

// TestActivityOwnerFilterIsLiteral: LIKE wildcards in an agent name must not
// widen the activity filter onto other agents' rows.
func TestActivityOwnerFilterIsLiteral(t *testing.T) {
	d := newAPIDaemon(t)
	cases := []struct{ mine, other string }{
		{"a_1", "aX1"}, // _ matches any character under LIKE
	}
	for _, tc := range cases {
		t.Run(tc.mine, func(t *testing.T) {
			mine := d.mintAgent(t, tc.mine, false)
			sessMine := d.openSession(t, mine)
			other := d.mintAgent(t, tc.other, false)
			sessOther := d.openSession(t, other)

			if _, err := d.Events.Publish(ws.Event{Type: "activity", Owner: "agent:agent-" + tc.other + ":" + sessOther, Action: "theirs"}); err != nil {
				t.Fatal(err)
			}
			if _, err := d.Events.Publish(ws.Event{Type: "activity", Owner: "agent:agent-" + tc.mine + ":" + sessMine, Action: "mine"}); err != nil {
				t.Fatal(err)
			}

			// The session header is required of agents now; the credential
			// name still feeds the filter and must stay literal.
			rr := d.request(t, http.MethodGet, "/api/v1/activity", mine, sessMine, nil)
			if rr.Code != http.StatusOK {
				t.Fatalf("activity: %d %s", rr.Code, rr.Body)
			}
			var page ActivityPage
			if err := json.Unmarshal(rr.Body.Bytes(), &page); err != nil {
				t.Fatal(err)
			}
			for _, item := range page.Items {
				if item.Action == "theirs" {
					t.Fatalf("agent %q saw another agent's row: %+v", tc.mine, item)
				}
			}
			if len(page.Items) != 1 || page.Items[0].Action != "mine" {
				t.Fatalf("agent %q activity = %+v, want only its own row", tc.mine, page.Items)
			}
		})
	}
}

// TestLogsAPIHoldsPartialLinesAndDetectsRotation (#112): a partial trailing
// line is not returned as a full line or consumed by the cursor, and a rotated
// log resets the cursor when the client passes the previous file_id.
func TestLogsAPIHoldsPartialLinesAndDetectsRotation(t *testing.T) {
	d := newAPIDaemon(t)
	id := d.createInstance(t, d.Admin, "")
	logPath := filepath.Join(d.DataRoot, "instances", id, "server", "logs", "latest.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte("line-1\npartial"), 0o644); err != nil {
		t.Fatal(err)
	}
	read := func(cursor int64, fileID string) LogChunk {
		path := fmt.Sprintf("/api/v1/instances/%s/logs?cursor=%d", id, cursor)
		if fileID != "" {
			path += "&file_id=" + url.QueryEscape(fileID)
		}
		rr := d.request(t, http.MethodGet, path, d.Admin, "", nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET logs: %d %s", rr.Code, rr.Body)
		}
		var chunk LogChunk
		if err := json.Unmarshal(rr.Body.Bytes(), &chunk); err != nil {
			t.Fatal(err)
		}
		return chunk
	}
	first := read(0, "")
	if len(first.Lines) != 1 || first.Lines[0] != "line-1" || first.Cursor != int64(len("line-1\n")) {
		t.Fatalf("first chunk = %+v, want only line-1 and cursor before partial", first)
	}
	if first.FileID == "" {
		t.Fatal("file_id missing from log chunk")
	}
	// Complete the partial line: the next call must return it exactly once.
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("-done\n")
	f.Close()
	second := read(first.Cursor, first.FileID)
	if len(second.Lines) != 1 || second.Lines[0] != "partial-done" {
		t.Fatalf("second chunk = %+v, want the completed partial line", second)
	}
	// Rotate the log and grow it beyond the previous cursor's offset.
	if err := os.Rename(logPath, logPath+".1"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte("rotated-1\nrotated-2\nrotated-3\nrotated-4\nrotated-5\nrotated-6\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rotated := read(second.Cursor, second.FileID)
	if len(rotated.Lines) == 0 || rotated.Lines[0] != "rotated-1" {
		t.Fatalf("after rotation = %+v, want lines from the new file", rotated)
	}
	if rotated.FileID == second.FileID {
		t.Fatal("rotated file_id did not change")
	}
}

func TestHTTPServerBoundsSlowClients(t *testing.T) {
	srv := (&Server{}).httpServer()
	if srv.ReadHeaderTimeout <= 0 || srv.ReadTimeout <= 0 || srv.IdleTimeout <= 0 {
		t.Fatalf("timeouts not all set: header=%v read=%v idle=%v",
			srv.ReadHeaderTimeout, srv.ReadTimeout, srv.IdleTimeout)
	}
	if srv.WriteTimeout != 0 {
		t.Fatalf("WriteTimeout = %v, want 0 so streaming handlers are not cut off", srv.WriteTimeout)
	}
}

func TestJavaRouteMounted(t *testing.T) {
	d := newAPIDaemon(t)
	rr := d.request(t, http.MethodGet, "/api/v1/java", d.Admin, "", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /java: %d %s, want 200 (route mounted with Java manager)", rr.Code, rr.Body)
	}
}

func TestRestoreRouteRequiresInstance(t *testing.T) {
	d := newAPIDaemon(t)
	rr := d.request(t, http.MethodPost, "/api/v1/baselines/bl-1/restore", d.Admin, "", map[string]any{"instance_id": "no-such-instance"})
	if rr.Code != http.StatusNotFound || !strings.Contains(rr.Body.String(), "NOT_FOUND") {
		t.Fatalf("restore unknown instance: %d %s, want 404 NOT_FOUND (route mounted)", rr.Code, rr.Body)
	}
}

// TestConsoleExecReturnsResponseLines (#256): the response lines the server
// appends to latest.log are returned in output, excluding the command echo.
func TestConsoleExecReturnsResponseLines(t *testing.T) {
	d := newAPIDaemon(t)
	id := d.createInstance(t, d.Admin, "")
	logPath := filepath.Join(d.DataRoot, "instances", id, "server", "logs", "latest.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte("[12:00:00] [Server thread/INFO]: Done (3.2s)!\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	proc := d.Proc
	proc.block = true
	proc.done = make(chan struct{})
	t.Cleanup(func() { close(proc.done) })
	if rr := d.request(t, http.MethodPost, "/api/v1/instances/"+id+"/start", d.Admin, "", nil); rr.Code != http.StatusAccepted {
		t.Fatalf("start: %d %s", rr.Code, rr.Body)
	}
	proc.writeLog = func(line string) {
		f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return
		}
		defer f.Close()
		_, _ = fmt.Fprintf(f, "> %s\nThere are 1 of a max of 20 players online: qcart\n", line)
	}

	rr := d.request(t, http.MethodPost, "/api/v1/instances/"+id+"/console", d.Admin, "", map[string]string{"command": "list"})
	if rr.Code != http.StatusOK {
		t.Fatalf("console: %d %s", rr.Code, rr.Body)
	}
	var out ConsoleResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Output != "There are 1 of a max of 20 players online: qcart" {
		t.Fatalf("output = %q, want the server's list response", out.Output)
	}
	if out.Cursor <= int64(len("[12:00:00] [Server thread/INFO]: Done (3.2s)!\n")) {
		t.Fatalf("cursor = %d did not advance past the response", out.Cursor)
	}
}

// TestInstanceViewExposesGamePort (#257): GET /instances and /instances/{id}
// carry game_port and address alongside the nested Slot.
func TestInstanceViewExposesGamePort(t *testing.T) {
	d := newAPIDaemon(t)
	id := d.createInstance(t, d.Admin, "")
	rr := d.request(t, http.MethodGet, "/api/v1/instances/"+id, d.Admin, "", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("get: %d %s", rr.Code, rr.Body)
	}
	var view InstanceView
	if err := json.Unmarshal(rr.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.GamePort == 0 || view.GamePort != view.Slot.Game || view.Address != fmt.Sprintf("127.0.0.1:%d", view.GamePort) {
		t.Fatalf("game_port/address = %d/%q, slot game = %d", view.GamePort, view.Address, view.Slot.Game)
	}
}
