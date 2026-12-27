package instance

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testDoneLine = `[12:00:00] [Server thread/INFO]: Done (3.456s)! For help, type "help"`

// readinessInstance makes an instance root with a server\logs directory and
// returns the instance and the latest.log path.
func readinessInstance(t *testing.T) (Instance, string) {
	t.Helper()
	root := t.TempDir()
	logDir := filepath.Join(root, "server", "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	return Instance{ID: "inst-ready", Dir: root}, filepath.Join(logDir, "latest.log")
}

func appendLog(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

func mustMark(t *testing.T, path string) LogMark {
	t.Helper()
	m, err := markLog(path)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func newTestReadiness(cfg ReadinessConfig) *Readiness {
	if cfg.PollInterval == 0 {
		cfg.PollInterval = 10 * time.Millisecond
	}
	if cfg.StartupTimeout == 0 {
		cfg.StartupTimeout = 2 * time.Second
	}
	if cfg.ProbeTimeout == 0 {
		cfg.ProbeTimeout = 200 * time.Millisecond
	}
	r := NewReadiness(cfg)
	r.Alive = func() bool { return true }
	return r
}

func findOutcome(out []Outcome, check string) (Outcome, bool) {
	for _, o := range out {
		if o.Check == check {
			return o, true
		}
	}
	return Outcome{}, false
}

func TestStaleDoneNeverCounts(t *testing.T) {
	inst, logPath := readinessInstance(t)
	appendLog(t, logPath, testDoneLine+"\n")
	mark := mustMark(t, logPath)

	r := newTestReadiness(ReadinessConfig{StartupTimeout: 150 * time.Millisecond, Stabilization: 0})
	out, err := r.Assess(context.Background(), inst, mark)
	if err == nil || Ready(out) {
		t.Fatalf("a Done before the spawn offset must be ignored: ready=%v err=%v", Ready(out), err)
	}
	if o, ok := findOutcome(out, "booted"); !ok || o.Status != StatusFail {
		t.Fatalf("booted outcome = %+v, want fail", o)
	}

	appendLog(t, logPath, testDoneLine+"\n")
	r2 := newTestReadiness(ReadinessConfig{StartupTimeout: 2 * time.Second, Stabilization: 0})
	out, err = r2.Assess(context.Background(), inst, mark)
	if err != nil || !Ready(out) {
		t.Fatalf("a fresh Done past the offset must count: ready=%v err=%v outcomes=%+v", Ready(out), err, out)
	}
}

func TestStartupDeadline(t *testing.T) {
	inst, logPath := readinessInstance(t)
	mark := mustMark(t, logPath)
	appendLog(t, logPath, "[12:00:00] [Server thread/INFO]: Starting minecraft server version 1.21.11\n")

	r := newTestReadiness(ReadinessConfig{StartupTimeout: 120 * time.Millisecond})
	out, err := r.Assess(context.Background(), inst, mark)
	if err == nil {
		t.Fatal("no Done within startup_timeout must be an error")
	}
	if Ready(out) {
		t.Fatal("timeout must never be READY")
	}
	o, ok := findOutcome(out, "booted")
	if !ok || o.Status != StatusFail || !strings.Contains(o.Detail, "timeout") {
		t.Fatalf("booted outcome = %+v, want fail with timeout detail", o)
	}
	if !strings.Contains(err.Error(), "Starting minecraft server") {
		t.Fatalf("timeout diagnostics must carry the log tail, got %v", err)
	}
}

func TestEnableThenDisableIsNotReady(t *testing.T) {
	inst, logPath := readinessInstance(t)
	mark := mustMark(t, logPath)
	appendLog(t, logPath, testDoneLine+"\n")
	appendLog(t, logPath, "[12:00:01] [Server thread/INFO]: [Essentials] Enabling Essentials v2.19.0\n")
	// The enable is consumed by a readiness poll first; only then does the
	// disable land, still inside the stabilization window.
	go func() {
		time.Sleep(80 * time.Millisecond)
		appendLog(t, logPath, "[12:00:02] [Server thread/INFO]: [Essentials] Disabling Essentials v2.19.0\n")
	}()

	r := newTestReadiness(ReadinessConfig{
		StartupTimeout: time.Second,
		Stabilization:  300 * time.Millisecond,
		Plugins:        []PluginSpec{{Name: "Essentials", Category: Required}},
	})
	out, err := r.Assess(context.Background(), inst, mark)
	if err == nil || Ready(out) {
		t.Fatalf("enabled-then-disabled plugin must not be READY: ready=%v err=%v", Ready(out), err)
	}
	o, ok := findOutcome(out, "plugin:essentials")
	if !ok || o.Status != StatusFail || !strings.Contains(o.Detail, "disabled") {
		t.Fatalf("plugin outcome = %+v, want fail for the disable (not for missing enable evidence)", o)
	}
}

func TestRotatedTruncatedMalformedLogs(t *testing.T) {
	inst, logPath := readinessInstance(t)
	appendLog(t, logPath, testDoneLine+"\n")
	appendLog(t, logPath, "junk with no newline at the end")
	mark := mustMark(t, logPath)

	go func() {
		time.Sleep(40 * time.Millisecond)
		// Rotation: latest.log becomes .1 and a fresh file starts empty.
		_ = os.Rename(logPath, logPath+".1")
		appendLog(t, logPath, "malformed line without structure\n")
		appendLog(t, logPath, "[12:00:03] [Server thread/INFO]: [Essentials] Enabling Essentials v2.19.0\n")
		// A truncated line: no trailing newline yet, continued later.
		appendLog(t, logPath, "[12:00:04] [Server thread/INFO]: partial ")
		time.Sleep(20 * time.Millisecond)
		appendLog(t, logPath, "line continued\n")
		appendLog(t, logPath, testDoneLine+"\n")
	}()

	r := newTestReadiness(ReadinessConfig{
		Stabilization: 20 * time.Millisecond,
		Plugins:       []PluginSpec{{Name: "Essentials", Category: Optional}},
	})
	out, err := r.Assess(context.Background(), inst, mark)
	if err != nil || !Ready(out) {
		t.Fatalf("rotation-aware readiness must recover: ready=%v err=%v outcomes=%+v", Ready(out), err, out)
	}
}

func TestPluginNameNormalization(t *testing.T) {
	inst, logPath := readinessInstance(t)
	mark := mustMark(t, logPath)
	appendLog(t, logPath, testDoneLine+"\n")
	appendLog(t, logPath, "[12:00:01] [Server thread/INFO]: [Essentials] Enabling Essentials v2.19.0\n")
	appendLog(t, logPath, "[12:00:02] [Server thread/INFO]: Enabling essentials-2.19\n")
	appendLog(t, logPath, "[12:00:03] [Server thread/ERROR]: java.lang.NullPointerException: unattributed\n")

	r := newTestReadiness(ReadinessConfig{
		Stabilization: 20 * time.Millisecond,
		Plugins:       []PluginSpec{{Name: "Essentials", Category: Optional}},
	})
	out, err := r.Assess(context.Background(), inst, mark)
	if err != nil || !Ready(out) {
		t.Fatalf("optional plugin must not block READY: ready=%v err=%v outcomes=%+v", Ready(out), err, out)
	}
	count := 0
	for _, o := range out {
		if strings.HasPrefix(o.Check, "plugin:") {
			count++
			if o.Check != "plugin:essentials" {
				t.Fatalf("unexpected plugin outcome %+v: all three spellings must attribute to one plugin", o)
			}
		}
	}
	if count != 1 {
		t.Fatalf("got %d plugin outcomes, want exactly 1: %+v", count, out)
	}
	diag, ok := findOutcome(out, "diagnostics")
	if !ok || !strings.Contains(diag.Detail, "NullPointerException") {
		t.Fatalf("unattributed SEVERE must go to diagnostics, got %+v", diag)
	}
}

func TestDependVsSoftdepend(t *testing.T) {
	enable := func(name, version string) string {
		return "[12:00:0" + version + "] [Server thread/INFO]: [" + name + "] Enabling " + name + " v" + version + ".0\n"
	}
	cases := []struct {
		name    string
		plugins []PluginSpec
		lines   []string
		want    bool
	}{
		{
			name: "required depend enabled first",
			plugins: []PluginSpec{
				{Name: "Alpha", Category: Required, Depends: []string{"Bravo"}},
				{Name: "Bravo", Category: Required},
			},
			lines: []string{enable("Bravo", "1"), enable("Alpha", "1")},
			want:  true,
		},
		{
			name: "required depend enabled after",
			plugins: []PluginSpec{
				{Name: "Alpha", Category: Required, Depends: []string{"Bravo"}},
				{Name: "Bravo", Category: Required},
			},
			lines: []string{enable("Alpha", "1"), enable("Bravo", "1")},
			want:  false,
		},
		{
			name: "missing softdepend does not block",
			plugins: []PluginSpec{
				{Name: "Alpha", Category: Required, SoftDepends: []string{"Charlie"}},
			},
			lines: []string{enable("Alpha", "1")},
			want:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inst, logPath := readinessInstance(t)
			mark := mustMark(t, logPath)
			appendLog(t, logPath, testDoneLine+"\n")
			for _, l := range tc.lines {
				appendLog(t, logPath, l)
			}
			r := newTestReadiness(ReadinessConfig{
				StartupTimeout: time.Second,
				Stabilization:  20 * time.Millisecond,
				Plugins:        tc.plugins,
			})
			out, err := r.Assess(context.Background(), inst, mark)
			if got := err == nil && Ready(out); got != tc.want {
				t.Fatalf("ready = %v, want %v (err %v, outcomes %+v)", got, tc.want, err, out)
			}
		})
	}
}

func TestBridgeHealthRequiresProtocol(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	held := make(chan net.Conn, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			held <- c // accept but never respond
		}
	}()
	defer func() {
		for {
			select {
			case c := <-held:
				c.Close()
			default:
				return
			}
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port

	inst, logPath := readinessInstance(t)
	appendLog(t, logPath, testDoneLine+"\n")
	mark := mustMark(t, logPath)

	r := newTestReadiness(ReadinessConfig{
		Stabilization: 0,
		ProbeTimeout:  100 * time.Millisecond,
		Bridges: []BridgeSpec{
			{Name: "DeveloperMCP", Category: Required, Enabled: true, Port: port, Kind: "http"},
		},
	})
	out, err := r.Assess(context.Background(), inst, mark)
	if err == nil || Ready(out) {
		t.Fatalf("a TCP listener that never speaks HTTP is not a healthy bridge: ready=%v err=%v", Ready(out), err)
	}
	o, ok := findOutcome(out, "bridge:DeveloperMCP")
	if !ok || o.Status != StatusFail {
		t.Fatalf("bridge outcome = %+v, want fail", o)
	}
}

func TestCraftwireUnsupportedIsWarning(t *testing.T) {
	inst, logPath := readinessInstance(t)
	mark := mustMark(t, logPath)
	appendLog(t, logPath, testDoneLine+"\n")

	r := newTestReadiness(ReadinessConfig{
		Stabilization: 0,
		Craftwire:     CraftwireSpec{Enabled: false},
	})
	out, err := r.Assess(context.Background(), inst, mark)
	if err != nil || !Ready(out) {
		t.Fatalf("a disabled hub must not block READY: ready=%v err=%v outcomes=%+v", Ready(out), err, out)
	}
	o, ok := findOutcome(out, "craftwire")
	if !ok || o.Category != Integration || o.Status != StatusWarn {
		t.Fatalf("craftwire outcome = %+v, want integration warning", o)
	}
}

func TestExitDuringReadiness(t *testing.T) {
	inst, logPath := readinessInstance(t)
	mark := mustMark(t, logPath)
	appendLog(t, logPath, "[12:00:00] [Server thread/ERROR]: Could not load plugin 'Essentials'\n")

	r := newTestReadiness(ReadinessConfig{})
	r.Alive = func() bool { return false }
	r.ExitCode = func() (int, bool) { return 1, true }
	out, err := r.Assess(context.Background(), inst, mark)
	if err == nil || Ready(out) {
		t.Fatalf("an exited process must never be READY: ready=%v err=%v", Ready(out), err)
	}
	if !strings.Contains(err.Error(), "exit code 1") {
		t.Fatalf("error must name the exit code, got %v", err)
	}
	if !strings.Contains(err.Error(), "Could not load plugin") {
		t.Fatalf("error must carry the log tail, got %v", err)
	}
}

func TestAmbiguityIsConservative(t *testing.T) {
	inst, logPath := readinessInstance(t)
	// A bare "Done (" without the duration/bang is not proof of a completed boot.
	appendLog(t, logPath, "[12:00:00] [Server thread/INFO]: Done (\n")
	mark := mustMark(t, logPath)

	r := newTestReadiness(ReadinessConfig{StartupTimeout: 100 * time.Millisecond})
	out, err := r.Assess(context.Background(), inst, mark)
	if err == nil || Ready(out) {
		t.Fatalf("ambiguous boot evidence must not be READY: ready=%v err=%v", Ready(out), err)
	}
}

// A booted, alive server whose console never answers the list probe is still
// usable: the missing reply is unproven console liveness, a warning, not a
// FAILED instance (#5).
func TestConsoleProbeWithoutReplyDoesNotFailBootedServer(t *testing.T) {
	inst, logPath := readinessInstance(t)
	mark := mustMark(t, logPath)
	appendLog(t, logPath, testDoneLine+"\n")

	var sent []string
	r := newTestReadiness(ReadinessConfig{Stabilization: 0})
	r.Console = func(cmd string) error { sent = append(sent, cmd); return nil }
	out, err := r.Assess(context.Background(), inst, mark)
	if err != nil || !Ready(out) {
		t.Fatalf("a booted server with an unanswered console probe must stay READY: ready=%v err=%v outcomes=%+v", Ready(out), err, out)
	}
	if len(sent) == 0 || sent[0] != "list" {
		t.Fatalf("console probe not sent: %v", sent)
	}
	o, ok := findOutcome(out, "responsive")
	if !ok || o.Status != StatusWarn {
		t.Fatalf("responsive outcome = %+v, want warn for the unproven console", o)
	}
}

// The probe still credits a real list reply: the check is kept, only its
// absence stops failing the instance.
func TestConsoleProbeReplyCreditsResponsive(t *testing.T) {
	inst, logPath := readinessInstance(t)
	mark := mustMark(t, logPath)
	appendLog(t, logPath, testDoneLine+"\n")

	r := newTestReadiness(ReadinessConfig{Stabilization: 0})
	r.Console = func(string) error {
		appendLog(t, logPath, "[12:00:05] [Server thread/INFO]: There are 0 of a max of 20 players online:\n")
		return nil
	}
	out, err := r.Assess(context.Background(), inst, mark)
	if err != nil || !Ready(out) {
		t.Fatalf("a console reply must keep the instance READY: ready=%v err=%v outcomes=%+v", Ready(out), err, out)
	}
	if o, ok := findOutcome(out, "responsive"); !ok || o.Status != StatusPass {
		t.Fatalf("responsive outcome = %+v, want pass after the list reply", o)
	}
}

func TestEnableEvidenceExactAndCountLine(t *testing.T) {
	r := &Readiness{cfg: ReadinessConfig{Plugins: []PluginSpec{{Name: "pvp-core", Category: Optional}}}}
	run := &readinessState{enabled: map[string]time.Time{}, failed: map[string]string{}}
	r.ingest(run, "[pvp-core] Loaded 5 recipes")
	if _, ok := run.enabled["pvp-core"]; ok {
		t.Fatal("count line 'Loaded 5 recipes' enabled the plugin")
	}
	r.ingest(run, "[pvp-core] Enabling pvp-core")
	if _, ok := run.enabled["pvp-core"]; !ok {
		t.Fatal("real enable line did not enable the plugin")
	}
	r2 := &Readiness{cfg: ReadinessConfig{Plugins: []PluginSpec{{Name: "pvp-core"}}}}
	if _, ok := r2.specFor("pvp-core-api"); ok {
		t.Fatal("prefix matching credited the sibling pvp-core-api for pvp-core")
	}
}

// TestLogTailDetectsTruncateAndRegrow (#75): a file truncated in place and
// regrown past the old offset must re-read from 0 instead of skipping the new
// leading lines.
func TestLogTailDetectsTruncateAndRegrow(t *testing.T) {
	_, logPath := readinessInstance(t)
	appendLog(t, logPath, "old line one\n")
	mark := mustMark(t, logPath)
	tail := newLogTail(logPath, mark)
	appendLog(t, logPath, "second\n")
	lines, err := tail.poll()
	if err != nil || len(lines) != 1 || lines[0] != "second" {
		t.Fatalf("first poll = %v, %v; want [second]", lines, err)
	}
	if err := os.WriteFile(logPath, []byte("brand new first line\n"+strings.Repeat("x", 120)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	lines, err = tail.poll()
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) == 0 || lines[0] != "brand new first line" {
		t.Fatalf("truncate+regrow lines = %v, want the new first line from offset 0", lines)
	}
}

// TestWebSocketBridgeProbeAcceptsConnection (#76): an authenticated bridge
// that rejects the anonymous upgrade is still listening and must pass.
func TestWebSocketBridgeProbeAcceptsConnection(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = c.Write([]byte("HTTP/1.1 401 Unauthorized\r\nContent-Length: 0\r\n\r\n"))
			c.Close()
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	inst, logPath := readinessInstance(t)
	mark := mustMark(t, logPath)
	appendLog(t, logPath, testDoneLine+"\n")
	r := newTestReadiness(ReadinessConfig{
		Stabilization: 0,
		Bridges: []BridgeSpec{
			{Name: "PaperWS", Category: Required, Enabled: true, Port: port, Kind: "websocket"},
		},
	})
	out, err := r.Assess(context.Background(), inst, mark)
	if err != nil || !Ready(out) {
		t.Fatalf("auth-rejecting websocket bridge must still pass: ready=%v err=%v outcomes=%+v", Ready(out), err, out)
	}
	if o, ok := findOutcome(out, "bridge:PaperWS"); !ok || o.Status != StatusPass {
		t.Fatalf("bridge outcome = %+v, want pass", o)
	}
}

// TestListReplyBeforeQueryDoesNotCreditResponsive (#76): a list-looking line
// already in the log before the console query was sent is not a reply.
func TestListReplyBeforeQueryDoesNotCreditResponsive(t *testing.T) {
	inst, logPath := readinessInstance(t)
	appendLog(t, logPath, testDoneLine+"\n")
	appendLog(t, logPath, "[12:00:05] [Server thread/INFO]: There are 0 of a max of 20 players online:/n")
	mark := mustMark(t, logPath)
	// Move the mark before the lines by creating a fresh log sequence: mark
	// at offset 0 of a file containing the lines, with the console attached.
	mark = LogMark{Name: logPath}
	r := newTestReadiness(ReadinessConfig{Stabilization: 0})
	r.Console = func(string) error { return nil }
	out, err := r.Assess(context.Background(), inst, mark)
	if err != nil || !Ready(out) {
		t.Fatalf("booted server with stale list line must stay READY: ready=%v err=%v", Ready(out), err)
	}
	if o, ok := findOutcome(out, "responsive"); !ok || o.Status == StatusPass {
		t.Fatalf("stale list line credited responsive: %+v", o)
	}
}

// TestDependencyOutsideConfigAndLaterEnable (#77): a dependency not listed in
// cfg.Plugins is satisfied by its enable line, and a later successful enable
// clears a dependency failure.
func TestDependencyOutsideConfigAndLaterEnable(t *testing.T) {
	t.Run("dependency outside config", func(t *testing.T) {
		inst, logPath := readinessInstance(t)
		mark := mustMark(t, logPath)
		appendLog(t, logPath, testDoneLine+"\n")
		appendLog(t, logPath, "[12:00:01] [Server thread/INFO]: [Bravo] Enabling Bravo v1.0\n")
		appendLog(t, logPath, "[12:00:02] [Server thread/INFO]: [Alpha] Enabling Alpha v1.0\n")
		r := newTestReadiness(ReadinessConfig{
			StartupTimeout: time.Second,
			Stabilization:  20 * time.Millisecond,
			Plugins:        []PluginSpec{{Name: "Alpha", Category: Required, Depends: []string{"Bravo"}}},
		})
		out, err := r.Assess(context.Background(), inst, mark)
		if err != nil || !Ready(out) {
			t.Fatalf("dependency outside config must be satisfiable: ready=%v err=%v outcomes=%+v", Ready(out), err, out)
		}
	})

	t.Run("later enable clears failure", func(t *testing.T) {
		inst, logPath := readinessInstance(t)
		mark := mustMark(t, logPath)
		appendLog(t, logPath, testDoneLine+"\n")
		appendLog(t, logPath, "[12:00:01] [Server thread/INFO]: [Alpha] Enabling Alpha v1.0\n")
		appendLog(t, logPath, "[12:00:02] [Server thread/INFO]: [Bravo] Enabling Bravo v1.0\n")
		appendLog(t, logPath, "[12:00:03] [Server thread/INFO]: [Alpha] Enabling Alpha v1.0\n")
		r := newTestReadiness(ReadinessConfig{
			StartupTimeout: time.Second,
			Stabilization:  20 * time.Millisecond,
			Plugins: []PluginSpec{
				{Name: "Alpha", Category: Required, Depends: []string{"Bravo"}},
				{Name: "Bravo", Category: Required},
			},
		})
		out, err := r.Assess(context.Background(), inst, mark)
		if err != nil || !Ready(out) {
			t.Fatalf("later enable must clear dependency failure: ready=%v err=%v outcomes=%+v", Ready(out), err, out)
		}
	})
}

// TestConsolePluginsQueryCreditsEnabled (#78): the console plugins response is
// level-1 evidence even when no enable log line matches.
func TestConsolePluginsQueryCreditsEnabled(t *testing.T) {
	inst, logPath := readinessInstance(t)
	mark := mustMark(t, logPath)
	appendLog(t, logPath, testDoneLine+"\n")
	r := newTestReadiness(ReadinessConfig{
		Stabilization: 0,
		Plugins:       []PluginSpec{{Name: "Essentials", Category: Required}},
	})
	var sent []string
	r.Console = func(cmd string) error {
		sent = append(sent, cmd)
		if cmd == "plugins" {
			appendLog(t, logPath, "[12:00:05] [Server thread/INFO]: Plugins (1): Essentials\n")
		}
		return nil
	}
	out, err := r.Assess(context.Background(), inst, mark)
	if err != nil || !Ready(out) {
		t.Fatalf("console plugins response must prove enable: ready=%v err=%v outcomes=%+v", Ready(out), err, out)
	}
	if o, ok := findOutcome(out, "plugin:essentials"); !ok || o.Status != StatusPass {
		t.Fatalf("plugin outcome = %+v, want pass", o)
	}
	found := false
	for _, c := range sent {
		if c == "plugins" {
			found = true
		}
	}
	if !found {
		t.Fatalf("console commands = %v, want a plugins query", sent)
	}
}
