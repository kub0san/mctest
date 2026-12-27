package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"mctest/internal/config"
	"mctest/internal/daemon/api"
	"mctest/internal/daemon/auth"
	"mctest/internal/daemon/eula"
	"mctest/internal/daemon/sessions"
	"mctest/internal/daemon/ws"
	"mctest/internal/instance"
	"mctest/internal/store"
)

type cliFakeProc struct {
	mu    sync.Mutex
	lines []string
	done  chan struct{}
	once  sync.Once
}

func newCLIFakeProc() *cliFakeProc { return &cliFakeProc{done: make(chan struct{})} }

// exit ends the process exactly once, so stop seams and cleanup can both end it.
func (p *cliFakeProc) exit() { p.once.Do(func() { close(p.done) }) }

func (p *cliFakeProc) PID() uint32 { return 4321 }

// WaitExit reports the process running for a zero timeout (the readiness alive
// check) and otherwise waits for the exit or the timeout.
func (p *cliFakeProc) WaitExit(timeout time.Duration) error {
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

func (p *cliFakeProc) KillJob() error { p.exit(); return nil }
func (p *cliFakeProc) Close()         {}
func (p *cliFakeProc) ConsoleWrite(line string) error {
	p.mu.Lock()
	p.lines = append(p.lines, line)
	p.mu.Unlock()
	return nil
}

// cliDaemon is a real in-process daemon for CLI tests.
type cliDaemon struct {
	URL   string
	Token string
	Auth  *auth.Authenticator
}

func newCLIDaemon(t *testing.T) *cliDaemon {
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
		StartProcess: func(context.Context, instance.Instance) (instance.Process, error) {
			// A live server per start: the crash watcher must see it running,
			// and a console stop must really end it.
			return newCLIFakeProc(), nil
		},
		StopProcess: func(_ context.Context, p instance.Process, timeout time.Duration) error {
			if fp, ok := p.(*cliFakeProc); ok {
				fp.exit()
			}
			return nil
		},
	})
	srv := &api.Server{
		Auth:       a,
		Sessions:   sessions.NewSessionManager(st.DB(), 10),
		Lifecycle:  lc,
		Tickets:    ws.NewTicketIssuer(),
		Events:     ws.NewEventBus(st.DB()),
		ConfigPath: filepath.Join(dir, "config.toml"),
		DataRoot:   dir,
		Port:       24817,
		StartedAt:  time.Now(),
	}
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(hs.Close)
	tok, err := os.ReadFile(filepath.Join(dir, "credentials", "cli.token"))
	if err != nil {
		t.Fatal(err)
	}
	return &cliDaemon{URL: hs.URL, Token: strings.TrimSpace(string(tok)), Auth: a}
}

func (d *cliDaemon) run(t *testing.T, args ...string) string {
	t.Helper()
	var out, errOut bytes.Buffer
	if err := run(args, &out, &errOut); err != nil {
		t.Fatalf("mctest %s: %v (stderr %s)", strings.Join(args, " "), err, errOut.String())
	}
	return out.String()
}

