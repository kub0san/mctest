package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"mctest/internal/daemon"
	"mctest/internal/daemon/api"
	"mctest/internal/daemon/auth"
	"mctest/internal/daemon/sessions"
	"mctest/internal/daemon/ws"
	"mctest/internal/instance"
	"mctest/internal/store"
)

// ---------------------------------------------------------------------------
// Real test daemon (H14): real store, auth, sessions, lifecycle and the v1
// server behind an httptest listener. The proxy talks to it over real HTTP.

type fakeProc struct {
	mu    sync.Mutex
	lines []string
	done  chan struct{}
	once  sync.Once
}

func newFakeProc() *fakeProc { return &fakeProc{done: make(chan struct{})} }

// exit ends the process exactly once, so stop seams and cleanup can both end it.
func (p *fakeProc) exit() { p.once.Do(func() { close(p.done) }) }

func (p *fakeProc) PID() uint32 { return 4242 }

// WaitExit reports the process running for a zero timeout (the readiness alive
// check) and otherwise waits for the exit or the timeout.
func (p *fakeProc) WaitExit(timeout time.Duration) error {
	if timeout == 0 {
		return errors.New("running")
	}
	select {
	case <-p.done:
		return nil
	case <-time.After(timeout):
		return errors.New("timeout")
	}
}

func (p *fakeProc) KillJob() error { p.exit(); return nil }
func (p *fakeProc) Close()         {}
func (p *fakeProc) ConsoleWrite(line string) error {
	p.mu.Lock()
	p.lines = append(p.lines, line)
	p.mu.Unlock()
	return nil
}

type testDaemon struct {
	t         *testing.T
	dir       string
	Store     *store.Store
	Auth      *auth.Authenticator
	Sessions  *sessions.SessionManager
	Lifecycle *instance.Lifecycle
	Events    *ws.EventBus
	HTTP      *httptest.Server
	Admin     string
}

// daemonOption adjusts the real test daemon before its HTTP handler is built.
type daemonOption func(*api.Server, *store.Store, string)

func newTestDaemon(t *testing.T, opts ...daemonOption) *testDaemon {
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
	sm := sessions.NewSessionManager(st.DB(), 10)
	ports, err := instance.NewPorts(8)
	if err != nil {
		t.Fatal(err)
	}
	// Fake processes: never let a real host port (a leftover server on 25567)
	// decide whether a start succeeds.
	ports.SetBindCheckForTest(func(int) error { return nil })
	lc := instance.NewLifecycle(st.DB(), ports, instance.LifecycleConfig{
		MaxConcurrentInstances: 10,
		RAMBudgetMB:            64 * 1024,
		DiskBudgetBytes:        1 << 40,
		DataRoot:               dir,
		StartProcess: func(context.Context, instance.Instance) (instance.Process, error) {
			// A live server per start: the crash watcher must see it running,
			// and a console stop must really end it.
			return newFakeProc(), nil
		},
		StopProcess: func(_ context.Context, p instance.Process, timeout time.Duration) error {
			if fp, ok := p.(*fakeProc); ok {
				fp.exit()
			}
			return nil
		},
	})
	ev := ws.NewEventBus(st.DB())
	srv := &api.Server{
		Auth:        a,
		Sessions:    sm,
		Lifecycle:   lc,
		Tickets:     ws.NewTicketIssuer(),
		Events:      ev,
		Diagnostics: &daemon.Diagnostics{Store: st, DataRoot: dir},
		ConfigPath:  filepath.Join(dir, "config.toml"),
		DataRoot:    dir,
		Port:        24817,
		StartedAt:   time.Now(),
	}
	for _, opt := range opts {
		opt(srv, st, dir)
	}
	d := &testDaemon{
		t: t, dir: dir, Store: st, Auth: a, Sessions: sm, Lifecycle: lc, Events: ev,
		HTTP: httptest.NewServer(srv.Handler()),
	}
	t.Cleanup(d.HTTP.Close)
	tok, err := os.ReadFile(filepath.Join(dir, "credentials", "ui.token"))
	if err != nil {
		t.Fatal(err)
	}
	d.Admin = strings.TrimSpace(string(tok))
	return d
}

