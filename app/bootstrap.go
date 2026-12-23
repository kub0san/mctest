// The desktop shell's GUI-free bootstrap: locate the daemon executable, start
// it exactly once when unreachable, refuse a stale daemon, and expose the UI
// credential the daemon generated. The Wails bindings in main.go wrap these
// methods; the tests drive them headless.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"mctest/internal/buildinfo"
	"mctest/internal/config"
	"mctest/internal/daemon/auth"
)

const daemonExeName = "mctest.exe"

// Health is the daemon's GET /api/v1/health body (the fields the UI checks).
type Health struct {
	Status  string `json:"status"`
	Version string `json:"version"`
	Commit  string `json:"commit"`
}

// StaleDaemonError means a daemon answered, but it is not the build this app
// speaks to. The UI must prompt for a restart instead of using it.
type StaleDaemonError struct {
	Running  string
	Expected string
}

func (e *StaleDaemonError) Error() string {
	return fmt.Sprintf("STALE_DAEMON: running daemon is version %q but this app expects %q (API v1); restart the daemon (daemon stop, then start) before using it", e.Running, e.Expected)
}

// daemonSearch is the documented installation layout, in priority order.
type daemonSearch struct {
	Explicit string
	ExeDir   string
	LookPath func(string) (string, error)
}

// locateDaemon applies the order explicit config path -> directory of the
// running app exe -> PATH. The error names every location tried.
func locateDaemon(s daemonSearch) (string, error) {
	var tried []string
	if s.Explicit != "" {
		if isFile(s.Explicit) {
			return s.Explicit, nil
		}
		tried = append(tried, fmt.Sprintf("config daemon_exe \"%s\" (not found)", s.Explicit))
	} else {
		tried = append(tried, "config daemon_exe (not set)")
	}
	if s.ExeDir != "" {
		candidate := filepath.Join(s.ExeDir, daemonExeName)
		if isFile(candidate) {
			return candidate, nil
		}
		tried = append(tried, fmt.Sprintf("app directory \"%s\" (no %s)", s.ExeDir, daemonExeName))
	} else {
		tried = append(tried, "app directory (unknown)")
	}
	if s.LookPath != nil {
		if p, err := s.LookPath(daemonExeName); err == nil && p != "" {
			return p, nil
		}
	}
	tried = append(tried, "PATH ("+daemonExeName+" not found)")
	return "", fmt.Errorf("daemon executable not found; tried: %s", strings.Join(tried, ", "))
}

func isFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

// LocateDaemon finds the daemon using the real environment.
func LocateDaemon() (string, error) {
	explicit := ""
	if root, err := defaultDataRoot(); err == nil {
		if cfg, err := config.Load(filepath.Join(root, "config.toml")); err == nil {
			explicit = cfg.DaemonExe
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return locateDaemon(daemonSearch{Explicit: explicit, ExeDir: filepath.Dir(exe), LookPath: exec.LookPath})
}

// defaultDataRoot is the CLI's resolution without a flag: MCTEST_DATA_ROOT,
// then %LOCALAPPDATA%\mctest.
func defaultDataRoot() (string, error) {
	if v := os.Getenv("MCTEST_DATA_ROOT"); v != "" {
		return v, nil
	}
	if v := os.Getenv("LOCALAPPDATA"); v != "" {
		return filepath.Join(v, "mctest"), nil
	}
	return "", fmt.Errorf("cannot determine the data root: set MCTEST_DATA_ROOT")
}

// Bootstrapper owns daemon discovery, first-run start and the UI credential.
// Zero values are sensible defaults; tests replace the seams.
type Bootstrapper struct {
	DataRoot        string
	BaseURL         string
	DaemonExe       string // explicit config.toml daemon_exe
	ExpectedVersion string // the daemon build this app speaks to

	Executable func() (string, error)
	LookPath   func(string) (string, error)
	// StartDaemon/StopDaemon run `mctest daemon start|stop` for one located exe.
	StartDaemon func(ctx context.Context, exe, dataRoot string) error
	StopDaemon  func(ctx context.Context, exe, dataRoot string) error
	HTTPClient  *http.Client
	// RetryAttempts x RetryInterval bounds the wait for /health after a start.
	RetryAttempts int
	RetryInterval time.Duration

	// mu serialises the bootstrap methods: concurrent callers (React
	// StrictMode runs the connect effect twice) must never both start a
	// daemon, and token state is shared.
	mu    sync.Mutex
	token string
	cred  auth.Credential
}

func (b *Bootstrapper) baseURL() string {
	if b.BaseURL != "" {
		return strings.TrimRight(b.BaseURL, "/")
	}
	return fmt.Sprintf("http://127.0.0.1:%d", config.Default().DaemonPort)
}

func (b *Bootstrapper) httpClient() *http.Client {
	if b.HTTPClient != nil {
		return b.HTTPClient
	}
	return &http.Client{Timeout: 500 * time.Millisecond}
}

func (b *Bootstrapper) retryAttempts() int {
	if b.RetryAttempts > 0 {
		return b.RetryAttempts
	}
	return 30
}

func (b *Bootstrapper) retryInterval() time.Duration {
	if b.RetryInterval > 0 {
		return b.RetryInterval
	}
	return 500 * time.Millisecond
}

// health reads /health with a short timeout.
func (b *Bootstrapper) health(ctx context.Context) (Health, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.baseURL()+"/api/v1/health", nil)
	if err != nil {
		return Health{}, err
	}
	resp, err := b.httpClient().Do(req)
	if err != nil {
		return Health{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Health{}, fmt.Errorf("health returned %s", resp.Status)
	}
	var h Health
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&h); err != nil {
		return Health{}, fmt.Errorf("health body: %w", err)
	}
	return h, nil
}

// checkVersion refuses a daemon that is not this app's API/version.
func (b *Bootstrapper) checkVersion(h Health) error {
	want := b.ExpectedVersion
	if want == "" {
		want = buildinfo.Version
	}
	if h.Status != "" && h.Status != "ok" {
		return fmt.Errorf("daemon health status %q", h.Status)
	}
	if h.Version != want {
		return &StaleDaemonError{Running: h.Version, Expected: want}
	}
	return nil
}

// ensureToken reads the ui.token the daemon generated (first run included).
func (b *Bootstrapper) ensureToken() error {
	if b.token != "" {
		return nil
	}
	path := filepath.Join(b.DataRoot, "credentials", "ui.token")
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read UI credential %s: %w", path, err)
	}
	tok := strings.TrimSpace(string(raw))
	if tok == "" {
		return fmt.Errorf("UI credential %s is empty", path)
	}
	b.token = tok
	// The daemon's authenticator writes ui.token for its "ui" admin
	// credential. The desktop cannot open the daemon DB to re-verify it, so it
	// reports the identity the file implies and lets the daemon verify the
	// token on every request.
	b.cred = auth.Credential{ID: "ui", Class: "admin", Name: "desktop-ui", AllowBuild: true}
	return nil
}

