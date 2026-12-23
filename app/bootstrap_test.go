package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// writeUIToken plants the credential file the daemon's authenticator generates
// on first run, so a test can exercise the "daemon reachable" path.
func writeUIToken(t *testing.T, root, token string) {
	t.Helper()
	dir := filepath.Join(root, "credentials")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ui.token"), []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// fakeDaemon serves GET /api/v1/health. down models a daemon that is not (or no
// longer) listening; version is the build the daemon reports.
func fakeDaemon(down *atomic.Bool, version *atomic.Value) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/health" {
			http.NotFound(w, r)
			return
		}
		if down.Load() {
			http.Error(w, "starting", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"ok","version":"` + version.Load().(string) + `","commit":"c1"}`))
	}))
}

func testBootstrapper(t *testing.T, baseURL string) *Bootstrapper {
	t.Helper()
	root := t.TempDir()
	writeUIToken(t, root, "secret-ui-token")
	exe := filepath.Join(t.TempDir(), "mctest.exe")
	if err := os.WriteFile(exe, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	return &Bootstrapper{
		DataRoot:        root,
		BaseURL:         baseURL,
		DaemonExe:       exe,
		ExpectedVersion: "test",
		RetryAttempts:   5,
		RetryInterval:   time.Millisecond,
	}
}

func TestAutoStartsDaemonWhenUnreachable(t *testing.T) {
	var down atomic.Bool
	var version atomic.Value
	version.Store("test")
	down.Store(true)
	srv := fakeDaemon(&down, &version)
	defer srv.Close()

	b := testBootstrapper(t, srv.URL)
	starts := 0
	b.StartDaemon = func(context.Context, string, string) error {
		starts++
		down.Store(false)
		return nil
	}
	if err := b.EnsureDaemon(context.Background()); err != nil {
		t.Fatalf("EnsureDaemon: %v", err)
	}
	if starts != 1 {
		t.Fatalf("daemon start ran %d times, want exactly 1", starts)
	}

	// A second call against the now-healthy daemon must not start it again.
	if err := b.EnsureDaemon(context.Background()); err != nil {
		t.Fatalf("second EnsureDaemon: %v", err)
	}
	if starts != 1 {
		t.Fatalf("healthy daemon was started again: %d starts", starts)
	}

	// Credential reads the token file the daemon generated.
	cred, err := b.Credential()
	if err != nil {
		t.Fatalf("Credential: %v", err)
	}
	if cred.ID != "ui" || cred.Class != "admin" {
		t.Errorf("credential = %+v, want the ui admin identity", cred)
	}

	// Already healthy on the first call: no start at all.
	b2 := testBootstrapper(t, srv.URL)
	b2.StartDaemon = func(context.Context, string, string) error {
		starts++
		return nil
	}
	if err := b2.EnsureDaemon(context.Background()); err != nil {
		t.Fatalf("EnsureDaemon healthy: %v", err)
	}
	if starts != 1 {
		t.Fatalf("healthy daemon was started: %d starts", starts)
	}
}

func TestLocateDaemonOrder(t *testing.T) {
	root := t.TempDir()
	exeDir := filepath.Join(root, "app")
	if err := os.MkdirAll(exeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	inExeDir := filepath.Join(exeDir, "mctest.exe")
	if err := os.WriteFile(inExeDir, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	explicit := filepath.Join(root, "custom", "mctest.exe")
	if err := os.MkdirAll(filepath.Dir(explicit), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(explicit, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	inPath := filepath.Join(root, "path", "mctest.exe")
	lookPath := func(name string) (string, error) {
		if name != "mctest.exe" {
			return "", errors.New("unexpected lookup " + name)
		}
		return inPath, nil
	}

	if got, err := locateDaemon(daemonSearch{Explicit: explicit, ExeDir: exeDir, LookPath: lookPath}); err != nil || got != explicit {
		t.Errorf("explicit config path: got %q, %v; want %q", got, err, explicit)
	}
	if got, err := locateDaemon(daemonSearch{ExeDir: exeDir, LookPath: lookPath}); err != nil || got != inExeDir {
		t.Errorf("exe directory: got %q, %v; want %q", got, err, inExeDir)
	}
	if got, err := locateDaemon(daemonSearch{ExeDir: filepath.Join(root, "empty"), LookPath: lookPath}); err != nil || got != inPath {
		t.Errorf("PATH: got %q, %v; want %q", got, err, inPath)
	}

	missing := filepath.Join(root, "missing.exe")
	_, err := locateDaemon(daemonSearch{
		Explicit: missing,
		ExeDir:   filepath.Join(root, "empty"),
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
	})
	if err == nil {
		t.Fatal("no daemon anywhere: want an error")
	}
	for _, want := range []string{"daemon_exe", missing, filepath.Join(root, "empty"), "PATH"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
}

func TestSecondLaunchBeforeWindow(t *testing.T) {
	var s secondLaunch
	var focused int
	// A second launch can arrive before main has created the window; it must
	// not be dropped.
	s.request()
	s.setFocus(func() { focused++ })
	if focused != 1 {
		t.Fatalf("early second launch: focused %d times, want 1", focused)
	}
	// Later launches focus immediately.
	s.request()
	if focused != 2 {
		t.Fatalf("later second launch: focused %d times, want 2", focused)
	}
}

func TestStaleDaemonBlocksAndRestarts(t *testing.T) {
	var down atomic.Bool
	var version atomic.Value
	version.Store("old")
	srv := fakeDaemon(&down, &version)
	defer srv.Close()

	b := testBootstrapper(t, srv.URL)
	b.ExpectedVersion = "new"
	var calls []string
	b.StartDaemon = func(context.Context, string, string) error {
		calls = append(calls, "start")
		version.Store("new")
		down.Store(false)
		return nil
	}
	b.StopDaemon = func(context.Context, string, string) error {
		calls = append(calls, "stop")
		down.Store(true)
		return nil
	}

	err := b.EnsureDaemon(context.Background())
	var stale *StaleDaemonError
	if !errors.As(err, &stale) {
		t.Fatalf("EnsureDaemon against a stale daemon = %v, want *StaleDaemonError", err)
	}
	if len(calls) != 0 {
		t.Fatalf("started over a stale daemon without asking: %v", calls)
	}

	// The blocking prompt's "restart" stops the stale daemon, then starts the
	// expected one.
	if err := b.RestartDaemon(context.Background()); err != nil {
		t.Fatalf("RestartDaemon: %v", err)
	}
	if got := strings.Join(calls, ","); got != "stop,start" {
		t.Fatalf("restart calls = %s, want stop,start", got)
	}
}

func TestTicketOverAuthenticatedHTTP(t *testing.T) {
	var method, path, auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path, auth = r.Method, r.URL.Path, r.Header.Get("Authorization")
		if r.URL.RawQuery != "" {
			t.Errorf("ticket request carried query %q", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ticket":"tk-1","scope":"events","expires_at":"2026-12-16T00:00:00Z"}`))
	}))
	defer srv.Close()

	b := testBootstrapper(t, srv.URL)
	tk, err := b.Ticket(context.Background(), "events")
	if err != nil {
		t.Fatalf("Ticket: %v", err)
	}
	if tk != "tk-1" {
		t.Errorf("ticket = %q, want tk-1", tk)
	}
	if method != http.MethodPost || path != "/api/v1/ws-ticket" {
		t.Errorf("request = %s %s, want POST /api/v1/ws-ticket", method, path)
	}
	if auth != "Bearer secret-ui-token" {
		t.Errorf("Authorization = %q, want the ui bearer token", auth)
	}
}

