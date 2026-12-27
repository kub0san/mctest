// Package store owns the SQLite database: schema migrations, verified
// backups, recovery and the durable state the daemon is authoritative for.
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// ErrNeedsRecovery means a previously initialized database is missing or
// corrupt: never silently recreate an empty one. Recover decides what happens.
var ErrNeedsRecovery = errors.New("database missing or corrupt but previously initialized: recovery required")

const markerName = "db.initialized"

// sqliteMinHeaderBytes is the SQLite file header length: anything shorter
// cannot be a database (a real one is at least one page).
const sqliteMinHeaderBytes = 100

// SQLiteDSN builds the connection string from net/url so Windows paths with
// spaces, '#' or '?' are percent-encoded instead of corrupting the URI.
func SQLiteDSN(path string) string {
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p // file:/C:/... - without the slash SQLite reads "C:" as a URI authority
	}
	u := url.URL{
		Scheme:   "file",
		Path:     p,
		RawQuery: "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_txlock=immediate",
	}
	return u.String()
}

// Store is the daemon's SQLite handle.
type Store struct {
	db              *sql.DB
	path            string
	backupDir       string
	backupRetention int

	// opMu makes Close wait for an in-flight backup: the periodic timer's
	// goroutine may still be running when shutdown closes the handle, and a
	// nil db field would panic it.
	opMu sync.Mutex
}

// Open opens (creating when truly new) the database at path and applies
// migrations. It refuses to silently recreate a DB whose marker file shows it
// existed before.
func Open(path string) (*Store, error) { return open(path, true) }

// OpenForRecovery returns a handle for a database that Open refused or that
// failed integrity_check. Nothing is opened here: Recover/Restore work on the
// closed handle and reopen the database when they succeed.
func OpenForRecovery(path string) *Store {
	return &Store{
		path:            path,
		backupDir:       filepath.Join(filepath.Dir(path), "backups"),
		backupRetention: 10,
	}
}

// OpenRebuild deliberately creates a fresh database for the mirror rebuild
// after no verified backup could be restored. It is never reached silently:
// the caller has already decided the old file is unusable, so the corrupt file
// and its WAL sidecars are removed first (the initialized marker stays, so a
// later missing DB still needs recovery).
func OpenRebuild(path string) (*Store, error) {
	for _, f := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.Remove(f); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
	}
	return open(path, false)
}

func open(path string, refuseMissing bool) (*Store, error) {
	_, statErr := os.Stat(path)
	existed := statErr == nil
	marker := filepath.Join(filepath.Dir(path), markerName)
	if existed && refuseMissing {
		// SQLite happily treats an existing 0-byte (or truncated) file as a
		// brand-new database. The initialized marker proves it is not.
		if fi, err := os.Stat(path); err == nil && fi.Size() < sqliteMinHeaderBytes {
			if _, err := os.Stat(marker); err == nil {
				return nil, fmt.Errorf("%w (db: %s is empty or truncated)", ErrNeedsRecovery, path)
			}
		}
	}
	if !existed && refuseMissing {
		if _, err := os.Stat(marker); err == nil {
			return nil, fmt.Errorf("%w (db: %s)", ErrNeedsRecovery, path)
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	// Concurrent openers (daemon + CLI, or a start race) can briefly leave a
	// fresh connection unable to write while another connection is creating
	// or recovering the WAL files; SQLite reports SQLITE_READONLY and the
	// connection stays read-only, so discard the handle and retry with a new
	// one instead of reusing the broken pool (#40).
	const attempts = 20
	delay := 5 * time.Millisecond
	var lastErr error
	for i := 0; i < attempts; i++ {
		s, err := openOnce(path, marker)
		if err == nil {
			return s, nil
		}
		lastErr = err
		if !isRetryableSQLiteError(err) {
			return nil, err
		}
		time.Sleep(delay)
		if delay < 200*time.Millisecond {
			delay *= 2
		}
	}
	return nil, lastErr
}

func openOnce(path, marker string) (*Store, error) {
	db, err := sql.Open("sqlite", SQLiteDSN(path))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // one writer; WAL readers share the file
	s := &Store{
		db:              db,
		path:            path,
		backupDir:       filepath.Join(filepath.Dir(path), "backups"),
		backupRetention: 10,
	}
	// A verified backup is taken BEFORE any pending migration runs (#43): a
	// bad migration is then recoverable from the pre-upgrade copy instead of
	// leaving the database unrecoverable by design.
	if err := s.backupBeforeMigrations(path); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	// The marker proves this database held state. Repair it whenever it is
	// missing (a DB copied/restored without it, or a marker write that failed
	// after a successful migration), not only when the file is new.
	if _, err := os.Stat(marker); err != nil {
		if err := os.WriteFile(marker, []byte("mctest db initialized\n"), 0o644); err != nil {
			db.Close()
			return nil, err
		}
	}
	return s, nil
}

// DB exposes the handle for repositories built on top of the store.
func (s *Store) DB() *sql.DB { return s.db }

// Path is the database file location.
func (s *Store) Path() string { return s.path }

// Close closes the pool. Backups and restores must not run concurrently with
// it; an in-flight backup is waited for (the periodic timer may still be
// running when the daemon shuts down). Restore requires the store to be closed
// first (see its doc).
func (s *Store) Close() error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if s.db == nil {
		return nil
	}
	err := s.db.Close()
	s.db = nil
	return err
}

// IntegrityCheck runs PRAGMA integrity_check on the live database.
func (s *Store) IntegrityCheck() error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if s.db == nil {
		return errors.New("store is closed")
	}
	var res string
	if err := s.db.QueryRow("PRAGMA integrity_check").Scan(&res); err != nil {
		return err
	}
	if !strings.EqualFold(res, "ok") {
		return fmt.Errorf("integrity_check: %s", res)
	}
	return nil
}
