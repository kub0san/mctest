package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func TestBackupVerifiesAndRetains(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	var last BackupInfo
	for i := 0; i < 12; i++ {
		last, err = s.Backup(s.backupDir)
		if err != nil {
			t.Fatalf("backup %d: %v", i, err)
		}
		if !last.IntegrityOK || last.SHA256 == "" || last.Timestamp.IsZero() {
			t.Fatalf("backup %d info incomplete: %+v", i, last)
		}
	}

	backups, _ := filepath.Glob(filepath.Join(s.backupDir, "db-*.sqlite"))
	if len(backups) != 10 {
		t.Fatalf("retention: want 10 backups, got %d", len(backups))
	}
	tmps, _ := filepath.Glob(filepath.Join(s.backupDir, "*.tmp"))
	if len(tmps) != 0 {
		t.Fatalf("leftover tmp files: %v", tmps)
	}

	// A destination that cannot be created must leave no partial file.
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	badDest := filepath.Join(blocker, "sub")
	if _, err := s.Backup(badDest); err == nil {
		t.Fatal("backup into an impossible destination succeeded")
	}
	partials, _ := filepath.Glob(filepath.Join(dir, "*.tmp"))
	if len(partials) != 0 {
		t.Fatalf("partial files after failed backup: %v", partials)
	}
}

// A sidecar failure after the database rename must not leave a final backup
// without its .sha256: nothing could ever verify or prune it.
func TestBackupSidecarFailureLeavesNoOrphan(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	orig := renameFile
	renameFile = func(oldpath, newpath string) error {
		if strings.HasSuffix(newpath, ".sha256") {
			return errors.New("injected sidecar rename failure")
		}
		return os.Rename(oldpath, newpath)
	}
	defer func() { renameFile = orig }()

	if _, err := s.Backup(s.backupDir); err == nil {
		t.Fatal("backup succeeded despite the sidecar failure")
	}
	left, _ := filepath.Glob(filepath.Join(s.backupDir, "db-*"))
	if len(left) != 0 {
		t.Fatalf("orphaned backup files left behind: %v", left)
	}
}

// Retention must report a backup it cannot remove, not silently return nil.
func TestBackupPruneErrorIsSurfaced(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// A non-empty directory matching the backup glob can never be removed.
	blocked := filepath.Join(s.backupDir, "db-blocked.sqlite")
	if err := os.MkdirAll(blocked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blocked, "keep"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(blocked, old, old); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < s.backupRetention-1; i++ {
		if _, err := s.Backup(s.backupDir); err != nil {
			t.Fatalf("backup %d: %v", i, err)
		}
	}
	// The next backup pushes the directory past retention: its removal fails.
	_, err = s.Backup(s.backupDir)
	if err == nil || !strings.Contains(err.Error(), "db-blocked.sqlite") {
		t.Fatalf("prune error not surfaced: %v", err)
	}
}

func TestBackupTimerFires(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	ctx, cancel := context.WithCancel(context.Background())
	fired := make(chan BackupInfo, 4)
	s.StartBackupTimer(ctx, 20*time.Millisecond, func(b BackupInfo) { fired <- b })

	for i := 0; i < 2; i++ {
		select {
		case <-fired:
		case <-time.After(5 * time.Second):
			t.Fatalf("backup timer fired only %d times", i)
		}
	}
	cancel()
	time.Sleep(120 * time.Millisecond)
	for {
		select {
		case <-fired:
			continue
		default:
			return // no firings after cancel
		}
	}
}

// A restore that cannot stage its replacement must leave the live database
// untouched: before the fix the file was deleted before the copy was attempted.
func TestRestoreKeepsCurrentDBOnFailure(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "db.sqlite")
	s, err := Open(db)
	if err != nil {
		t.Fatal(err)
	}
	info, err := s.Backup(s.backupDir)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()

	// A directory where the staged copy goes makes the copy fail.
	if err := os.Mkdir(db+".restore.tmp", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := s.Restore(info.Path); err == nil {
		t.Fatal("restore succeeded despite the blocked staging path")
	}
	os.Remove(db + ".restore.tmp")

	reopened, err := Open(db)
	if err != nil {
		t.Fatalf("old database did not survive the failed restore: %v", err)
	}
	defer reopened.Close()
	if err := reopened.IntegrityCheck(); err != nil {
		t.Fatalf("old database integrity after failed restore: %v", err)
	}
}

// The .sha256 sidecar is only useful if restore checks it: a backup that
// passes integrity_check but is not the file that was hashed must be refused.
func TestRestoreVerifiesSidecar(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "db.sqlite")
	s, err := Open(db)
	if err != nil {
		t.Fatal(err)
	}
	info, err := s.Backup(s.backupDir)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()

	bad := strings.Repeat("0", 64) + "\n"
	if err := os.WriteFile(info.Path+".sha256", []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.Restore(info.Path); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("restore accepted a backup with a mismatched sidecar: %v", err)
	}

	// A missing sidecar is tolerated: older backups predate it.
	if err := os.Remove(info.Path + ".sha256"); err != nil {
		t.Fatal(err)
	}
	if err := s.Restore(info.Path); err != nil {
		t.Fatalf("restore without a sidecar: %v", err)
	}
}

