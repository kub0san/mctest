package daemon_test

import (
	"context"
	"os"
	"path/filepath"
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
	want := []string{"db_integrity", "ports", "java", "hub", "disk_budget"}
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
