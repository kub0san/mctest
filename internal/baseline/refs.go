package baseline

import (
	"database/sql"
)

// ArtifactRefs is the single authority for artifact references: a sha256 is
// kept while any row still names it. Producers insert refs inside the same
// SQLite transaction that makes their artifact durable. GC (P5.2) extends it.
type ArtifactRefs struct{ DB *sql.DB }

// Add records that refType/refID still needs sha256.
func (a *ArtifactRefs) Add(tx *sql.Tx, sha256, refType, refID string) error {
	_, err := tx.Exec(`INSERT OR IGNORE INTO artifact_refs(sha256, ref_type, ref_id) VALUES (?,?,?)`,
		sha256, refType, refID)
	return err
}
