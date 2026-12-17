package baseline

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
)

// trashDir is where GC parks pruned artifacts before deleting them.
func (a *ArtifactRefs) trashDir() string { return filepath.Join(a.CacheDir, "trash") }

// GC prunes unreferenced artifacts from the cache and returns their sha256s.
// It runs as one BEGIN IMMEDIATE transaction: no reference transaction can
// commit while the scan and the renames happen, so a restore/deploy either
// commits first (its ref is seen and the artifact survives) or waits (the
// artifact is parked in trash and its verify fails cleanly). Renames are undone
// if the transaction fails; trash is deleted only after the commit and only
// once its grace period has passed.
func (a *ArtifactRefs) GC(ctx context.Context) ([]string, error) {
	if a.DB == nil || a.CacheDir == "" {
		return nil, errors.New("artifact cache is not configured")
	}
	if a.beforeScan != nil {
		a.beforeScan()
	}

	tx, err := a.DB.BeginTx(ctx, nil) // the DSN's _txlock=immediate: BEGIN IMMEDIATE
	if err != nil {
		return nil, err
	}
	committed := false
	type rename struct{ from, to string }
	var renames []rename
	undo := func() {
		for i := len(renames) - 1; i >= 0; i-- {
			_ = os.Rename(renames[i].to, renames[i].from)
		}
	}
	defer func() {
		if !committed {
			_ = tx.Rollback()
			undo()
		}
	}()

	names, err := a.scan()
	if err != nil {
		return nil, err
	}
	if a.afterScanBeforeRename != nil {
		a.afterScanBeforeRename()
	}

	var pruned []string
	for _, sha := range names {
		var one int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM artifact_refs WHERE sha256 = ? LIMIT 1`, sha).Scan(&one)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if err := os.MkdirAll(a.trashDir(), 0o755); err != nil {
				return nil, err
			}
			from := filepath.Join(a.CacheDir, sha)
			to := filepath.Join(a.trashDir(), sha)
			if err := os.Rename(from, to); err != nil {
				if os.IsNotExist(err) {
					continue // a concurrent GC already moved it
				}
				return nil, err
			}
			renames = append(renames, rename{from: from, to: to})
			pruned = append(pruned, sha)
		case err != nil:
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	if err := a.purgeTrash(); err != nil {
		return pruned, err
	}
	return pruned, nil
}

// scan lists the cache's artifacts: regular entries directly under CacheDir
// (the trash directory is skipped because it is a directory).
func (a *ArtifactRefs) scan() ([]string, error) {
	entries, err := os.ReadDir(a.CacheDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() || e.Type()&os.ModeSymlink != 0 {
			continue
		}
		names = append(names, e.Name())
	}
	return names, nil
}

// purgeTrash deletes trash entries whose grace period has passed.
func (a *ArtifactRefs) purgeTrash() error {
	entries, err := os.ReadDir(a.trashDir())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	now := a.now()
	var firstErr error
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if now.Sub(fi.ModTime()) < a.grace() {
			continue
		}
		if err := os.RemoveAll(filepath.Join(a.trashDir(), e.Name())); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
