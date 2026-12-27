package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mctest/internal/baseline"
	"mctest/internal/config"
	"mctest/internal/store"
)

// TestAwaitDaemonHealth: the start wait is status-aware - an exited child is a
// failure that drops its pid file, a live-but-slow child is reported as
// started, and a healthy one succeeds.
func TestAwaitDaemonHealth(t *testing.T) {
	root := t.TempDir()
	pidFile := pidFilePath(root)
	if err := os.WriteFile(pidFile, []byte("123 456"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	never := func(string) bool { return false }

	// The child exited: fail now and remove the stale pid file.
	err := awaitDaemonHealth("http://127.0.0.1:1", 123, root, &out, time.Minute, never, func(int) bool { return false })
	if err == nil || !strings.Contains(err.Error(), "exited") {
		t.Fatalf("exited child = %v, want an error naming the exit", err)
	}
	if _, statErr := os.Stat(pidFile); !os.IsNotExist(statErr) {
		t.Fatalf("pid file still present after an exited child: %v", statErr)
	}

	// Alive but not healthy at the deadline: a tracked daemon, not a failure.
	out.Reset()
	if err := awaitDaemonHealth("http://127.0.0.1:1", 123, root, &out, 0, never, func(int) bool { return true }); err != nil {
		t.Fatalf("slow child = %v, want nil (started but not healthy)", err)
	}
	if !strings.Contains(out.String(), "not yet healthy") {
		t.Fatalf("output = %q, want the started-but-not-healthy note", out.String())
	}

	// Healthy: the normal success path.
	out.Reset()
	if err := awaitDaemonHealth("http://127.0.0.1:1", 123, root, &out, time.Minute, func(string) bool { return true }, func(int) bool { return true }); err != nil {
		t.Fatalf("healthy child = %v", err)
	}
	if !strings.Contains(out.String(), "daemon started (pid 123)") {
		t.Fatalf("output = %q, want the started line", out.String())
	}
}

// TestStartupRecoversBaselineDirs proves the daemon startup helper repairs a
// killed restore (the aside dir may hold the only good copy) before discarding
// stale staging.
func TestStartupRecoversBaselineDirs(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	instRoot := filepath.Join(dir, "instances", "i1")
	target := filepath.Join(instRoot, "server")
	write(filepath.Join(target, "level.dat"), "old data")
	if _, err := st.DB().Exec(`INSERT INTO instances(id, state, category, owner, cleanup_policy, heap_mb, dir)
		VALUES ('i1','STOPPED','temporary','user','immediate',1024,?)`, instRoot); err != nil {
		t.Fatal(err)
	}

	b := &baseline.Baselines{DB: st.DB(), Root: filepath.Join(dir, "baselines"), DataRoot: dir}

	// A kill between the swap's two renames: no target, data in the aside.
	aside := target + ".restore-old-crash"
	if err := os.Rename(target, aside); err != nil {
		t.Fatal(err)
	}
	failed := target + ".restore-failed-x"
	write(filepath.Join(failed, "half"), "junk")
	staging := filepath.Join(b.Root, ".staging", "capture-stale")
	write(filepath.Join(staging, "partial"), "junk")
	// A kill between a capture's rename and its row transaction leaves an
	// unregistered final baseline dir (#54).
	orphan := filepath.Join(b.Root, "unregistered-orphan")
	write(filepath.Join(orphan, "junk"), "junk")

	if err := recoverBaselineDirs(context.Background(), b); err != nil {
		t.Fatal(err)
	}

	if data, err := os.ReadFile(filepath.Join(target, "level.dat")); err != nil || string(data) != "old data" {
		t.Errorf("target not recovered from the aside dir: %q, %v", data, err)
	}
	for _, path := range []string{aside, failed, staging, orphan} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s was not cleaned up", path)
		}
	}
}

// TestDaemonMaintenanceSweepsExpiredTempInstance is the production wiring for
// the cleanup sweeper: a running daemon (daemonServe, the same path as
// `mctest daemon run`) must apply the TTL policy to an expired temporary
// instance and delete it. Without the maintenance loop the instance leaks.
func TestDaemonMaintenanceSweepsExpiredTempInstance(t *testing.T) {
	root := t.TempDir()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()

	cfg := config.Default()
	cfg.DaemonPort = port
	if err := config.Save(configPath(root), cfg); err != nil {
		t.Fatal(err)
	}

	instDir := filepath.Join(root, "instances", "i-expired")
	if err := os.MkdirAll(instDir, 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(root, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour).UTC().Format("2006-01-02T15:04:05.000Z07:00")
	if _, err := st.DB().Exec(`INSERT INTO instances(id, state, category, owner, cleanup_policy,
			ttl_hours, expires_at, heap_mb, dir, last_activity_at)
		VALUES ('i-expired','STOPPED','temporary','agent:cred:sess','timeout',1,?,1024,?,?)`,
		past, instDir, past); err != nil {
		st.Close()
		t.Fatal(err)
	}
	st.Close()

	old := maintenanceInterval
	maintenanceInterval = 10 * time.Millisecond
	defer func() { maintenanceInterval = old }()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- daemonServe(ctx, root, io.Discard) }()

	probe, err := store.Open(filepath.Join(root, "db.sqlite"))
	if err != nil {
		cancel()
		<-done
		t.Fatal(err)
	}
	defer probe.Close()

	deadline := time.Now().Add(15 * time.Second)
	var state string
	for {
		err := probe.DB().QueryRow(`SELECT state FROM instances WHERE id = 'i-expired'`).Scan(&state)
		if err == nil && state == "DELETED" {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("the expired temporary instance was not cleaned by the running daemon (state %q, err %v)", state, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(instDir); !os.IsNotExist(err) {
		t.Fatalf("instance dir still present after cleanup: %v", err)
	}
	cancel()
	if err := <-done; err != nil && err != context.Canceled {
		t.Fatalf("daemonServe: %v", err)
	}
}
