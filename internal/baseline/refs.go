package baseline

import (
	"database/sql"
	"time"
)

// DefaultTrashGrace is how long a pruned artifact waits in trash before GC
// deletes it: long enough that an in-flight reference transaction is never
// surprised by a vanished file.
const DefaultTrashGrace = 10 * time.Minute

// ArtifactRefs is the single authority for artifact references: a sha256 is
// kept while any row still names it. Producers insert refs inside the same
// SQLite transaction that makes their artifact durable. There is no mutable
// refcount column and no filesystem scan as a second authority: GC prunes only
// what no row references.
type ArtifactRefs struct {
	DB *sql.DB
	// CacheDir is the content-addressed artifact cache: one regular file per
	// artifact, named by its sha256. GC prunes it; empty disables GC.
	CacheDir string
	// TrashGrace is how long a pruned artifact stays in <CacheDir>\trash
	// before deletion. Zero means DefaultTrashGrace.
	TrashGrace time.Duration
	// Now is the clock used for the trash grace; nil means time.Now.
	Now func() time.Time

	// Test hooks; production never sets them. beforeScan runs before GC's
	// write transaction starts, so it may commit a reference itself;
	// afterScanBeforeRename runs inside the transaction and must not touch
	// the database.
	beforeScan            func()
	afterScanBeforeRename func()
}

// Add records that refType/refID still needs sha256.
func (a *ArtifactRefs) Add(tx *sql.Tx, sha256, refType, refID string) error {
	_, err := tx.Exec(`INSERT OR IGNORE INTO artifact_refs(sha256, ref_type, ref_id) VALUES (?,?,?)`,
		sha256, refType, refID)
	return err
}

// Remove releases the references a refType/refID names. Each pair names at most
// one artifact, so once its rows are gone GC may prune the artifact.
func (a *ArtifactRefs) Remove(tx *sql.Tx, refType, refID string) error {
	_, err := tx.Exec(`DELETE FROM artifact_refs WHERE ref_type = ? AND ref_id = ?`, refType, refID)
	return err
}

func (a *ArtifactRefs) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *ArtifactRefs) grace() time.Duration {
	if a.TrashGrace > 0 {
		return a.TrashGrace
	}
	return DefaultTrashGrace
}