func TestCLIServerCommands(t *testing.T) {
	d := newCLIDaemon(t)
	base := []string{"--server", d.URL, "--token", d.Token}

	out := d.run(t, append([]string{"server", "create", "--software", "paper", "--version", "26.3", "--autostart=false"}, base...)...)
	if !strings.Contains(out, "operation") || !strings.Contains(out, "instance") {
		t.Fatalf("create output = %q", out)
	}
	// The instance id is the last field of the create line.
	fields := strings.Fields(strings.TrimSpace(out))
	id := fields[len(fields)-1]
	if id == "" {
		t.Fatal("no instance id in create output")
	}

	if out := d.run(t, append([]string{"server", "list"}, base...)...); !strings.Contains(out, id) {
		t.Fatalf("list output %q does not contain %s", out, id)
	}
	for _, sub := range []string{"start", "stop", "restart"} {
		if out := d.run(t, append(append([]string{"server", sub}, base...), id)...); !strings.Contains(out, "operation") {
			t.Fatalf("%s output = %q", sub, out)
		}
	}
	if out := d.run(t, append(append([]string{"server", "console"}, base...), id, "say", "hello")...); out != "" {
		t.Fatalf("console output = %q", out)
	}
	if out := d.run(t, append(append([]string{"server", "logs"}, base...), id)...); !strings.Contains(out, "cursor") {
		t.Fatalf("logs output = %q", out)
	}
	if out := d.run(t, append(append([]string{"server", "get"}, base...), id)...); !strings.Contains(out, "game_port") || !strings.Contains(out, "address") {
		t.Fatalf("get output = %q, want game_port and address", out)
	}
	if out := d.run(t, append(append([]string{"server", "logs"}, base...), "--limit", "2", id)...); !strings.Contains(out, "cursor") {
		t.Fatalf("logs with trailing flags output = %q", out)
	}
	if err := run(append(append([]string{"server", "destroy"}, base...), id), io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "--confirm") {
		t.Fatalf("destroy without --confirm = %v, want confirmation error", err)
	}
	if out := d.run(t, append(append([]string{"server", "destroy", "--confirm"}, base...), id)...); !strings.Contains(out, "operation") {
		t.Fatalf("destroy output = %q", out)
	}
}

func TestCLIAuthCommands(t *testing.T) {
	d := newCLIDaemon(t)
	base := []string{"--server", d.URL, "--token", d.Token}

	out := d.run(t, append(append([]string{"auth", "create-agent", "--allow-build"}, base...), "worker")...)
	fields := strings.Fields(out)
	if len(fields) != 2 || fields[0] != "agent-worker" {
		t.Fatalf("create-agent output = %q", out)
	}
	if out := d.run(t, append(append([]string{"auth", "rotate"}, base...), "agent-worker")...); strings.TrimSpace(out) == "" {
		t.Fatal("rotate printed no token")
	}
	if out := d.run(t, append(append([]string{"auth", "revoke"}, base...), "agent-worker")...); !strings.Contains(out, "revoked") {
		t.Fatalf("revoke output = %q", out)
	}
}