// Token returns the ui.token bearer the daemon generated. It is only handed
// to the UI through the APIConfig binding: never logged, never in a URL.
func (b *Bootstrapper) Token() (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.ensureToken(); err != nil {
		return "", err
	}
	return b.token, nil
}

// Credential returns the UI identity implied by ui.token.
func (b *Bootstrapper) Credential() (auth.Credential, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.ensureToken(); err != nil {
		return auth.Credential{}, err
	}
	return b.cred, nil
}

// EnsureDaemon attaches to a healthy daemon, or starts it exactly once and
// waits (bounded) for /health, then reads the UI credential. It is safe for
// concurrent callers: one start per bootstrap, never two.
func (b *Bootstrapper) EnsureDaemon(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ensureDaemon(ctx)
}

func (b *Bootstrapper) ensureDaemon(ctx context.Context) error {
	if h, err := b.health(ctx); err == nil {
		if err := b.checkVersion(h); err != nil {
			return err
		}
		return b.ensureToken()
	}

	exe, err := b.locateDaemon()
	if err != nil {
		return err
	}
	if err := b.startDaemon(ctx, exe); err != nil {
		return err
	}
	var lastErr error
	for i := 0; i < b.retryAttempts(); i++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(b.retryInterval()):
		}
		h, err := b.health(ctx)
		if err != nil {
			lastErr = err
			continue
		}
		if err := b.checkVersion(h); err != nil {
			return err
		}
		return b.ensureToken()
	}
	return fmt.Errorf("daemon did not become healthy at %s: %w", b.baseURL(), lastErr)
}

// RestartDaemon is the stale-daemon prompt's action: stop the old process, then
// ensure (start + wait) the expected one.
func (b *Bootstrapper) RestartDaemon(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	exe, err := b.locateDaemon()
	if err != nil {
		return err
	}
	if err := b.stopDaemon(ctx, exe); err != nil {
		return err
	}
	return b.ensureDaemon(ctx)
}

func (b *Bootstrapper) locateDaemon() (string, error) {
	exeDir := ""
	exe := b.Executable
	if exe == nil {
		exe = os.Executable
	}
	if p, err := exe(); err == nil {
		exeDir = filepath.Dir(p)
	}
	look := b.LookPath
	if look == nil {
		look = exec.LookPath
	}
	return locateDaemon(daemonSearch{Explicit: b.DaemonExe, ExeDir: exeDir, LookPath: look})
}

func (b *Bootstrapper) startDaemon(ctx context.Context, exe string) error {
	if b.StartDaemon != nil {
		return b.StartDaemon(ctx, exe, b.DataRoot)
	}
	return runDaemonCommand(ctx, exe, b.DataRoot, "start")
}

func (b *Bootstrapper) stopDaemon(ctx context.Context, exe string) error {
	if b.StopDaemon != nil {
		return b.StopDaemon(ctx, exe, b.DataRoot)
	}
	// --graceful-only: a restart must never hard-kill the daemon (its Job
	// Objects take running Minecraft servers with them). If the graceful stop
	// is impossible the error is surfaced instead.
	return runDaemonCommand(ctx, exe, b.DataRoot, "stop", "--graceful-only")
}

// runDaemonCommand shells out to the daemon CLI; the daemon start itself
// detaches, so this process only waits for its exit.
func runDaemonCommand(ctx context.Context, exe, dataRoot, sub string, extra ...string) error {
	args := append([]string{"daemon", sub, "--data-root", dataRoot}, extra...)
	cmd := exec.CommandContext(ctx, exe, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mctest daemon %s failed: %w: %s", sub, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Ticket mints a one-time WS ticket over authenticated HTTP. The ticket, not
// the bearer token, is what the WebView2 socket presents in its first frame.
func (b *Bootstrapper) Ticket(ctx context.Context, scope string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.ensureToken(); err != nil {
		return "", err
	}
	body, err := json.Marshal(map[string]string{"scope": scope})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.baseURL()+"/api/v1/ws-ticket", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+b.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.httpClient().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("ws-ticket %s: %s", resp.Status, strings.TrimSpace(string(data)))
	}
	var tk struct {
		Ticket string `json:"ticket"`
	}
	if err := json.Unmarshal(data, &tk); err != nil {
		return "", err
	}
	if tk.Ticket == "" {
		return "", fmt.Errorf("ws-ticket response carried no ticket")
	}
	return tk.Ticket, nil
}
