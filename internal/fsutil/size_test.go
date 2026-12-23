package fsutil

import (
	"os"
	"path/filepath"
	"testing"
)

// TestDataRootUsageCountsTheManagedSet: the disk budget measures the whole
// managed data set (instances, baselines incl. staging, caches, backups) and
// nothing else.
func TestDataRootUsageCountsTheManagedSet(t *testing.T) {
	root := t.TempDir()
	write := func(rel string, n int) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, make([]byte, n), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join("instances", "i1", "server", "world.dat"), 100)
	write(filepath.Join("baselines", ".staging", "bl1", "world.mca"), 200)
	write(filepath.Join("artifacts", "trash", "sha.jar"), 50)
	write(filepath.Join("cache", "server", "paper.jar"), 400)
	write(filepath.Join("backups", "db-1.sqlite"), 300)
	// Not prunable data: the live DB, credentials and logs never count.
	write("db.sqlite", 1000)
	write(filepath.Join("credentials", "ui.token"), 10)
	write(filepath.Join("logs", "daemon.log"), 999)

	got, err := DataRootUsage(root)
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(100 + 200 + 50 + 400 + 300); got != want {
		t.Fatalf("DataRootUsage = %d, want %d", got, want)
	}
	if n, err := DirSize(filepath.Join(root, "missing")); err != nil || n != 0 {
		t.Fatalf("DirSize(missing) = %d, %v; want 0, nil", n, err)
	}
}
