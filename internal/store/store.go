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

	_ "modernc.org/sqlite"
)

// ErrNeedsRecovery means a previously initialized database is missing or
// corrupt: never silently recreate an empty one. Recover decides what happens.
var ErrNeedsRecovery = errors.New("database missing or corrupt but previously initialized: recovery required")

const markerName = "db.initialized"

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
	db             *sql.DB
	path           string
	backupDir      string
	backupRetention int
}

// Open opens (creating when truly new) the database at path and applies
// migrations. It refuses to silently recreate a DB whose marker file shows it
// existed before.
func Open(path string) (*Store, error) {
	_, statErr := os.Stat(path)
	existed := statErr == nil
	marker := filepath.Join(filepath.Dir(path), markerName)
	if !existed {
		if _, err := os.Stat(marker); err == nil {
			return nil, fmt.Errorf("%w (db: %s)", ErrNeedsRecovery, path)
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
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
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	if !existed {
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
// it; Restore requires the store to be closed first (see its doc).
func (s *Store) Close() error {
	if s.db == nil {
		return nil
	}
	err := s.db.Close()
	s.db = nil
	return err
}

// IntegrityCheck runs PRAGMA integrity_check on the live database.
func (s *Store) IntegrityCheck() error {
	var res string
	if err := s.db.QueryRow("PRAGMA integrity_check").Scan(&res); err != nil {
		return err
	}
	if !strings.EqualFold(res, "ok") {
		return fmt.Errorf("integrity_check: %s", res)
	}
	return nil
}
