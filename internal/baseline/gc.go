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
// if the transaction fails. Trash is settled only after the commit: referenced
// entries are recovered, unreferenced ones are deleted once their grace period,
// measured from when they were parked, has passed.
func (a *ArtifactRefs) GC(ctx context.Context) ([]string, error) {
	if a.DB == nil || a.CacheDir == "" {
		return nil, errors.New("artifact cache is not configured")
	}
	if a.beforeScan != nil {
		a.beforeScan()
	}
	// Recover or purge trash left by an earlier GC before doing new work.
	if err := a.settleTrash(ctx); err != nil {
		return nil, err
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

	now := a.now()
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
			// The grace starts when the artifact is parked, not when it was
			// cached: rename keeps the old mtime.
			if err := os.Chtimes(to, now, now); err != nil {
				return nil, err
			}
			pruned = append(pruned, sha)
		case err != nil:
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	if err := a.settleTrash(ctx); err != nil {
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

// settleTrash reconciles trash with artifact_refs. A referenced entry is moved
// back into the cache: a crash between the prune rename and its commit, or a
// reference that committed while it was parked, must never cost a referenced
// artifact. An unreferenced entry is deleted only after the grace has passed
// since it was parked. It runs in its own BEGIN IMMEDIATE transaction, so no
// reference can commit between the check and the file operation.
func (a *ArtifactRefs) settleTrash(ctx context.Context) error {
	entries, err := os.ReadDir(a.trashDir())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	tx, err := a.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	now := a.now()
	for _, e := range entries {
		sha := e.Name()
		from := filepath.Join(a.trashDir(), sha)
		var one int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM artifact_refs WHERE sha256 = ? LIMIT 1`, sha).Scan(&one)
		switch {
		case err == nil:
			to := filepath.Join(a.CacheDir, sha)
			if _, statErr := os.Stat(to); statErr == nil {
				if rmErr := os.RemoveAll(from); rmErr != nil {
					return rmErr
				}
			} else if rnErr := os.Rename(from, to); rnErr != nil {
				return rnErr
			}
		case errors.Is(err, sql.ErrNoRows):
			fi, ierr := e.Info()
			if ierr != nil {
				return ierr
			}
			if now.Sub(fi.ModTime()) < a.grace() {
				continue
			}
			if rmErr := os.RemoveAll(from); rmErr != nil {
				return rmErr
			}
		default:
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}
