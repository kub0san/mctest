package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"net/url"
	"time"
)

// BackupInfo describes one verified backup.
type BackupInfo struct {
	Filename    string
	Path        string
	SHA256      string
	Timestamp   time.Time
	IntegrityOK bool
}

// RecoveryReport records how a damaged database was recovered.
type RecoveryReport struct {
	RestoredFrom string
	UsedMirrors  bool
}

// ConfigureBackups overrides where backups go and how many are kept.
func (s *Store) ConfigureBackups(destDir string, retention int) {
	s.backupDir = destDir
	s.backupRetention = retention
}

// renameFile is os.Rename; a test replaces it to force a failure at one step.
var renameFile = os.Rename

// backupBeforeMigrations writes a verified backup when the database exists and
// a migration is pending (#43). It never runs for a brand-new database (there
// is nothing to protect) and a failure to back up aborts the upgrade rather
// than applying migrations without a recoverable copy.
func (s *Store) backupBeforeMigrations(path string) error {
	fi, err := os.Stat(path)
	if err != nil || fi.Size() == 0 {
		return nil // new or empty: nothing to back up
	}
	pending, err := s.pendingMigrations()
	if err != nil || !pending {
		return err
	}
	_, err = s.Backup(s.backupDir)
	return err
}

// pendingMigrations reports whether the embedded migrations go beyond the
// recorded schema_migrations version.
func (s *Store) pendingMigrations() (bool, error) {
	var has int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='schema_migrations'").Scan(&has); err != nil {
		return false, err
	}
	if has == 0 {
		return true, nil
	}
	var current int
	if err := s.db.QueryRow("SELECT COALESCE(MAX(version),0) FROM schema_migrations").Scan(&current); err != nil {
		return false, err
	}
	entries, err := fs.ReadDir(migrations, "migrations")
	if err != nil {
		return false, err
	}
	latest := 0
	for _, e := range entries {
		var v int
		if _, err := fmt.Sscanf(e.Name(), "%04d_", &v); err == nil && v > latest {
			latest = v
		}
	}
	return latest > current, nil
}

// Backup writes a verified point-in-time copy of the database into destDir:
// VACUUM INTO a unique .tmp name, PRAGMA integrity_check on the copy, a
// .sha256 sidecar, then an atomic rename. Old backups beyond the retention
// count are pruned. On any failure no partial file is left behind.
func (s *Store) Backup(destDir string) (BackupInfo, error) {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if s.db == nil {
		return BackupInfo{}, errors.New("store is closed")
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return BackupInfo{}, err
	}
	ts := time.Now().UTC()
	var suffix [3]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return BackupInfo{}, err
	}
	name := fmt.Sprintf("db-%s-%s.sqlite", ts.Format("20060102T150405"), hex.EncodeToString(suffix[:]))
	final := filepath.Join(destDir, name)
	tmp := final + ".tmp"

	cleanup := func() {
		os.Remove(tmp)
		os.Remove(tmp + ".sha256")
	}

	// VACUUM INTO takes an expression; the path is a literal with quotes doubled.
	// Run it on a dedicated connection instead of the pool's single
	// connection: copying the whole database can take seconds, and the
	// daemon's queries must not queue behind it (#33).
	lit := "'" + strings.ReplaceAll(filepath.ToSlash(tmp), "'", "''") + "'"
	bdb, err := sql.Open("sqlite", SQLiteDSN(s.path))
	if err != nil {
		cleanup()
		return BackupInfo{}, err
	}
	bdb.SetMaxOpenConns(1)
	if _, err := bdb.Exec("VACUUM INTO " + lit); err != nil {
		bdb.Close()
		cleanup()
		return BackupInfo{}, fmt.Errorf("vacuum into backup: %w", err)
	}
	bdb.Close()

	if err := verifySQLiteFile(tmp); err != nil {
		cleanup()
		return BackupInfo{}, err
	}

	sum, err := fileSHA256(tmp)
	if err != nil {
		cleanup()
		return BackupInfo{}, err
	}
	if err := os.WriteFile(tmp+".sha256", []byte(sum+"\n"), 0o644); err != nil {
		cleanup()
		return BackupInfo{}, err
	}
	if err := renameFile(tmp, final); err != nil {
		cleanup()
		return BackupInfo{}, err
	}
	if err := renameFile(tmp+".sha256", final+".sha256"); err != nil {
		// The database copy is already final: without its sidecar it is an
		// unverified orphan no retention pass can ever match, so drop it.
		os.Remove(final)
		cleanup()
		return BackupInfo{}, err
	}

	if err := s.pruneBackups(destDir); err != nil {
		return BackupInfo{}, err
	}
	return BackupInfo{Filename: name, Path: final, SHA256: sum, Timestamp: ts, IntegrityOK: true}, nil
}

// StartBackupTimer runs a real periodic backup until ctx is cancelled.
// The hook receives every successful backup (tests and diagnostics).
func (s *Store) StartBackupTimer(ctx context.Context, interval time.Duration, hook func(BackupInfo)) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if info, err := s.RunBackupTimerOnce(); err == nil && hook != nil {
					hook(info)
				}
			}
		}
	}()
}

// RunBackupTimerOnce performs exactly the backup the periodic timer performs
// (same destination and retention). The recovery test uses it so the backup it
// restores really comes from the timer code path.
func (s *Store) RunBackupTimerOnce() (BackupInfo, error) { return s.Backup(s.backupDir) }

