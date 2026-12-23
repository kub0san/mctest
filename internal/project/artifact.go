package project

import (
	"context"
	"time"
)

// BuildArtifact is one successful build of a registered project: the jar the
// daemon produced, its sha256 provenance and the bounded, redacted log.
type BuildArtifact struct {
	ID        string    `json:"id"`
	ProjectID string    `json:"project_id"`
	SHA256    string    `json:"sha256"`
	Path      string    `json:"path"`
	Size      int64     `json:"size"`
	Log       string    `json:"log,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// recordArtifact persists the build so Deploy can accept its sha later, then
// prunes the project's history to the configured retention.
func (p *Projects) recordArtifact(ctx context.Context, a BuildArtifact) error {
	if p.DB == nil {
		return nil
	}
	logText := a.Log
	if len(logText) > maxBuildLogBytes {
		logText = logText[len(logText)-maxBuildLogBytes:]
	}
	tx, err := p.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO project_builds(id, project_id, sha256, jar_path, size, log, created_at)
		VALUES (?,?,?,?,?,?,?)`, a.ID, a.ProjectID, a.SHA256, a.Path, a.Size, logText, a.CreatedAt.UTC().Format("2006-01-02T15:04:05.000Z07:00")); err != nil {
		return err
	}
	if p.MaxBuildsPerProject > 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM project_builds
			WHERE project_id = ? AND rowid NOT IN (
				SELECT rowid FROM project_builds WHERE project_id = ?
				ORDER BY created_at DESC, rowid DESC LIMIT ?)`,
			a.ProjectID, a.ProjectID, p.MaxBuildsPerProject); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// artifactRecorded reports whether sha256 names a build this daemon produced.
func (p *Projects) artifactRecorded(ctx context.Context, sha string) (bool, error) {
	if p.DB == nil {
		return false, nil
	}
	var n int
	if err := p.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM project_builds WHERE sha256 = ?`, sha).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}
