package daemon_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mctest/internal/daemon"
	"mctest/internal/daemon/hub"
	"mctest/internal/instance"
	"mctest/internal/provision"
)

// fakeJDK builds a JavaMgr over a temp dir that looks like one installed JDK.
func fakeJDK(t *testing.T, major string) *provision.JavaMgr {
	t.Helper()
	root := t.TempDir()
	jdk := filepath.Join(root, "jdk")
	if err := os.MkdirAll(filepath.Join(jdk, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jdk, "bin", "java.exe"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jdk, "release"), []byte("JAVA_VERSION=\""+major+"\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return provision.NewJavaMgr([]string{root}, "")
}

// healthyHub answers the handshake without touching a real port.
func healthyHub() *hub.Hub {
	return &hub.Hub{
		Port: 7999,
		Probe: func(context.Context, string) (hub.Health, error) {
			return hub.Health{Version: hub.DefaultVersion}, nil
		},
		Lookup: func(int) (hub.ProcessInfo, bool) { return hub.ProcessInfo{}, false },
	}
}

func TestDoctorReportsEachCheck(t *testing.T) {
	h := newHarness(t)
	id := h.create(instance.CreateRequest{Category: instance.Temporary})
	d := &daemon.Diagnostics{
		Store:        h.st,
		Hub:          healthyHub(),
		Java:         fakeJDK(t, "21"),
		Ports:        h.rec.Ports(),
		DataRoot:     h.dir,
		DiskBudgetGB: 1,
		BindTest:     func(int) error { return nil },
		DiskFree:     func(string) (uint64, error) { return 2 << 30, nil },
	}

	rep, err := d.Doctor(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"db_integrity", "ports", "java", "hub", "disk_budget",
		"instance_state", "instance_world", "instance_eula", "instance_log"}
	got := map[string]daemon.Check{}
	for _, c := range rep.Checks {
		got[c.Name] = c
	}
	if len(rep.Checks) != len(want) {
		t.Fatalf("checks = %v, want exactly %v", rep.Checks, want)
	}
	for _, name := range want {
		c, ok := got[name]
		if !ok {
			t.Fatalf("check %q missing from %v", name, rep.Checks)
		}
		switch c.Status {
		case daemon.CheckOK, daemon.CheckWARN, daemon.CheckFAIL:
		default:
			t.Fatalf("check %q has invalid status %q", name, c.Status)
		}
		if c.Detail == "" {
			t.Fatalf("check %q has no detail", name)
		}
	}
}

// TestDoctorInstanceScopedChecks proves the doctor reads the instance itself,
// not just the daemon: state/mirror agreement, the world dir, the EULA gate and
// SEVERE/ERROR lines in its log.
func TestDoctorInstanceScopedChecks(t *testing.T) {
	h := newHarness(t)
	id := h.create(instance.CreateRequest{Category: instance.Temporary})
	d := searchDiag(h)

	var dir string
	if err := h.st.DB().QueryRow(`SELECT COALESCE(dir,'') FROM instances WHERE id = ?`, id).Scan(&dir); err != nil {
		t.Fatal(err)
	}
	root := instance.InstanceRoot(h.dir, id, dir)
	server := filepath.Join(root, "server")
	for _, sub := range []string{"world", "logs"} {
		if err := os.MkdirAll(filepath.Join(server, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(server, "eula.txt"), []byte("eula=true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(server, "logs", "latest.log"),
		[]byte("[00:00:00] [Server thread/INFO]: started\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	statuses := func() map[string]daemon.Check {
		t.Helper()
		rep, err := d.Doctor(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]daemon.Check{}
		for _, c := range rep.Checks {
			out[c.Name] = c
		}
		return out
	}

	for _, name := range []string{"instance_state", "instance_world", "instance_eula", "instance_log"} {
		if got := statuses()[name].Status; got != daemon.CheckOK {
			t.Fatalf("%s = %s, want OK for a healthy instance", name, got)
		}
	}

	// Break each instance-scoped input: the doctor must notice.
	if err := os.RemoveAll(filepath.Join(server, "world")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(server, "eula.txt"), []byte("eula=false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(server, "logs", "latest.log"),
		[]byte("[00:00:00] [Server thread/ERROR]: boom\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := instance.WriteMirror(root, instance.Mirror{ID: id, State: instance.READY}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"instance_state", "instance_world", "instance_eula", "instance_log"} {
		if got := statuses()[name].Status; got != daemon.CheckWARN {
			t.Fatalf("%s = %s, want WARN after breaking it", name, got)
		}
	}

	// An unknown id is a FAIL, not a silent global report.
	rep, err := d.Doctor(context.Background(), "does-not-exist")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range rep.Checks {
		if c.Name == "instance_state" && c.Status == daemon.CheckFAIL {
			return
		}
	}
	t.Fatal("unknown instance did not produce a FAIL instance_state check")
}

func TestDoctorHubUnavailableIsWarn(t *testing.T) {
	h := newHarness(t)
	id := h.create(instance.CreateRequest{Category: instance.Temporary})
	d := &daemon.Diagnostics{
		Store: h.st,
		Hub: &hub.Hub{
			Port: 7999,
			Probe: func(context.Context, string) (hub.Health, error) {
				return hub.Health{}, hub.ErrNotListening
			},
			Lookup: func(int) (hub.ProcessInfo, bool) { return hub.ProcessInfo{}, false },
		},
		Java:         fakeJDK(t, "21"),
		Ports:        h.rec.Ports(),
		DataRoot:     h.dir,
		DiskBudgetGB: 1,
		BindTest:     func(int) error { return nil },
		DiskFree:     func(string) (uint64, error) { return 2 << 30, nil },
	}

	rep, err := d.Doctor(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range rep.Checks {
		if c.Name != "hub" {
			continue
		}
		if c.Status != daemon.CheckWARN {
			t.Fatalf("hub status = %q (%s), want WARN", c.Status, c.Detail)
		}
		return
	}
	t.Fatal("hub check missing")
}

func TestStartupTimingPersisted(t *testing.T) {
	h := newHarness(t)
	id := h.create(instance.CreateRequest{Category: instance.Temporary})
	if _, err := h.lc.Start(h.ctx, id); err != nil {
		t.Fatalf("start: %v", err)
	}

	var rows int
	var millis int64
	var outcome string
	if err := h.st.DB().QueryRow(
		`SELECT COUNT(*), COALESCE(MIN(millis), -1), COALESCE(MIN(outcome), '') FROM startup_runs WHERE instance_id = ?`,
		id).Scan(&rows, &millis, &outcome); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("startup_runs rows = %d, want exactly 1", rows)
	}
	if millis < 0 {
		t.Fatalf("millis = %d, want >= 0", millis)
	}
	if outcome != "ready" {
		t.Fatalf("outcome = %q, want ready", outcome)
	}
}

// searchDiag builds the read-only diagnostics surface over the harness store.
func searchDiag(h *harness) *daemon.Diagnostics {
	return &daemon.Diagnostics{Store: h.st, DataRoot: h.dir}
}

// writeLatestLog writes the instance's logs/latest.log fixture.
func writeLatestLog(t *testing.T, h *harness, id, content string) {
	t.Helper()
	var dir string
	if err := h.st.DB().QueryRow(`SELECT COALESCE(dir,'') FROM instances WHERE id = ?`, id).Scan(&dir); err != nil {
		t.Fatal(err)
	}
	root := instance.Instance{ID: id, Dir: dir}.WorkingDir(h.dir)
	if err := os.MkdirAll(filepath.Join(root, "logs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "logs", "latest.log"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSearchLogs(t *testing.T) {
	ctx := context.Background()

	t.Run("page cap and cursor continuation", func(t *testing.T) {
		h := newHarness(t)
		id := h.create(instance.CreateRequest{Category: instance.Temporary})
		var b strings.Builder
		for i := 0; i < 250; i++ {
			fmt.Fprintf(&b, "match %03d\n", i)
		}
		content := b.String()
		writeLatestLog(t, h, id, content)
		d := searchDiag(h)

		first, err := d.SearchLogs(ctx, id, "match", 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(first.Lines) != 200 {
			t.Fatalf("first page lines = %d, want 200", len(first.Lines))
		}
		if first.Done {
			t.Fatal("first page reported Done with 50 matches left")
		}
		var wantCursor int64
		for i := 0; i < 200; i++ {
			wantCursor += int64(len(fmt.Sprintf("match %03d\n", i)))
		}
		if first.NextCursor != wantCursor {
			t.Fatalf("NextCursor = %d, want %d (byte offset after the last consumed line)", first.NextCursor, wantCursor)
		}
		if first.Lines[0] != "match 000" || first.Lines[199] != "match 199" {
			t.Fatalf("first page = %q .. %q", first.Lines[0], first.Lines[199])
		}

		second, err := d.SearchLogs(ctx, id, "match", first.NextCursor, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(second.Lines) != 50 {
			t.Fatalf("second page lines = %d, want 50", len(second.Lines))
		}
		if !second.Done {
			t.Fatal("second page did not report Done at EOF")
		}
		if second.NextCursor != int64(len(content)) {
			t.Fatalf("second NextCursor = %d, want file size %d", second.NextCursor, len(content))
		}
		for i, line := range second.Lines {
			if want := fmt.Sprintf("match %03d", 200+i); line != want {
				t.Fatalf("second page[%d] = %q, want %q (no duplicates, no skips)", i, line, want)
			}
		}
	})

	t.Run("truncated line advances the cursor past the full line", func(t *testing.T) {
		h := newHarness(t)
		id := h.create(instance.CreateRequest{Category: instance.Temporary})
		long := strings.Repeat("x", 20*1024)
		content := long + "\nplain\n"
		writeLatestLog(t, h, id, content)
		d := searchDiag(h)

		chunk, err := d.SearchLogs(ctx, id, "x", 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(chunk.Lines) != 1 {
			t.Fatalf("lines = %d, want 1", len(chunk.Lines))
		}
		if !strings.Contains(chunk.Lines[0], "[truncated") {
			t.Fatalf("20 KiB line was not truncated: %d bytes", len(chunk.Lines[0]))
		}
		if !chunk.Done {
			t.Fatal("not Done at EOF")
		}
		if chunk.NextCursor != int64(len(content)) {
			t.Fatalf("NextCursor = %d, want %d (the whole line was consumed)", chunk.NextCursor, len(content))
		}
		next, err := d.SearchLogs(ctx, id, "x", chunk.NextCursor, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(next.Lines) != 0 || !next.Done {
			t.Fatalf("follow-up at EOF = %+v, want empty and Done", next)
		}
	})

	t.Run("case-insensitive match and Done at EOF", func(t *testing.T) {
		h := newHarness(t)
		id := h.create(instance.CreateRequest{Category: instance.Temporary})
		content := "Hello World\nsecond LINE\n"
		writeLatestLog(t, h, id, content)
		d := searchDiag(h)

		chunk, err := d.SearchLogs(ctx, id, "line", 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(chunk.Lines) != 1 || chunk.Lines[0] != "second LINE" {
			t.Fatalf("lines = %v, want [second LINE]", chunk.Lines)
		}
		if !chunk.Done || chunk.NextCursor != int64(len(content)) {
			t.Fatalf("Done=%t NextCursor=%d, want true/%d", chunk.Done, chunk.NextCursor, len(content))
		}
	})

	t.Run("limit bounds one page and the cursor continues after it", func(t *testing.T) {
		h := newHarness(t)
		id := h.create(instance.CreateRequest{Category: instance.Temporary})
		var b strings.Builder
		for i := 0; i < 25; i++ {
			fmt.Fprintf(&b, "match %02d\n", i)
		}
		writeLatestLog(t, h, id, b.String())
		d := searchDiag(h)

		first, err := d.SearchLogs(ctx, id, "match", 0, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(first.Lines) != 10 || first.Lines[9] != "match 09" || first.Done {
			t.Fatalf("first page = %d lines ending %q done=%t, want 10 ending match 09", len(first.Lines), first.Lines[len(first.Lines)-1], first.Done)
		}
		second, err := d.SearchLogs(ctx, id, "match", first.NextCursor, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(second.Lines) != 10 || second.Lines[0] != "match 10" {
			t.Fatalf("second page = %d lines starting %q, want match 10 (no skip)", len(second.Lines), second.Lines[0])
		}
	})

	t.Run("no match is an empty done page at EOF", func(t *testing.T) {
		h := newHarness(t)
		id := h.create(instance.CreateRequest{Category: instance.Temporary})
		content := "alpha\nbeta\n"
		writeLatestLog(t, h, id, content)
		d := searchDiag(h)

		chunk, err := d.SearchLogs(ctx, id, "absent", 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(chunk.Lines) != 0 {
			t.Fatalf("lines = %v, want none", chunk.Lines)
		}
		if !chunk.Done {
			t.Fatal("not Done at EOF")
		}
		if chunk.NextCursor != int64(len(content)) {
			t.Fatalf("NextCursor = %d, want %d", chunk.NextCursor, len(content))
		}
	})
}
