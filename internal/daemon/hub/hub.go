// Package hub owns the shared external Craftwire hub process and the
// per-agent hub tokens.
//
// The hub is a singleton separate process (npx craftwire@0.11.2 serve): mctest
// never embeds it, and it never stops a listener it cannot prove it owns. A
// second hub would steal every agent, so Ensure spawns only when the port is
// free and treats anything else as a conflict to report, not to clear.
package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Defaults for the shared hub.
const (
	DefaultPort    = 7777
	DefaultVersion = "0.11.2"
)

// Sentinel errors distinguishing "nothing there" from "something else there".
var (
	// ErrNotListening means the hub port is free.
	ErrNotListening = errors.New("hub port is not listening")
	// ErrNoHandshake means a listener exists but did not answer as a Craftwire
	// hub. It is never treated as a hub and never touched.
	ErrNoHandshake = errors.New("listener on the hub port did not answer the Craftwire handshake")
)

// ProcessInfo is the OS identity of the process listening on the hub port.
type ProcessInfo struct {
	PID          uint32
	Exe          string
	CreationTime time.Time
}

// Same reports whether both values describe the same process. A reused PID is
// not enough: the executable and the (non-zero) creation time must match too.
func (p ProcessInfo) Same(q ProcessInfo) bool {
	return p.PID != 0 && p.PID == q.PID &&
		strings.EqualFold(filepath.Clean(p.Exe), filepath.Clean(q.Exe)) &&
		!p.CreationTime.IsZero() && p.CreationTime.Equal(q.CreationTime)
}

// Health is a successful hub handshake: the reported version and the instances
// list_instances returned.
type Health struct {
	Version   string
	Instances []string
}

// Status is the observed state of the hub port.
type Status struct {
	Port       int
	Endpoint   string
	Listening  bool
	Healthy    bool // the version handshake answered
	Compatible bool // ... with the expected version
	Owned      bool // PID + exe + creation time match a spawned process
	Spawned    bool // ... which this Hub spawned (not an adopted pre-existing hub)
	Version    string
	Instances  []string
	Process    ProcessInfo
	Detail     string
}

// Process is a spawned hub process. It deliberately has no kill method: the
// hub never terminates a listener.
type Process interface {
	// Exited reports the exit code once the process has exited.
	Exited() (code int, done bool)
}

// PIDProcess is a Process that knows its OS process id.
type PIDProcess interface {
	PID() uint32
}

// Hub manages the shared hub port. The zero value is not usable for spawning;
// New sets the production seams, and tests inject their own.
type Hub struct {
	// Port is the hub's HTTP port (default 7777).
	Port int
	// Version is the expected hub version (default 0.11.2). A different
	// version is a conflict, never something to replace.
	Version string
	// Token is the hub owner token sent by the default handshake. It is never
	// written to an instance or agent config.
	Token string

	// Spawn starts the hub. Nil means the detached production npx command.
	Spawn func(ctx context.Context) (Process, error)
	// Probe does the version handshake against the endpoint. Nil means the
	// MCP initialize + list_instances handshake.
	Probe func(ctx context.Context, endpoint string) (Health, error)
	// Lookup resolves the process listening on the port. Nil means the OS
	// implementation (Windows: TCP owner table + process times).
	Lookup func(port int) (ProcessInfo, bool)
	// Clock and Sleep are test seams for the bounded startup wait.
	Clock func() time.Time
	Sleep func(time.Duration)

	// StartTimeout bounds waiting for a spawned hub to answer the handshake.
	StartTimeout time.Duration
	// PollInterval is the retry cadence inside that bound.
	PollInterval time.Duration

	// EnsureLockPath is the cross-process singleton lock serializing Ensure
	// across daemons that share the same hub port. Empty disables the
	// cross-process guard (tests, and callers that never spawn). New fills
	// the default under the user's platform data dir for the port.
	EnsureLockPath string

	mu    sync.Mutex
	owned *ProcessInfo
	// spawnedPID/spawnedAt describe the process this Hub started in the
	// current Ensure, so ownership can be resolved once it binds the port.
	spawnedPID uint32
	spawnedAt  time.Time
}