// Restore replaces the database file with a verified backup. Quiesce contract:
// the store MUST be closed first (it refuses otherwise), and the caller reopens
// afterwards. Stale -wal/-shm sidecars are removed so SQLite cannot replay
// them over the restored file.
//
// The replacement is staged and verified next to the live file first, and the
// old file is only moved aside (never deleted) until the swap succeeded, so a
// failed restore leaves the previous database in place.
func (s *Store) Restore(backupPath string) error {
	if s.db != nil {
		return errors.New("store must be closed before restore")
	}
	if err := verifyBackupSidecar(backupPath); err != nil {
		return fmt.Errorf("backup not usable: %w", err)
	}
	if err := verifySQLiteFile(backupPath); err != nil {
		return fmt.Errorf("backup not usable: %w", err)
	}
	tmp := s.path + ".restore.tmp"
	if err := copyFileSynced(backupPath, tmp); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := verifySQLiteFile(tmp); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("restored copy not usable: %w", err)
	}

	old := s.path + ".restore.old"
	if err := os.Remove(old); err != nil && !os.IsNotExist(err) { // leftover from an interrupted restore
		os.Remove(tmp)
		return err
	}
	hadOld := false
	if _, err := os.Stat(s.path); err == nil {
		if err := os.Rename(s.path, old); err != nil {
			os.Remove(tmp)
			return err
		}
		hadOld = true
	}
	if err := os.Rename(tmp, s.path); err != nil {
		if hadOld {
			os.Rename(old, s.path) // put the old database back
		}
		os.Remove(tmp)
		return err
	}
	if hadOld {
		os.Remove(old)
	}
	for _, f := range []string{s.path + "-wal", s.path + "-shm"} {
		if err := os.Remove(f); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// Recover restores the newest verified backup when the database is missing or
// corrupt. Mirror salvage is layered on top by the daemon's recovery.
func (s *Store) Recover() (RecoveryReport, error) {
	if s.db != nil {
		s.db.Close()
		s.db = nil
	}
	// Filenames carry a second-resolution timestamp and a random suffix, so
	// modification time is the only honest creation order.
	paths, _ := filepath.Glob(filepath.Join(s.backupDir, "db-*.sqlite"))
	type entry struct {
		path string
		mod  time.Time
	}
	entries := make([]entry, 0, len(paths))
	for _, p := range paths {
		st, err := os.Stat(p)
		if err != nil {
			continue
		}
		entries = append(entries, entry{p, st.ModTime()})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].mod.Before(entries[j].mod) }) // oldest first
	for i := len(entries) - 1; i >= 0; i-- {
		if err := verifyBackupSidecar(entries[i].path); err != nil {
			// A mismatched sidecar means the file is not the backup that was
			// hashed: fail loudly instead of quietly falling back.
			return RecoveryReport{}, fmt.Errorf("backup %s failed sidecar verification: %w", entries[i].path, err)
		}
		if verifySQLiteFile(entries[i].path) != nil {
			continue // an invalid backup never gets restored
		}
		if err := s.Restore(entries[i].path); err != nil {
			continue
		}
		reopened, err := Open(s.path)
		if err != nil {
			return RecoveryReport{}, err
		}
		s.db = reopened.db
		return RecoveryReport{RestoredFrom: entries[i].path}, nil
	}
	return RecoveryReport{}, errors.New("no verified backup available for recovery")
}

func (s *Store) pruneBackups(destDir string) error {
	backups, _ := filepath.Glob(filepath.Join(destDir, "db-*.sqlite"))
	type entry struct {
		path string
		mod  time.Time
	}
	entries := make([]entry, 0, len(backups))
	for _, b := range backups {
		st, err := os.Stat(b)
		if err != nil {
			continue
		}
		entries = append(entries, entry{b, st.ModTime()})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].mod.After(entries[j].mod) }) // newest first
	var errs []error
	for i := s.backupRetention; i < len(entries); i++ {
		for _, path := range []string{entries[i].path, entries[i].path + ".sha256"} {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("prune %s: %w", path, err))
			}
		}
	}
	return errors.Join(errs...)
}

// verifyBackupSidecar compares a backup with its .sha256 sidecar when one
// exists. Backups written before the sidecar existed (or copied without it)
// have none, so a missing sidecar is tolerated; a present one that does not
// match means the file is not the backup that was hashed.
func verifyBackupSidecar(path string) error {
	raw, err := os.ReadFile(path + ".sha256")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	want := strings.TrimSpace(string(raw))
	got, err := fileSHA256(path)
	if err != nil {
		return err
	}
	if !strings.EqualFold(want, got) {
		return fmt.Errorf("backup %s does not match its .sha256 sidecar: want %s, got %s", path, want, got)
	}
	return nil
}

func verifySQLiteFile(path string) error {
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p // file:/C:/... - without the slash SQLite reads "C:" as a URI authority
	}
	u := url.URL{
		Scheme:   "file",
		Path:     p,
		RawQuery: "mode=ro",
	}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return err
	}
	defer db.Close()
	var res string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&res); err != nil {
		return fmt.Errorf("integrity check %s: %w", path, err)
	}
	if !strings.EqualFold(res, "ok") {
		return fmt.Errorf("integrity check %s: %s", path, res)
	}
	return nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// copyFileSynced copies src to dst and fsyncs it: the caller can rely on dst
// being complete on disk before it swaps it into place.
func copyFileSynced(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
