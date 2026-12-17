package baseline

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"mctest/internal/daemon/auth"
	"mctest/internal/fsutil"
	"mctest/internal/instance"
)

// Test hooks; production never sets them.
var (
	// beforeRestoreRefCommit runs before the restore's reference transaction
	// starts: a test can run GC here to force the "GC wins" order.
	beforeRestoreRefCommit func()
	// afterRestoreRefCommit runs once the refs are durable: a test can run GC
	// here to prove it now skips the claimed artifacts.
	afterRestoreRefCommit func()
	// afterRestoreStaging runs before the swap and may fail, simulating a
	// kill between staging and swap.
	afterRestoreStaging func(staging string) error
	// afterRestoreSwap runs after the target was swapped and may fail,
	// exercising the aside-dir rollback.
	afterRestoreSwap func() error
	// restoreCopyHook runs before each staged copy (disk-full injection).
	restoreCopyHook func(src, dst string) error
)

// RestoreTo replaces instanceID's server tree with baselineID's snapshot. It
// stages and verifies the complete target first, claims the artifacts in a
// reference transaction, then swaps atomically (old aside, new in, old deleted
// after). Any failure before the swap leaves the target byte-identical; a
// failure after it puts the prior target back from the aside directory and is
// reported as RESTORE_FAILED with the sha list.
func (b *Baselines) RestoreTo(ctx context.Context, baselineID, instanceID string) error {
	bl, err := b.Get(ctx, baselineID)
	if err != nil {
		return err
	}
	if bl.State != BaselineReady {
		return auth.Coded("INVALID_STATE", "baseline %s is %s, restore requires READY", baselineID, bl.State)
	}
	inst, err := b.loadInstance(ctx, instanceID)
	if err != nil {
		return err
	}
	if inst.State != instance.STOPPED {
		return auth.Coded("INVALID_STATE", "instance %s is %s, restore requires STOPPED", instanceID, inst.State)
	}
	target := inst.WorkingDir(b.DataRoot)
	shas := manifestSHAs(bl.Manifest)

	restoreID, err := newID()
	if err != nil {
		return err
	}
	staging := filepath.Join(b.Root, ".staging", "restore-"+restoreID)
	if err := os.MkdirAll(staging, 0o755); err != nil {
		return err
	}
	swapped := false
	defer func() {
		if !swapped {
			_ = fsutil.SafeDeleteTree(b.Root, staging)
		}
	}()

	// Claim the artifacts BEFORE staging them. GC either ran first (an artifact
	// is gone and staging fails RESTORE_FAILED) or sees these refs and skips
	// them - never a half-restored instance.
	if beforeRestoreRefCommit != nil {
		beforeRestoreRefCommit()
	}
	refs := &ArtifactRefs{DB: b.DB}
	tx, err := b.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// The baseline stays READY in the same transaction that records the refs.
	res, err := tx.ExecContext(ctx, `UPDATE baselines SET state = ? WHERE id = ? AND state = ?`,
		BaselineReady, baselineID, BaselineReady)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return auth.Coded("RESTORE_FAILED", "baseline %s is no longer READY", baselineID)
	}
	for _, sha := range shas {
		if err := refs.Add(tx, sha, "restore", instanceID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if afterRestoreRefCommit != nil {
		afterRestoreRefCommit()
	}

	// Stage the complete target and verify every sha256 against the manifest.
	var bad []string
	for _, f := range bl.Manifest.Files {
		src := filepath.Join(bl.Dir, filepath.FromSlash(f.Path))
		if _, err := os.Stat(src); err != nil {
			bad = append(bad, f.SHA256)
			continue
		}
		rec, err := stageFile(src, filepath.Join(staging, filepath.FromSlash(f.Path)))
		if err != nil {
			return err
		}
		if rec.SHA256 != f.SHA256 {
			bad = append(bad, f.SHA256)
		}
	}
	for _, j := range bl.Manifest.Jars {
		src := ""
		if b.CacheDir != "" {
			src = filepath.Join(b.CacheDir, j.SHA256)
		}
		if src == "" {
			bad = append(bad, j.SHA256)
			continue
		}
		if _, err := os.Stat(src); err != nil {
			bad = append(bad, j.SHA256)
			continue
		}
		rec, err := stageFile(src, filepath.Join(staging, filepath.FromSlash(j.Path)))
		if err != nil {
			return err
		}
		if rec.SHA256 != j.SHA256 {
			bad = append(bad, j.SHA256)
		}
	}
	if len(bad) > 0 {
		return auth.Coded("RESTORE_FAILED", "missing or corrupt artifacts: %s", strings.Join(uniqueSorted(bad), ", "))
	}
	if afterRestoreStaging != nil {
		if err := afterRestoreStaging(staging); err != nil {
			return err
		}
	}

	// Swap: the old target aside, the verified staging in, the old target
	// deleted only after the swap is committed.
	aside := target + ".restore-old-" + restoreID
	hadTarget := false
	if _, err := os.Stat(target); err == nil {
		if err := os.Rename(target, aside); err != nil {
			return err
		}
		hadTarget = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(staging, target); err != nil {
		if hadTarget {
			_ = os.Rename(aside, target)
		}
		return err
	}
	swapped = true
	undo := func() error {
		failed := target + ".restore-failed-" + restoreID
		if err := os.Rename(target, failed); err != nil {
			return err
		}
		if hadTarget {
			if err := os.Rename(aside, target); err != nil {
				return err
			}
		}
		return fsutil.SafeDeleteTree(filepath.Dir(target), failed)
	}
	if afterRestoreSwap != nil {
		if err := afterRestoreSwap(); err != nil {
			if undoErr := undo(); undoErr != nil {
				return fmt.Errorf("restore rollback failed (%v) after %v", undoErr, err)
			}
			return auth.Coded("RESTORE_FAILED", "restore of %s did not commit: %v (artifacts %s)",
				baselineID, err, strings.Join(shas, ", "))
		}
	}
	// The final commit point: the baseline row must still be READY.
	var state string
	if err := b.DB.QueryRowContext(ctx, `SELECT state FROM baselines WHERE id = ?`, baselineID).Scan(&state); err != nil || state != BaselineReady {
		if undoErr := undo(); undoErr != nil {
			return fmt.Errorf("restore rollback failed (%v) after baseline check: %v", undoErr, err)
		}
		return auth.Coded("RESTORE_FAILED", "baseline %s changed during restore (artifacts %s)",
			baselineID, strings.Join(shas, ", "))
	}
	if hadTarget {
		if err := fsutil.SafeDeleteTree(filepath.Dir(target), aside); err != nil {
			return err
		}
	}
	return nil
}

// stageFile copies src to dst, letting a test inject a staging failure.
func stageFile(src, dst string) (FileRecord, error) {
	if restoreCopyHook != nil {
		if err := restoreCopyHook(src, dst); err != nil {
			return FileRecord{}, err
		}
	}
	return copyAndVerify(src, dst)
}

// manifestSHAs is every artifact a baseline needs, sorted and unique.
func manifestSHAs(m Manifest) []string {
	seen := map[string]bool{}
	var out []string
	add := func(sha string) {
		if sha == "" || seen[sha] {
			return
		}
		seen[sha] = true
		out = append(out, sha)
	}
	for _, f := range m.Files {
		add(f.SHA256)
	}
	for _, j := range m.Jars {
		add(j.SHA256)
	}
	sort.Strings(out)
	return out
}

func uniqueSorted(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}