// Recovery must not silently skip a backup whose sidecar does not match.
func TestRecoverRejectsMismatchedSidecar(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	info, err := s.Backup(s.backupDir)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()

	if err := os.WriteFile(info.Path+".sha256", []byte(strings.Repeat("0", 64)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Recover(); err == nil || !strings.Contains(err.Error(), "sidecar") {
		t.Fatalf("Recover ignored a mismatched sidecar: %v", err)
	}
}

func TestRestoreDropsSidecarsAndReopens(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "db.sqlite")
	s, err := Open(db)
	if err != nil {
		t.Fatal(err)
	}
	info, err := s.Backup(s.backupDir)
	if err != nil {
		t.Fatal(err)
	}

	// Restore is refused while the store is open (quiesce contract).
	if err := s.Restore(info.Path); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("restore while open: %v", err)
	}
	s.Close()

	// Corrupt the DB and leave stale sidecars behind.
	if err := os.WriteFile(db, []byte("garbage not a database"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, side := range []string{db + "-wal", db + "-shm"} {
		if err := os.WriteFile(side, []byte("stale"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := s.Restore(info.Path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	for _, side := range []string{db + "-wal", db + "-shm"} {
		if _, err := os.Stat(side); !os.IsNotExist(err) {
			t.Fatalf("stale sidecar %s survived restore", side)
		}
	}

	s2, err := Open(db)
	if err != nil {
		t.Fatalf("reopen after restore: %v", err)
	}
	defer s2.Close()
	if err := s2.IntegrityCheck(); err != nil {
		t.Fatalf("integrity after restore: %v", err)
	}
}

// TestPendingMigrationTakesBackupBeforeUpgrade (#43): when an existing
// database has embedded migrations that have not been applied, Open writes a
// verified backup first. A database already at the latest version and a brand
// new database produce no pre-migration backup.
func TestPendingMigrationTakesBackupBeforeUpgrade(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "db.sqlite")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// A fresh database has nothing to protect.
	if backups, _ := filepath.Glob(filepath.Join(s.backupDir, "db-*.sqlite")); len(backups) != 0 {
		t.Fatalf("new database produced a pre-migration backup: %v", backups)
	}
	s.Close()

	// Simulate an older release: the database is at the latest embedded
	// version, but the binaries carry one extra pending migration.
	origFS := migrations
	t.Cleanup(func() { migrations = origFS })
	entries, err := fs.ReadDir(origFS, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	latest := 0
	for _, e := range entries {
		var v int
		if _, err := fmt.Sscanf(e.Name(), "%04d_", &v); err == nil && v > latest {
			latest = v
		}
	}
	synth := fstest.MapFS{}
	for _, e := range entries {
		data, err := fs.ReadFile(origFS, "migrations/"+e.Name())
		if err != nil {
			t.Fatal(err)
		}
		synth["migrations/"+e.Name()] = &fstest.MapFile{Data: data}
	}
	synth[fmt.Sprintf("migrations/%04d_pending_test.sql", latest+1)] = &fstest.MapFile{
		Data: []byte("ALTER TABLE instances ADD COLUMN pending_test_flag INTEGER NOT NULL DEFAULT 0;"),
	}

	migrations = synth
	s2, err := Open(path)
	if err != nil {
		t.Fatalf("Open with a pending migration: %v", err)
	}
	defer s2.Close()
	backups, _ := filepath.Glob(filepath.Join(s2.backupDir, "db-*.sqlite"))
	if len(backups) != 1 {
		t.Fatalf("pre-migration backups = %d, want exactly 1", len(backups))
	}
	if _, err := os.Stat(backups[0] + ".sha256"); err != nil {
		t.Fatalf("pre-migration backup has no checksum sidecar: %v", err)
	}
	var applied int
	if err := s2.DB().QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, latest+1).Scan(&applied); err != nil {
		t.Fatal(err)
	}
	if applied != 1 {
		t.Fatalf("pending migration %d was not applied", latest+1)
	}

	// Reopening at the latest version takes no further backup.
	backupCount := func() int {
		after, _ := filepath.Glob(filepath.Join(s2.backupDir, "db-*.sqlite"))
		return len(after)
	}
	s2.Close()
	s3, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	if n := backupCount(); n != 1 {
		t.Fatalf("backups after an up-to-date reopen = %d, want 1", n)
	}
}