func TestCLIEulaShow(t *testing.T) {
	dir := t.TempDir()
	var out, errOut bytes.Buffer
	if err := run([]string{"eula", "show", "--data-root", dir}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "not accepted") {
		t.Fatalf("eula show = %q", out.String())
	}
	// A record with an incomplete payload or the wrong text hash is not an
	// acceptance, matching the real daemon gate (#79).
	if err := os.WriteFile(filepath.Join(dir, "eula-acceptance.json"), []byte(`{"accepted_at":"2026-12-16"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := run([]string{"eula", "show", "--data-root", dir}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "not accepted") {
		t.Fatalf("eula show with incomplete record = %q", out.String())
	}
	e := eula.New(filepath.Join(dir, "eula-acceptance.json"), eula.Text)
	if _, err := e.Accept(auth.Credential{ID: "ui", Class: "admin"}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := run([]string{"eula", "show", "--data-root", dir}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "accepted") || strings.Contains(out.String(), "not accepted") {
		t.Fatalf("eula show after acceptance = %q", out.String())
	}
	// Same record after the EULA text changed: the gate refuses it, so show
	// must agree instead of printing accepted.
	if err := os.WriteFile(filepath.Join(dir, "eula-acceptance.json"), []byte(`{"accepted_at":"2026-12-16T00:00:00Z","accepted_by":"ui","eula_text_sha256":"deadbeef"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := run([]string{"eula", "show", "--data-root", dir}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "not accepted") {
		t.Fatalf("eula show with stale text hash = %q", out.String())
	}
}

func TestCLIDAemonStatusAndStart(t *testing.T) {
	d := newCLIDaemon(t)
	root := t.TempDir()

	var out, errOut bytes.Buffer
	if err := run([]string{"daemon", "status", "--server", d.URL, "--data-root", root}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "running") {
		t.Fatalf("status = %q", out.String())
	}

	out.Reset()
	if err := run([]string{"daemon", "start", "--server", d.URL, "--data-root", root}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "already running") {
		t.Fatalf("start against a live daemon = %q", out.String())
	}

	// A dead endpoint reports not running instead of an error.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := "http://127.0.0.1:" + strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	ln.Close()
	out.Reset()
	if err := run([]string{"daemon", "status", "--server", dead, "--data-root", root}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "not running") {
		t.Fatalf("dead status = %q", out.String())
	}
}

func TestCLIDAemonStop(t *testing.T) {
	root := t.TempDir()
	cmd := exec.Command("cmd", "/c", "ping -n 60 127.0.0.1 >nul")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	if err := writePIDFile(root, pid); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if err := run([]string{"daemon", "stop", "--data-root", root}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "stopped") {
		t.Fatalf("stop = %q", out.String())
	}
	deadline := time.Now().Add(5 * time.Second)
	for processAlive(pid) {
		if time.Now().After(deadline) {
			t.Fatal("daemon process still alive after stop")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(pidFilePath(root)); !os.IsNotExist(err) {
		t.Fatalf("pid file still present: %v", err)
	}

	// A stale pid file (pid reused by another process) must not kill it.
	other := exec.Command("cmd", "/c", "ping -n 60 127.0.0.1 >nul")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	otherPID := other.Process.Pid
	t.Cleanup(func() { _ = other.Process.Kill(); _ = other.Wait() })
	stale := fmt.Sprintf("%d %d", otherPID, time.Now().Add(-time.Hour).UnixNano())
	if err := os.WriteFile(pidFilePath(root), []byte(stale), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := run([]string{"daemon", "stop", "--data-root", root}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "stale") {
		t.Fatalf("stale stop = %q", out.String())
	}
	if !processAlive(otherPID) {
		t.Fatal("stale pid file killed an unrelated process")
	}
}

// --graceful-only is the desktop restart's stop: when the daemon cannot be
// asked to shut down, it must fail without killing the process (whose Job
// Objects would take running Minecraft servers with it).
func TestCLIDAemonStopGracefulOnlyFailsClosed(t *testing.T) {
	root := t.TempDir()
	cmd := exec.Command("cmd", "/c", "ping -n 60 127.0.0.1 >nul")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	if err := writePIDFile(root, pid); err != nil {
		t.Fatal(err)
	}
	// A dead endpoint makes the shutdown request fail deterministically.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := "http://127.0.0.1:" + strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	ln.Close()

	var out, errOut bytes.Buffer
	err = run([]string{"daemon", "stop", "--graceful-only", "--server", dead, "--data-root", root}, &out, &errOut)
	if err == nil {
		t.Fatal("graceful-only stop against an unreachable daemon: want an error")
	}
	if !processAlive(pid) {
		t.Fatal("graceful-only stop killed the daemon")
	}
	if !strings.Contains(err.Error(), "gracefully") {
		t.Errorf("error %q does not explain the failed graceful stop", err)
	}
}

func TestCLIDAemonRun(t *testing.T) {	dir := t.TempDir()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	cfg := config.Default()
	cfg.DaemonPort = port
	if err := config.Save(configPath(dir), cfg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- daemonServe(ctx, dir, io.Discard) }()

	url := fmt.Sprintf("http://127.0.0.1:%d/api/v1/health", port)
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := http.Get(url)
		if err == nil {
			resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("daemon never became healthy: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("daemonServe: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("daemon did not stop")
	}
}

func TestEnvTokenWins(t *testing.T) {
	d := newCLIDaemon(t)
	t.Setenv("MCTEST_TOKEN", d.Token)
	var out, errOut bytes.Buffer
	if err := run([]string{"server", "list", "--server", d.URL, "--token", "bogus"}, &out, &errOut); err != nil {
		t.Fatalf("env token must win over --token: %v (%s)", err, errOut.String())
	}
}