func (d *testDaemon) mintAgent(t *testing.T, name string, allowBuild bool) string {
	t.Helper()
	tok, err := d.Auth.MintAgent(name, allowBuild)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func (d *testDaemon) request(t *testing.T, method, path, token, session string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req, err := http.NewRequest(method, d.HTTP.URL+path, &buf)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if session != "" {
		req.Header.Set("X-Mctest-Session", session)
	}
	rr := httptest.NewRecorder()
	d.HTTP.Config.Handler.ServeHTTP(rr, req)
	return rr
}

// ---------------------------------------------------------------------------
// Proxy harness: Run over in-memory pipes, driven by the real MCP client.

type proxy struct {
	cs     *sdk.ClientSession
	client *HTTPClient
	inW    *io.PipeWriter
	errCh  chan error

	once   sync.Once
	runErr error
}

func writeCredFile(t *testing.T, token string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agent.token")
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func startProxy(t *testing.T, d *testDaemon, token string, hc *http.Client) *proxy {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)

	client := NewHTTPClient(d.HTTP.URL, hc)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	errCh := make(chan error, 1)
	go func() { errCh <- Run(ctx, inR, outW, client, writeCredFile(t, token)) }()

	cs, err := sdk.NewClient(&sdk.Implementation{Name: "mctest-test", Version: "0"}, nil).
		Connect(ctx, &sdk.IOTransport{Reader: outR, Writer: inW}, nil)
	if err != nil {
		t.Fatal(err)
	}
	p := &proxy{cs: cs, client: client, inW: inW, errCh: errCh}
	t.Cleanup(func() { p.stop() })
	return p
}

// stop closes the client side (stdio EOF) and waits for Run to return.
func (p *proxy) stop() error {
	p.once.Do(func() {
		p.cs.Close()
		p.inW.Close()
		select {
		case p.runErr = <-p.errCh:
		case <-time.After(10 * time.Second):
			p.runErr = fmt.Errorf("proxy did not exit on stdio EOF")
		}
	})
	return p.runErr
}

func (p *proxy) call(t *testing.T, name string, args any) (*sdk.CallToolResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return p.cs.CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: args})
}

// toolText concatenates the text content of a result.
func toolText(t *testing.T, res *sdk.CallToolResult) string {
	t.Helper()
	if res == nil {
		return ""
	}
	var sb strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*sdk.TextContent); ok {
			sb.WriteString(tc.Text)
		}
	}
	return sb.String()
}

// errText is the error a failed tool call surfaced: the protocol error or the
// tool error content.
func errText(t *testing.T, res *sdk.CallToolResult, err error) string {
	t.Helper()
	if err != nil {
		return err.Error()
	}
	if res != nil && res.IsError {
		return toolText(t, res)
	}
	return ""
}

// structured decodes a successful tool result's structured content as a map.
func structured(t *testing.T, res *sdk.CallToolResult, err error) map[string]any {
	t.Helper()
	if err != nil {
		t.Fatalf("tool failed: %v", err)
	}
	if res.IsError {
		t.Fatalf("tool failed: %s", toolText(t, res))
	}
	m, ok := res.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("structured content = %T, want object", res.StructuredContent)
	}
	return m
}

// callStruct performs a tool call that must succeed and returns its
// structured content.
func callStruct(t *testing.T, p *proxy, name string, args any) map[string]any {
	t.Helper()
	res, err := p.call(t, name, args)
	return structured(t, res, err)
}

// callErr performs a tool call and returns the error it surfaced, if any.
func callErr(t *testing.T, p *proxy, name string, args any) string {
	t.Helper()
	res, err := p.call(t, name, args)
	return errText(t, res, err)
}

// ---------------------------------------------------------------------------
// TestProxySessionLifecycle: startup registers POST /sessions; every daemon
// request carries X-Mctest-Session; stdio EOF closes the session.

type recordedRequest struct {
	Method string
	Path   string
	Header http.Header
}

type recordingTransport struct {
	base http.RoundTripper
	mu   sync.Mutex
	reqs []recordedRequest
}

func (r *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	r.reqs = append(r.reqs, recordedRequest{Method: req.Method, Path: req.URL.Path, Header: req.Header.Clone()})
	r.mu.Unlock()
	base := r.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(req)
}

func (r *recordingTransport) snapshot() []recordedRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedRequest(nil), r.reqs...)
}

