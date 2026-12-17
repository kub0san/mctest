package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"mctest/internal/baseline"
	"mctest/internal/store"
)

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

	if err := recoverBaselineDirs(context.Background(), b); err != nil {
		t.Fatal(err)
	}

	if data, err := os.ReadFile(filepath.Join(target, "level.dat")); err != nil || string(data) != "old data" {
		t.Errorf("target not recovered from the aside dir: %q, %v", data, err)
	}
	for _, path := range []string{aside, failed, staging} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s was not cleaned up", path)
		}
	}
}
