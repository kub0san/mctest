package store

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"sort"

	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

//go:embed migrations/*.sql
var embeddedMigrations embed.FS

// migrations is the migration source in production. Tests replace it to
// exercise pending-upgrade paths without editing the embedded files.
var migrations fs.FS = embeddedMigrations

// migrate applies every embedded migration above the recorded schema version,
// each inside its own transaction. Every applied migration's sha256 is recorded
// and re-checked on open: an edited migration that already ran is refused
// instead of being silently ignored.
func (s *Store) migrate() error {
	if err := s.bootstrapSchemaMigrations(); err != nil {
		return err
	}
	var current int
	if err := s.db.QueryRow("SELECT COALESCE(MAX(version),0) FROM schema_migrations").Scan(&current); err != nil {
		return err
	}

	entries, err := fs.ReadDir(migrations, "migrations")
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
		body, err := fs.ReadFile(migrations, "migrations/"+name)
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
		// Two processes opening the same database at once (daemon + mctest
		// migrate, or two daemons in a start race) must not both run the
		// same migration: each migration runs in a BEGIN IMMEDIATE tx and
		// re-checks the recorded version inside it, so the loser sees the
		// version already applied and skips instead of dying on a duplicate
		// table/column (#40). BEGIN IMMEDIATE makes the second opener wait
		// on busy_timeout instead of racing past the check.
		if err := s.applyMigration(version, sum, string(body)); err != nil {
			return fmt.Errorf("migration %s: %w", name, err)
		}
	}
	return nil
}

// applyMigration applies one migration atomically and idempotently. The
// version is re-read inside the write transaction; if another connection
// already recorded it (with the same checksum) this is a no-op.
func (s *Store) applyMigration(version int, sum, body string) error {
	conn, err := s.db.Conn(context.Background())
	if err != nil {
		return err
	}
	defer conn.Close()
	ctx := context.Background()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	rollback := func() { _, _ = conn.ExecContext(ctx, "ROLLBACK") }
	var applied int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations WHERE version = ?", version).Scan(&applied); err != nil {
		rollback()
		return err
	}
	if applied > 0 {
		var recorded string
		if err := conn.QueryRowContext(ctx, "SELECT COALESCE(checksum,'') FROM schema_migrations WHERE version = ?", version).Scan(&recorded); err != nil {
			rollback()
			return err
		}
		rollback()
		if recorded != "" && recorded != sum {
			return fmt.Errorf("migration version %d changed after it was applied (recorded checksum %s, file checksum %s): never edit an applied migration, add a new one", version, recorded, sum)
		}
		return nil
	}
	if _, err := conn.ExecContext(ctx, body); err != nil {
		rollback()
		return err
	}
	if _, err := conn.ExecContext(ctx, "INSERT INTO schema_migrations(version, checksum) VALUES (?, ?)", version, sum); err != nil {
		rollback()
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		rollback()
		return err
	}
	return nil
}

// bootstrapSchemaMigrations creates schema_migrations and adds the checksum
// column inside one BEGIN IMMEDIATE transaction (#40). Running the bootstrap
// DDL outside a write transaction let concurrent openers race the schema
// itself.
func (s *Store) bootstrapSchemaMigrations() error {
	conn, err := s.db.Conn(context.Background())
	if err != nil {
		return err
	}
	defer conn.Close()
	ctx := context.Background()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	rollback := func() { _, _ = conn.ExecContext(ctx, "ROLLBACK") }
	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		applied_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
		checksum TEXT
	)`); err != nil {
		rollback()
		return err
	}
	var has int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('schema_migrations') WHERE name = 'checksum'").Scan(&has); err != nil {
		rollback()
		return err
	}
	if has == 0 {
		if _, err := conn.ExecContext(ctx, "ALTER TABLE schema_migrations ADD COLUMN checksum TEXT"); err != nil {
			rollback()
			return err
		}
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		rollback()
		return err
	}
	return nil
}

// isRetryableSQLiteError reports transient SQLite concurrency failures
// (SQLITE_BUSY / SQLITE_READONLY) that resolve when the competing opener
// finishes creating or recovering the WAL files.
func isRetryableSQLiteError(err error) bool {
	var se *sqlite.Error
	if !errors.As(err, &se) {
		return false
	}
	code := se.Code() & 0xff
	return code == sqlite3.SQLITE_BUSY || code == sqlite3.SQLITE_READONLY
}

func migrationChecksum(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}