// New builds a Hub for port with the production seams.
func New(port int) *Hub {
	h := &Hub{Port: port}
	h.Probe = func(ctx context.Context, endpoint string) (Health, error) {
		return mcpHandshake(ctx, endpoint, h.Token)
	}
	h.EnsureLockPath = defaultEnsureLockPath(port)
	return h
}

// defaultEnsureLockPath returns the per-port lock file shared by every
// daemon on this machine. It lives under the user's platform data dir so a
// daemon with a custom data root still shares the hub port with users who
// run the default root.
func defaultEnsureLockPath(port int) string {
	base, err := os.UserConfigDir()
	if err != nil || base == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "mctest", fmt.Sprintf("hub-%d.ensure.lock", port))
}

// Endpoint is the hub's base URL.
func (h *Hub) Endpoint() string {
	return fmt.Sprintf("http://127.0.0.1:%d", h.port())
}

func (h *Hub) port() int {
	if h.Port == 0 {
		return DefaultPort
	}
	return h.Port
}

func (h *Hub) version() string {
	if h.Version == "" {
		return DefaultVersion
	}
	return h.Version
}

func (h *Hub) probe(ctx context.Context) (Health, error) {
	if h.Probe != nil {
		return h.Probe(ctx, h.Endpoint())
	}
	return mcpHandshake(ctx, h.Endpoint(), h.Token)
}

func (h *Hub) lookup() (ProcessInfo, bool) {
	if h.Lookup != nil {
		return h.Lookup(h.port())
	}
	return defaultLookup(h.port())
}

func (h *Hub) now() time.Time {
	if h.Clock != nil {
		return h.Clock()
	}
	return time.Now()
}

func (h *Hub) sleep(d time.Duration) {
	if h.Sleep != nil {
		h.Sleep(d)
		return
	}
	time.Sleep(d)
}

func (h *Hub) startTimeout() time.Duration {
	if h.StartTimeout <= 0 {
		return 30 * time.Second
	}
	return h.StartTimeout
}

// StartBudget is how long a caller should allow Ensure to wait for a cold hub
// to answer the handshake. It is the same bound the startup wait uses.
func (h *Hub) StartBudget() time.Duration { return h.startTimeout() }

func (h *Hub) pollInterval() time.Duration {
	if h.PollInterval <= 0 {
		return 250 * time.Millisecond
	}
	return h.PollInterval
}

// lock acquires the state mutex, giving up when ctx is done. A cold hub start
// holds the mutex for its whole wait, so status and a second ensure must never
// block past their own deadline behind it.
func (h *Hub) lock(ctx context.Context) bool {
	for {
		if ctx.Err() != nil {
			return false
		}
		if h.mu.TryLock() {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(h.pollInterval()):
		}
	}
}

// busyStatus is what a caller sees when the lock wait hit its deadline.
func (h *Hub) busyStatus(ctx context.Context) Status {
	return Status{Port: h.port(), Endpoint: h.Endpoint(), Version: h.version(),
		Detail: "hub busy: " + ctx.Err().Error()}
}

// Status observes the hub port. It reports what is there and whether this Hub
// owns it; it changes nothing.
func (h *Hub) Status(ctx context.Context) Status {
	if !h.lock(ctx) {
		return h.busyStatus(ctx)
	}
	defer h.mu.Unlock()
	return h.statusLocked(ctx)
}

func (h *Hub) statusLocked(ctx context.Context) Status {
	st := Status{Port: h.port(), Endpoint: h.Endpoint(), Version: h.version()}
	health, err := h.probe(ctx)
	if err != nil {
		if errors.Is(err, ErrNotListening) {
			st.Detail = "not listening"
			return st
		}
		st.Listening = true
		st.Detail = err.Error()
		if pi, ok := h.lookup(); ok {
			st.Process = pi
		}
		return st
	}
	st.Listening = true
	st.Healthy = true
	st.Version = health.Version
	st.Compatible = health.Version == h.version()
	st.Instances = health.Instances
	if pi, ok := h.lookup(); ok {
		st.Process = pi
	}
	if h.owned != nil && st.Process.Same(*h.owned) && st.Compatible {
		st.Owned = true
		st.Spawned = true
	}
	if !st.Compatible {
		st.Detail = fmt.Sprintf("hub version %q, want %q", health.Version, h.version())
	}
	return st
}