// TestAPIConfigReturnsBaseURLAndToken is the binding the frontend uses to build
// its typed client: the daemon address plus the ui.token bearer.
func TestAPIConfigReturnsBaseURLAndToken(t *testing.T) {
	b := testBootstrapper(t, "http://127.0.0.1:24817")
	cfg, err := (&DaemonService{Boot: b}).APIConfig()
	if err != nil {
		t.Fatalf("APIConfig: %v", err)
	}
	if cfg.BaseURL != "http://127.0.0.1:24817" {
		t.Errorf("BaseURL = %q", cfg.BaseURL)
	}
	if cfg.Token != "secret-ui-token" {
		t.Errorf("Token = %q, want the ui.token contents", cfg.Token)
	}
	if cfg.Class != "admin" {
		t.Errorf("Class = %q, want admin (the ui.token credential)", cfg.Class)
	}
	if strings.Contains(cfg.BaseURL, cfg.Token) {
		t.Error("token leaked into the base URL")
	}
}

// A missing ui.token is an error the UI can show, never a panic or an empty
// token it would send as a bearer.
func TestAPIConfigMissingTokenIsAnError(t *testing.T) {
	b := &Bootstrapper{DataRoot: t.TempDir(), BaseURL: "http://127.0.0.1:1"}
	cfg, err := (&DaemonService{Boot: b}).APIConfig()
	if err == nil {
		t.Fatal("missing ui.token: want an error")
	}
	if cfg != nil {
		t.Fatalf("missing ui.token: got %+v, want nil", cfg)
	}
	if !strings.Contains(err.Error(), "ui.token") {
		t.Errorf("error %q does not name ui.token", err)
	}
}

// TestConcurrentEnsureDaemonStartsOnce is the StrictMode double-effect case: two
// EnsureDaemon calls race while the daemon is down, and exactly one
// `daemon start` may run - a second child would overwrite the real pid file.
func TestConcurrentEnsureDaemonStartsOnce(t *testing.T) {
	var down atomic.Bool
	var version atomic.Value
	version.Store("test")
	down.Store(true)
	srv := fakeDaemon(&down, &version)
	defer srv.Close()

	b := testBootstrapper(t, srv.URL)
	var starts atomic.Int32
	b.StartDaemon = func(context.Context, string, string) error {
		starts.Add(1)
		// Keep the daemon down long enough that a second caller's health check
		// also fails before this start flips it.
		time.Sleep(20 * time.Millisecond)
		down.Store(false)
		return nil
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- b.EnsureDaemon(context.Background())
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("EnsureDaemon: %v", err)
		}
	}
	if got := starts.Load(); got != 1 {
		t.Fatalf("daemon start ran %d times across concurrent EnsureDaemon calls, want exactly 1", got)
	}
}
