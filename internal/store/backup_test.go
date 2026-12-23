package store

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
