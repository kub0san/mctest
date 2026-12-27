package store

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
)

func TestDSNEscapesWindowsPaths(t *testing.T) {
	db := filepath.Join(t.TempDir(), "data root #1", "db %x.sqlite")
	if err := os.MkdirAll(filepath.Dir(db), 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := Open(db)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	dsn := SQLiteDSN(db)
	if strings.Contains(dsn, "#1") || strings.Contains(dsn, "%x.sqlite") {
		t.Fatalf("unescaped DSN %q", dsn)
	}
	if !strings.Contains(dsn, "%231") || !strings.Contains(dsn, "%25x") {
		t.Fatalf("expected %%23/%%25 escaping in %q", dsn)
	}
	if !strings.HasPrefix(dsn, "file:") || !strings.Contains(dsn, "_pragma=journal_mode(WAL)") {
		t.Fatalf("dsn %q", dsn)
	}
}

func TestWALAndMigrations(t *testing.T) {
	db := filepath.Join(t.TempDir(), "db.sqlite")
	s, err := Open(db)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	var mode string
	if err := s.DB().QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if strings.ToLower(mode) != "wal" {
		t.Errorf("journal_mode = %q, want wal", mode)
	}
	var max int
	if err := s.DB().QueryRow("SELECT COALESCE(MAX(version),0) FROM schema_migrations").Scan(&max); err != nil {
		t.Fatal(err)
	}
	entries, err := fs.ReadDir(migrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	want := 0
	for _, e := range entries {
		var v int
		fmt.Sscanf(e.Name(), "%04d_", &v)
		if v > want {
			want = v
		}
	}
	if max != want {
		t.Errorf("schema version = %d, want %d (latest embedded migration)", max, want)
	}
}

func TestAppliedMigrationChecksumsAreEnforced(t *testing.T) {
	db := filepath.Join(t.TempDir(), "db.sqlite")
	s, err := Open(db)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	var missing int
	if err := s.DB().QueryRow("SELECT COUNT(*) FROM schema_migrations WHERE checksum IS NULL OR checksum = ''").Scan(&missing); err != nil {
		t.Fatal(err)
	}
	if missing != 0 {
		t.Fatalf("%d applied migrations have no checksum", missing)
	}
	// A recorded checksum that no longer matches the file means the migration
	// was edited after it ran: Open must refuse instead of ignoring it.
	if _, err := s.DB().Exec("UPDATE schema_migrations SET checksum = 'edited' WHERE version = 1"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := Open(db); err == nil {
		t.Fatal("Open accepted an applied migration whose content changed")
	} else if !strings.Contains(err.Error(), "changed after") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestMigrationChecksumsUpgradeLegacySchema(t *testing.T) {
	db := filepath.Join(t.TempDir(), "db.sqlite")
	s, err := Open(db)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	// A database from before checksums were recorded.
	if _, err := s.DB().Exec("ALTER TABLE schema_migrations DROP COLUMN checksum"); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s2, err := Open(db)
	if err != nil {
		t.Fatalf("reopen legacy db: %v", err)
	}
	defer s2.Close()
	var missing int
	if err := s2.DB().QueryRow("SELECT COUNT(*) FROM schema_migrations WHERE checksum IS NULL OR checksum = ''").Scan(&missing); err != nil {
		t.Fatal(err)
	}
	if missing != 0 {
		t.Fatalf("%d applied migrations still have no checksum after upgrade", missing)
	}
}

func TestIntegrityCheckAfterClose(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.IntegrityCheck(); err == nil {
		t.Fatal("IntegrityCheck on a closed store succeeded")
	}
}

func TestMissingExistingDBRequiresRecovery(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "db.sqlite")
	s, err := Open(db)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	s.Close()
	if _, err := os.Stat(filepath.Join(dir, "db.initialized")); err != nil {
		t.Fatalf("marker missing after first Open: %v", err)
	}
	if err := os.Remove(db); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(db); err == nil {
		t.Fatal("Open silently recreated a missing, previously initialized DB")
	} else if !strings.Contains(err.Error(), "recovery") {
		t.Fatalf("expected a recovery error, got %v", err)
	}
}

// A database that exists but lost its marker (copied/restored without it, or a
// marker write that failed after a successful migration) must be repaired on
// the next Open, otherwise the recovery guard silently stops protecting it.
func TestOpenRepairsMissingMarker(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "db.sqlite")
	s, err := Open(db)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	s.Close()
	marker := filepath.Join(dir, "db.initialized")
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(db)
	if err != nil {
		t.Fatalf("Open of an initialized DB without its marker: %v", err)
	}
	s2.Close()
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("marker not repaired: %v", err)
	}
	// The repaired marker protects the database again.
	if err := os.Remove(db); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(db); err == nil || !strings.Contains(err.Error(), "recovery") {
		t.Fatalf("missing DB after repair: err = %v, want a recovery error", err)
	}
}

// Every baseline delete and restore release filters artifact_refs by ref_id,
// which the (sha256, ref_type, ref_id) primary key cannot serve.
func TestArtifactRefsRefIDLookupUsesIndex(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	rows, err := s.DB().Query("EXPLAIN QUERY PLAN DELETE FROM artifact_refs WHERE ref_id = ?", "baseline-1")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(detail + "\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.String(), "idx_artifact_refs_ref") {
		t.Fatalf("ref_id delete does not use idx_artifact_refs_ref:\n%s", plan.String())
	}
}

// An existing but truncated DB is indistinguishable from a brand-new one to
// SQLite; the initialized marker is what proves it held state.
func TestTruncatedExistingDBRequiresRecovery(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "db.sqlite")
	s, err := Open(db)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	s.Close()
	if err := os.WriteFile(db, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(db); err == nil {
		t.Fatal("Open treated a truncated, previously initialized DB as a fresh one")
	} else if !strings.Contains(err.Error(), "recovery") {
		t.Fatalf("expected a recovery error, got %v", err)
	}
	// Deliberate rebuild is still possible.
	s2, err := OpenRebuild(db)
	if err != nil {
		t.Fatalf("OpenRebuild: %v", err)
	}
	defer s2.Close()
	if err := s2.IntegrityCheck(); err != nil {
		t.Fatalf("rebuilt DB integrity: %v", err)
	}
}

// TestConcurrentOpenMigratesOnce (#40): two processes opening the same
// database at the same moment must not both run a migration. The loser waits
// on the write lock, sees the version recorded inside its own transaction and
// skips it instead of dying on a duplicate column/table.
func TestConcurrentOpenMigratesOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	seed, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	seed.Close()

	// Simulate an older release with one pending migration: every opener has
	// to race to apply it.
	orig := migrations
	t.Cleanup(func() { migrations = orig })
	synth := fstest.MapFS{}
	entries, err := fs.ReadDir(orig, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		data, err := fs.ReadFile(orig, "migrations/"+e.Name())
		if err != nil {
			t.Fatal(err)
		}
		synth["migrations/"+e.Name()] = &fstest.MapFile{Data: data}
	}
	const pending = 9999
	synth["migrations/9999_concurrent_open_test.sql"] = &fstest.MapFile{
		Data: []byte("CREATE TABLE IF NOT EXISTS concurrent_open_marker (id INTEGER PRIMARY KEY);"),
	}
	migrations = synth

	const openers = 4
	var wg sync.WaitGroup
	errs := make(chan error, openers)
	start := make(chan struct{})
	for i := 0; i < openers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			s, err := Open(path)
			if err == nil {
				err = s.Close()
			}
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Open failed: %v", err)
		}
	}

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var n int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, pending).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("pending migration recorded %d times, want 1", n)
	}
}
