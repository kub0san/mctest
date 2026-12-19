package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"mctest/internal/config"
	"mctest/internal/daemon/auth"
	"mctest/internal/instance"
	"mctest/internal/store"
)

// TestZeroBudgetLifecycleRejectsCreate documents why every production wiring
// must pass real budgets: with the zero value ReserveCreateTx compares against
// 0 and rejects every create (the 256 MB daemon reserve alone exceeds it).
func TestZeroBudgetLifecycleRejectsCreate(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ports, err := instance.NewPorts(8)
	if err != nil {
		t.Fatal(err)
	}
	lc := instance.NewLifecycle(st.DB(), ports, instance.LifecycleConfig{})
	ctx := auth.WithInternalPrincipal(context.Background(), "test")
	if _, err := lc.Create(ctx, instance.CreateRequest{Software: "paper", Version: "26.3", HeapMB: 1024}); auth.CodeOf(err) != "QUOTA_EXCEEDED" {
		t.Fatalf("zero-budget create error = %v, want QUOTA_EXCEEDED", err)
	}
}

// TestLifecycleConfigCarriesBudgets is the wiring guard: daemon and migrate
// both build their Lifecycle from config, so the shared helper must carry the
// RAM and disk budgets or no create can ever succeed.
func TestLifecycleConfigCarriesBudgets(t *testing.T) {
	cfg := config.Default()
	lc := lifecycleConfig(t.TempDir(), cfg)
	if lc.RAMBudgetMB <= 0 {
		t.Fatalf("RAMBudgetMB = %d: every create would be rejected; want the host memory budget", lc.RAMBudgetMB)
	}
	if want := int64(cfg.DiskBudgetGB) << 30; lc.DiskBudgetBytes != want {
		t.Fatalf("DiskBudgetBytes = %d, want %d (disk_budget_gb)", lc.DiskBudgetBytes, want)
	}
}

func TestRAMBudgetSource(t *testing.T) {
	if got := ramBudgetFrom(32*1024, nil); got != 16*1024 {
		t.Fatalf("ramBudgetFrom(32 GiB) = %d, want half (16 GiB)", got)
	}
	if got := ramBudgetFrom(0, errors.New("no memory info")); got != DefaultRAMBudgetMB {
		t.Fatalf("ramBudgetFrom(unknown) = %d, want the documented default %d", got, DefaultRAMBudgetMB)
	}
}

func TestRemoveInstanceDirIsSafeDeleter(t *testing.T) {
	outer := t.TempDir()
	inside := filepath.Join(outer, "instances", "i-1", "server")
	if err := os.MkdirAll(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inside, "world.dat"), []byte("w"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	remove := lifecycleConfig(outer, cfg).RemoveInstanceDir
	if remove == nil {
		t.Fatal("RemoveInstanceDir must be wired in production lifecycleConfig")
	}
	if err := remove(inside); err != nil {
		t.Fatalf("safe delete inside instances root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outer, "instances")); err != nil {
		t.Fatalf("instance root itself deleted: %v", err)
	}
	outside := filepath.Join(t.TempDir(), "escape")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := remove(outside); err == nil {
		t.Fatal("safe deleter accepted a path outside the instance root")
	}
}