// Ensure makes exactly one healthy hub available and returns its status.
//
// It is serialized: the port, process and version are re-checked under the lock
// before anything is spawned. A compatible hub already on the port is adopted
// (a singleton is never duplicated). An incompatible or unknown listener is
// reported with the identity that could be gathered and left running.
//
// The in-process mutex only orders callers of one Hub. Ensure also takes a
// cross-process lock for the hub port before the re-check, so two daemons on
// the same machine cannot both observe a free port and spawn competing hubs
// (#34). The loser waits for the winner's Ensure (spawn + bounded handshake
// wait) and then adopts the hub the winner started.
func (h *Hub) Ensure(ctx context.Context) (Status, error) {
	if !h.lock(ctx) {
		return h.busyStatus(ctx), fmt.Errorf("CRAFTWIRE_HUB_STARTUP: %w", ctx.Err())
	}
	defer h.mu.Unlock()

	if h.EnsureLockPath != "" {
		release, err := lockHubFile(h.EnsureLockPath)
		if err != nil {
			if errors.Is(err, errSingletonBusy) {
				return h.waitForCompatibleHub(ctx)
			}
			return h.busyStatus(ctx), fmt.Errorf("CRAFTWIRE_HUB_STARTUP: hub singleton lock: %w", err)
		}
		defer release()
	}

	st := h.statusLocked(ctx)
	if st.Listening {
		if st.Compatible {
			return st, nil
		}
		return st, fmt.Errorf("CRAFTWIRE_HUB_CONFLICT: port %d is held by %s (hub version %q, want %q): refusing to spawn a second hub or stop it",
			st.Port, processLabel(st.Process), st.Version, h.version())
	}

	spawn := h.Spawn
	if spawn == nil {
		spawn = defaultSpawn
	}
	h.spawnedPID = 0
	h.spawnedAt = h.now()
	proc, err := spawn(ctx)
	if err != nil {
		return st, fmt.Errorf("CRAFTWIRE_HUB_SPAWN_FAILED: %w", err)
	}
	if pp, ok := proc.(PIDProcess); ok {
		h.spawnedPID = pp.PID()
	}
	// The port is usually not bound yet: this is a best-effort first
	// capture; the authoritative one happens in the wait below.
	if pi, ok := h.lookup(); ok {
		h.claimLocked(pi)
	}

	deadline := h.now().Add(h.startTimeout())
	var lastErr error
	for {
		if code, done := proc.Exited(); done {
			h.owned = nil
			return Status{Port: st.Port, Endpoint: st.Endpoint}, fmt.Errorf("CRAFTWIRE_HUB_EXITED: hub exited during startup with exit code %d", code)
		}
		health, err := h.probe(ctx)
		if err == nil {
			if health.Version != h.version() {
				return Status{Port: st.Port, Endpoint: st.Endpoint, Listening: true, Healthy: true, Version: health.Version},
					fmt.Errorf("CRAFTWIRE_HUB_VERSION: spawned hub reports version %q, want %q", health.Version, h.version())
			}
			ns := Status{Port: st.Port, Endpoint: st.Endpoint, Listening: true, Healthy: true, Compatible: true,
				Version: health.Version, Instances: health.Instances}
			if pi, ok := h.lookup(); ok {
				ns.Process = pi
				if h.claimLocked(pi) {
					ns.Owned = true
					ns.Spawned = true
				}
			}
			return ns, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return Status{Port: st.Port, Endpoint: st.Endpoint}, fmt.Errorf("CRAFTWIRE_HUB_STARTUP: %w", ctx.Err())
		}
		if !h.now().Before(deadline) {
			return Status{Port: st.Port, Endpoint: st.Endpoint},
				fmt.Errorf("CRAFTWIRE_HUB_STARTUP: hub did not answer the version handshake within %s (last error: %v)", h.startTimeout(), lastErr)
		}
		h.sleep(h.pollInterval())
	}
}

