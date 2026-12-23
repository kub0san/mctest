package store

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"sort"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// migrate applies every embedded migration above the recorded schema version,
// each inside its own transaction. Every applied migration's sha256 is recorded
// and re-checked on open: an edited migration that already ran is refused
// instead of being silently ignored.
func (s *Store) migrate() error {
	if _, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		applied_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
		checksum TEXT
	)`); err != nil {
		return err
	}
	if err := s.ensureChecksumColumn(); err != nil {
		return err
	}
	var current int
	if err := s.db.QueryRow("SELECT COALESCE(MAX(version),0) FROM schema_migrations").Scan(&current); err != nil {
		return err
	}

	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)

	seenVersion := map[int]string{}
	for _, name := range names {
		var version int
		if _, err := fmt.Sscanf(name, "%04d_", &version); err != nil {
			return fmt.Errorf("migration %q: bad name: %w", name, err)
		}
		if prev, dup := seenVersion[version]; dup {
			return fmt.Errorf("duplicate migration version %d: %q and %q", version, prev, name)
		}
		seenVersion[version] = name
	}

	for _, name := range names {
		var version int
		if _, err := fmt.Sscanf(name, "%04d_", &version); err != nil {
			return fmt.Errorf("migration %q: bad name: %w", name, err)
		}
		body, err := migrationsFS.ReadFile("migrations/" + name)
		if err != nil {
			return err
		}
		sum := migrationChecksum(body)
		if version <= current {
			var recorded string
			if err := s.db.QueryRow("SELECT COALESCE(checksum,'') FROM schema_migrations WHERE version = ?", version).Scan(&recorded); err != nil {
				return err
			}
			if recorded == "" {
				// Applied before checksums were recorded: adopt the current
				// file as the baseline so later edits are caught.
				if _, err := s.db.Exec("UPDATE schema_migrations SET checksum = ? WHERE version = ?", sum, version); err != nil {
					return err
				}
				continue
			}
			if recorded != sum {
				return fmt.Errorf("migration %s changed after it was applied (recorded checksum %s, file checksum %s): never edit an applied migration, add a new one", name, recorded, sum)
			}
			continue
		}
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(string(body)); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %s: %w", name, err)
		}
		if _, err := tx.Exec("INSERT INTO schema_migrations(version, checksum) VALUES (?, ?)", version, sum); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// ensureChecksumColumn upgrades schema_migrations tables created before the
// checksum column existed. No migration file is touched: this is metadata.
func (s *Store) ensureChecksumColumn() error {
	var has int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('schema_migrations') WHERE name = 'checksum'").Scan(&has); err != nil {
		return err
	}
	if has > 0 {
		return nil
	}
	_, err := s.db.Exec("ALTER TABLE schema_migrations ADD COLUMN checksum TEXT")
	return err
}

func migrationChecksum(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}
