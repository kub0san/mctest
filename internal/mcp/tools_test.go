package mcp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"mctest/internal/baseline"
	"mctest/internal/daemon/api"
	"mctest/internal/store"
)

// recordedCall is one daemon request a tool made.
type recordedCall struct {
	Method string
	Path   string
	Body   any
}

// fakeDaemon records tool traffic and answers with canned responses.
type fakeDaemon struct {
	mu    sync.Mutex
	calls []recordedCall
	reply func(method, path string) ([]byte, error)
}

func (f *fakeDaemon) Authenticate(string)                                     {}
func (f *fakeDaemon) RegisterSession(context.Context, string) (string, error) { return "sess-1", nil }
func (f *fakeDaemon) CloseSession(context.Context, string) error              { return nil }

func (f *fakeDaemon) Call(_ context.Context, method, path string, body any) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, recordedCall{Method: method, Path: path, Body: body})
	f.mu.Unlock()
	if f.reply != nil {
		return f.reply(method, path)
	}
	return []byte(`{}`), nil
}

func (f *fakeDaemon) snapshot() []recordedCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedCall(nil), f.calls...)
}

// startToolClient serves registerTools over an in-memory MCP connection.
func startToolClient(t *testing.T, c DaemonClient) *sdk.ClientSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	s := sdk.NewServer(&sdk.Implementation{Name: "mctest", Version: "0"}, nil)
	registerTools(s, c)
	st, ct := sdk.NewInMemoryTransports()
	go func() { _ = s.Run(ctx, st) }()
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "mctest-test", Version: "0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

// TestServerDeployBuildsThenDeploysJarPath: the deploy tool must build the
// project and send the produced jar_path (the daemon rejects project_id).
func TestServerDeployBuildsThenDeploysJarPath(t *testing.T) {
	f := &fakeDaemon{reply: func(method, path string) ([]byte, error) {
		if method == "POST" && path == "/api/v1/projects/pvp-core/build" {
			return []byte(`{"path":"C:\\builds\\pvp-core.jar"}`), nil
		}
		return []byte(`{}`), nil
	}}
	cs := startToolClient(t, f)
	if _, err := cs.CallTool(context.Background(), &sdk.CallToolParams{
		Name:      "mctest_server_deploy",
		Arguments: map[string]any{"instance_id": "inst1", "project_id": "pvp-core"},
	}); err != nil {
		t.Fatalf("tool call: %v", err)
	}

	calls := f.snapshot()
	if len(calls) != 2 {
		t.Fatalf("daemon calls = %+v, want build then deploy", calls)
	}
	if calls[0].Method != "POST" || calls[0].Path != "/api/v1/projects/pvp-core/build" {
		t.Fatalf("first call = %s %s, want the project build", calls[0].Method, calls[0].Path)
	}
	if calls[1].Method != "POST" || calls[1].Path != "/api/v1/instances/inst1/deploy" {
		t.Fatalf("second call = %s %s, want the instance deploy", calls[1].Method, calls[1].Path)
	}
	body, ok := calls[1].Body.(map[string]string)
	if !ok {
		t.Fatalf("deploy body = %T, want an object", calls[1].Body)
	}
	if body["jar_path"] != `C:\builds\pvp-core.jar` {
		t.Fatalf("deploy jar_path = %q, want the built artifact", body["jar_path"])
	}
	if _, has := body["project_id"]; has {
		t.Fatalf("deploy body still sends project_id: %+v", body)
	}
}

// TestServerDeployJarPathSkipsBuild: when jar_path is given the tool deploys
// directly, so a deploy-only credential needs no build (allow_build).
func TestServerDeployJarPathSkipsBuild(t *testing.T) {
	f := &fakeDaemon{}
	cs := startToolClient(t, f)
	if _, err := cs.CallTool(context.Background(), &sdk.CallToolParams{
		Name:      "mctest_server_deploy",
		Arguments: map[string]any{"instance_id": "inst1", "jar_path": `C:\builds\pvp-core.jar`},
	}); err != nil {
		t.Fatalf("tool call: %v", err)
	}
	calls := f.snapshot()
	if len(calls) != 1 {
		t.Fatalf("daemon calls = %+v, want only the deploy (no build)", calls)
	}
	if calls[0].Method != "POST" || calls[0].Path != "/api/v1/instances/inst1/deploy" {
		t.Fatalf("call = %s %s, want the instance deploy", calls[0].Method, calls[0].Path)
	}
	body, ok := calls[0].Body.(map[string]string)
	if !ok || body["jar_path"] != `C:\builds\pvp-core.jar` {
		t.Fatalf("deploy body = %+v, want the given jar_path", calls[0].Body)
	}
}

// TestServerDoctorSurfacesLogTailError: a failing log tail must be reported in
// the doctor result, not silently dropped as if the instance had no logs.
func TestServerDoctorSurfacesLogTailError(t *testing.T) {
	f := &fakeDaemon{reply: func(_ string, path string) ([]byte, error) {
		switch path {
		case "/api/v1/instances/inst1":
			return []byte(`{"id":"inst1"}`), nil
		case "/api/v1/instances/inst1/logs?cursor=0&limit=200":
			return nil, errors.New("LOG_UNAVAILABLE: log file is missing")
		}
		return []byte(`{}`), nil
	}}
	cs := startToolClient(t, f)
	res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{
		Name:      "mctest_server_doctor",
		Arguments: map[string]any{"instance_id": "inst1"},
	})
	if err != nil {
		t.Fatalf("tool call: %v", err)
	}
	if res.IsError {
		t.Fatalf("doctor failed instead of reporting the log error: %s", res.Content)
	}
	m, ok := res.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("structured content = %T, want object", res.StructuredContent)
	}
	if m["log_tail_error"] == nil {
		t.Fatalf("log-tail error was dropped: %+v", m)
	}
}

// TestMCPBaselineCreateCarriesName: the name passed to the tool must reach the
// daemon and come back on the captured manifest instead of being dropped.
func TestMCPBaselineCreateCarriesName(t *testing.T) {
	d := newTestDaemon(t, func(s *api.Server, st *store.Store, dir string) {
		s.Baselines = &baseline.Baselines{DB: st.DB(), Root: filepath.Join(dir, "baselines"), DataRoot: dir}
	})
	p := startProxy(t, d, d.mintAgent(t, "base", false), nil)
	id, _ := createAs(t, p)

	server := filepath.Join(d.dir, "instances", id, "server")
	if err := os.MkdirAll(filepath.Join(server, "world"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(server, "world", "level.dat"), []byte("world"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := callStruct(t, p, "mctest_baseline_create", map[string]any{
		"instance_id": id,
		"name":        "before-upgrade",
	})
	manifest, _ := got["manifest"].(map[string]any)
	if manifest["name"] != "before-upgrade" {
		t.Fatalf("baseline manifest name = %v, want %q (response %+v)", manifest["name"], "before-upgrade", got)
	}
}