// waitForCompatibleHub waits, bounded by ctx, for a hub another process owns
// (or is starting behind the singleton lock) to answer the handshake. It
// reports the adopted hub once Compatible. A different version, an unknown
// listener, or a port that never answers is returned as a conflict: this
// process never spawned it and never replaces it.
func (h *Hub) waitForCompatibleHub(ctx context.Context) (Status, error) {
	st := Status{Port: h.port(), Endpoint: h.Endpoint(), Version: h.version()}
	for {
		// One bounded handshake attempt per poll so ctx also ends a probe
		// stuck on a wedged listener.
		probeCtx, cancel := context.WithTimeout(ctx, h.pollInterval()+2*time.Second)
		st = h.statusLocked(probeCtx)
		cancel()
		if st.Listening {
			if st.Compatible {
				return st, nil
			}
			return st, fmt.Errorf("CRAFTWIRE_HUB_CONFLICT: port %d is held by %s (hub version %q, want %q): refusing to spawn a second hub or stop it",
				st.Port, processLabel(st.Process), st.Version, h.version())
		}
		if ctx.Err() != nil {
			return st, fmt.Errorf("CRAFTWIRE_HUB_STARTUP: another process is ensuring the hub on port %d; %w", h.port(), ctx.Err())
		}
		select {
		case <-ctx.Done():
			return st, fmt.Errorf("CRAFTWIRE_HUB_STARTUP: another process is ensuring the hub on port %d; %w", h.port(), ctx.Err())
		case <-time.After(h.pollInterval()):
		}
	}
}

// claimLocked decides whether pi is the hub this Hub spawned in the current
// Ensure, and records it as owned when it is. The identity is captured only
// once the port answers: before binding there is nothing to resolve.
func (h *Hub) claimLocked(pi ProcessInfo) bool {
	if pi.PID == 0 || pi.Exe == "" || pi.CreationTime.IsZero() {
		return false
	}
	if h.owned != nil && pi.Same(*h.owned) {
		return true
	}
	if h.spawnedAt.IsZero() {
		return false // an adopted hub has no spawn evidence
	}
	if h.spawnedPID != 0 && pi.PID == h.spawnedPID {
		h.owned = &pi
		return true
	}
	// shortcut: the detached npx runs under cmd.exe on Windows, so the
	// listener is a child, not the spawned pid. A process created after the
	// spawn began is accepted as ours; upgrade when a child-pid source exists.
	if !pi.CreationTime.Before(h.spawnedAt) {
		h.owned = &pi
		return true
	}
	return false
}

func processLabel(p ProcessInfo) string {
	switch {
	case p.PID == 0:
		return "an unidentified process"
	case p.Exe != "":
		return fmt.Sprintf("%s (pid %d)", p.Exe, p.PID)
	default:
		return fmt.Sprintf("pid %d", p.PID)
	}
}