func TestProxySessionLifecycle(t *testing.T) {
	d := newTestDaemon(t)
	token := d.mintAgent(t, "life", false)
	rec := &recordingTransport{}
	p := startProxy(t, d, token, &http.Client{Transport: rec})

	if _, err := p.call(t, "mctest_servers_list", map[string]any{}); err != nil {
		t.Fatalf("tool call: %v", err)
	}
	sessionID := p.client.SessionID()
	if sessionID == "" {
		t.Fatal("proxy registered no session")
	}
	if err := p.stop(); err != nil {
		t.Fatalf("Run: %v", err)
	}

	var registered int
	for _, req := range rec.snapshot() {
		if req.Method == http.MethodPost && req.Path == "/api/v1/sessions" {
			registered++
			continue
		}
		if got := req.Header.Get("X-Mctest-Session"); got != sessionID {
			t.Errorf("%s %s session header = %q, want %q", req.Method, req.Path, got, sessionID)
		}
	}
	if registered != 1 {
		t.Fatalf("POST /sessions recorded %d times, want 1", registered)
	}
	var closed int
	for _, req := range rec.snapshot() {
		if req.Method == http.MethodPost && req.Path == "/api/v1/sessions/"+sessionID+"/close" {
			closed++
		}
	}
	if closed != 1 {
		t.Fatalf("session close recorded %d times, want 1", closed)
	}
	if _, err := d.Sessions.Validate(sessionID); err == nil {
		t.Fatal("session is still open after stdio EOF")
	}
}

// TestNoAdminToolsExposed: exactly the design §16.3 tools, no admin or shell
// capability and nothing outside the list.
// TestHTTPClientRejectsOversizedResponse: a body past the 4 MiB cap must fail
// with a truncation error, not silently decode a partial payload.
func TestHTTPClientRejectsOversizedResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write(bytes.Repeat([]byte("a"), (4<<20)+1))
	}))
	defer srv.Close()

	_, err := NewHTTPClient(srv.URL, nil).Call(context.Background(), http.MethodGet, "/big", nil)
	if err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Fatalf("oversized response error = %v, want a truncation error", err)
	}
}

// TestWaitTimeoutFitsProxyTimeout (#175): the daemon may hold a maximum wait
// for waitTimeoutMax, so the proxy's own HTTP timeout must be comfortably
// larger or the transport aborts the wait before the daemon answers.
func TestWaitTimeoutFitsProxyTimeout(t *testing.T) {
	got := NewHTTPClient("http://127.0.0.1:1", nil).httpClient().Timeout
	maxWait := time.Duration(waitTimeoutMax) * time.Millisecond
	if got < maxWait+5*time.Second {
		t.Fatalf("proxy timeout = %s, want at least %s above the %s max wait", got, maxWait+5*time.Second, maxWait)
	}
}

func TestNoAdminToolsExposed(t *testing.T) {
	d := newTestDaemon(t)
	p := startProxy(t, d, d.mintAgent(t, "tools", false), nil)

	res, err := p.cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(res.Tools))
	for _, tl := range res.Tools {
		got = append(got, tl.Name)
	}
	sort.Strings(got)
	want := []string{
		"mctest_activity_list", "mctest_baseline_create", "mctest_baseline_restore",
		"mctest_baselines_list", "mctest_console_exec", "mctest_console_read",
		"mctest_daemon_status", "mctest_diagnostics", "mctest_hub_status",
		"mctest_java_list", "mctest_logs_search", "mctest_logs_tail",
		"mctest_operation_get", "mctest_operation_wait", "mctest_projects_list",
		"mctest_project_build", "mctest_server_deploy", "mctest_server_doctor",
		"mctest_server_reset", "mctest_server_restart", "mctest_server_start",
		"mctest_server_stop", "mctest_servers_create", "mctest_servers_destroy",
		"mctest_servers_get", "mctest_servers_list", "mctest_snapshot_create",
	}
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("tool set mismatch:\n got %v\nwant %v", got, want)
	}
	for _, forbidden := range []string{
		"mctest_java_install", "mctest_hub_ensure", "mctest_eula_accept",
		"mctest_settings_patch", "mctest_shell",
	} {
		for _, name := range got {
			if name == forbidden {
				t.Fatalf("admin/shell tool %q is exposed over MCP", forbidden)
			}
		}
	}
}