// mcpHandshake speaks the minimum MCP over HTTP: initialize, then
// tools/call list_instances. The /mcp route is the one craftwire 0.11.2
// documents; the response shapes are parsed leniently (VERIFY-IN-P4).
func mcpHandshake(ctx context.Context, endpoint, token string) (Health, error) {
	if !strings.HasSuffix(strings.TrimRight(endpoint, "/"), "/mcp") {
		endpoint = strings.TrimRight(endpoint, "/") + "/mcp"
	}
	client := &http.Client{Timeout: 10 * time.Second}

	init := map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "mctest", "version": "1"},
		},
	}
	result, session, err := RPCPost(ctx, client, endpoint, token, "", init)
	if err != nil {
		return Health{}, err
	}
	var initResult struct {
		ServerInfo struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"serverInfo"`
	}
	_ = json.Unmarshal(result, &initResult)
	if initResult.ServerInfo.Version == "" {
		return Health{}, fmt.Errorf("%w: initialize returned no server version", ErrNoHandshake)
	}
	h := Health{Version: initResult.ServerInfo.Version}

	// Best effort: servers that require the initialized notification ignore
	// the failure of the list call below instead.
	_, _, _ = RPCPost(ctx, client, endpoint, token, session,
		map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	call := map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": "list_instances", "arguments": map[string]any{}},
	}
	result, _, err = RPCPost(ctx, client, endpoint, token, session, call)
	if err != nil {
		return Health{}, err
	}
	var callResult struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	_ = json.Unmarshal(result, &callResult)
	if callResult.IsError {
		return Health{}, fmt.Errorf("%w: list_instances failed", ErrNoHandshake)
	}
	var text strings.Builder
	for _, c := range callResult.Content {
		text.WriteString(c.Text)
		text.WriteString("\n")
	}
	h.Instances = parseInstanceNames(text.String())
	return h, nil
}

// ListInstances runs the exact MCP initialize + tools/call list_instances
// handshake against endpoint and returns the reported instance names. It is
// shared with readiness so the probe uses the same handshake as the hub
// health check instead of a substring match (#77).
func ListInstances(ctx context.Context, endpoint, token string) ([]string, error) {
	h, err := mcpHandshake(ctx, endpoint, token)
	if err != nil {
		return nil, err
	}
	return h.Instances, nil
}

// RPCPost sends one MCP JSON-RPC message over HTTP and returns the result of
// the matching response, plus the MCP session id the server assigned. It is the
// one client used by the hub handshake and the CLI (SSE or JSON bodies, a
// bounded 4 MiB read and lenient envelope parsing).
func RPCPost(ctx context.Context, client *http.Client, endpoint, token, session string, payload any) (json.RawMessage, string, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, session, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, session, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if session != "" {
		req.Header.Set("Mcp-Session-Id", session)
	}
	resp, err := client.Do(req)
	if err != nil {
		if isConnRefused(err) {
			return nil, session, ErrNotListening
		}
		return nil, session, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if id := resp.Header.Get("Mcp-Session-Id"); id != "" {
		session = id
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, session, fmt.Errorf("%w: hub rejected the token (HTTP %d)", ErrNoHandshake, resp.StatusCode)
	}
	if resp.StatusCode >= 400 {
		return nil, session, fmt.Errorf("%w: HTTP %d", ErrNoHandshake, resp.StatusCode)
	}
	var envelope struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	for _, part := range rpcPayloads(raw, resp.Header.Get("Content-Type")) {
		if err := json.Unmarshal(part, &envelope); err != nil {
			continue
		}
		if envelope.Error != nil {
			return nil, session, fmt.Errorf("hub MCP error %d: %s", envelope.Error.Code, envelope.Error.Message)
		}
		if envelope.Result != nil {
			return envelope.Result, session, nil
		}
	}
	return nil, session, fmt.Errorf("%w: no JSON-RPC response", ErrNoHandshake)
}

// rpcPayloads splits a JSON or SSE body into candidate JSON-RPC messages.
func rpcPayloads(raw []byte, contentType string) [][]byte {
	if !strings.Contains(contentType, "text/event-stream") {
		return [][]byte{raw}
	}
	var out [][]byte
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if data, ok := strings.CutPrefix(line, "data:"); ok {
			if data = strings.TrimSpace(data); data != "" {
				out = append(out, []byte(data))
			}
		}
	}
	return out
}

// parseInstanceNames extracts instance names/ids from list_instances' text.
// The exact output shape is VERIFY-IN-P4, so several obvious shapes are
// accepted and an unparseable text simply yields no names.
func parseInstanceNames(text string) []string {
	var v any
	if json.Unmarshal([]byte(text), &v) != nil {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	var walk func(any)
	walk = func(x any) {
		switch v := x.(type) {
		case []any:
			for _, e := range v {
				walk(e)
			}
		case map[string]any:
			for _, key := range []string{"name", "id"} {
				if s, ok := v[key].(string); ok {
					add(s)
					return
				}
			}
			for _, e := range v {
				walk(e)
			}
		}
	}
	walk(v)
	return out
}
