package baseline

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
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
// after). Any failure before the swap leaves the target byte-identical and is
// safe to retry; a failure after it that could not roll back is RESTORE_PARTIAL
// (the target was replaced and needs a different recovery), while a rolled-back
// post-swap failure is RESTORE_FAILED with the sha list.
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
	// The refs are a claim for the duration of the restore only: released on
	// every outcome (a failed restore must not pin its artifacts forever).
	claimed := false
	defer func() {
		if claimed {
			_, _ = b.DB.Exec(`DELETE FROM artifact_refs WHERE ref_type = 'restore' AND ref_id = ?`, restoreID)
		}
	}()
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
		if err := refs.Add(tx, sha, "restore", restoreID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	claimed = true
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
	// The copy takes a while: a start that flipped the state meanwhile must
	// abort the restore before anything is swapped.
	cur, err := b.loadInstance(ctx, instanceID)
	if err != nil {
		return err
	}
	if cur.State != instance.STOPPED {
		return auth.Coded("INVALID_STATE", "instance %s became %s during restore", instanceID, cur.State)
	}
	// The verified staging is still the source's tree: re-key it to the
	// target before the swap so a failure here leaves the target untouched.
	if err := b.applyTargetIdentity(ctx, target, staging, instanceID); err != nil {
		return err
	}

	// Swap: the old target aside, the verified staging in, the old target
	// deleted only after the swap is committed. moveDir falls back to a
	// copy when the baseline volume differs from the instance volume (#60).
	aside := target + ".restore-old-" + restoreID
	hadTarget := false
	if _, err := os.Stat(target); err == nil {
		if err := moveDir(target, aside); err != nil {
			return err
		}
		hadTarget = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := moveDir(staging, target); err != nil {
		if hadTarget {
			_ = moveDir(aside, target)
		}
		return err
	}
	swapped = true
	undo := func() error {
		failed := target + ".restore-failed-" + restoreID
		if err := moveDir(target, failed); err != nil {
			return err
		}
		if hadTarget {
			if err := moveDir(aside, target); err != nil {
				return err
			}
		}
		return fsutil.SafeDeleteTree(filepath.Dir(target), failed)
	}
	if afterRestoreSwap != nil {
		if err := afterRestoreSwap(); err != nil {
			if undoErr := undo(); undoErr != nil {
				return auth.Coded("RESTORE_PARTIAL", "restore of %s swapped the target in but the rollback failed: %v (after %v); the target may hold the restored tree", baselineID, undoErr, err)
			}
			return auth.Coded("RESTORE_FAILED", "restore of %s did not commit: %v (artifacts %s)",
				baselineID, err, strings.Join(shas, ", "))
		}
	}
	// The final commit point: the baseline row must still be READY.
	var state string
	if err := b.DB.QueryRowContext(ctx, `SELECT state FROM baselines WHERE id = ?`, baselineID).Scan(&state); err != nil || state != BaselineReady {
		if undoErr := undo(); undoErr != nil {
			return auth.Coded("RESTORE_PARTIAL", "restore of %s swapped the target in but the rollback failed: %v (baseline check: %v); the target may hold the restored tree", baselineID, undoErr, err)
		}
		return auth.Coded("RESTORE_FAILED", "baseline %s changed during restore (artifacts %s)",
			baselineID, strings.Join(shas, ", "))
	}
	if hadTarget {
		// Best effort: the swap is committed and the target is correct; a
		// leftover aside dir is removed by RecoverRestores at startup.
		_ = fsutil.SafeDeleteTree(filepath.Dir(target), aside)
	}
	// Regenerate the target's bridge secrets: a restore must never hand the
	// restored instance another instance's devmcp token or craftwire name.
	if err := b.regenerateBridgeSecrets(ctx, target, instanceID); err != nil {
		return auth.Coded("RESTORE_PARTIAL", "restore of %s replaced the target but its bridge secrets were not regenerated: %v; rerun the restore or rewrite config/mctest.yml", baselineID, err)
	}
	return nil
}

// applyTargetIdentity re-keys the staged baseline tree to the target instance.
// A baseline captured from another instance carries that instance's game port
// and player identity files; restoring it must not make the target listen on
// the source's port or inherit its admins. server-port comes from the target's
// slot, rcon/query stay off (the daemon has no target port for them, and the
// source's endpoints/password are not the target's), and ops.json/whitelist.json
// are the target's own (removed when the target has none).
func (b *Baselines) applyTargetIdentity(ctx context.Context, target, staging, instanceID string) error {
	var game int
	err := b.DB.QueryRowContext(ctx, `SELECT game FROM ports WHERE instance_id = ?`, instanceID).Scan(&game)
	if errors.Is(err, sql.ErrNoRows) {
		return auth.Coded("INVALID_STATE", "instance %s has no port reservation", instanceID)
	}
	if err != nil {
		return err
	}
	props := filepath.Join(staging, "server.properties")
	if _, err := os.Stat(props); err == nil {
		if err := instance.SetServerProperty(props, "server-port", strconv.Itoa(game)); err != nil {
			return err
		}
		for _, key := range []string{"enable-rcon", "enable-query"} {
			if err := instance.SetServerProperty(props, key, "false"); err != nil {
				return err
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, name := range []string{"ops.json", "whitelist.json"} {
		if err := keepTargetFile(target, staging, name); err != nil {
			return err
		}
	}
	return nil
}

// keepTargetFile replaces staging's copy of name with the target's own file, or
// removes it when the target has none: identity belongs to the target.
func keepTargetFile(target, staging, name string) error {
	data, err := os.ReadFile(filepath.Join(target, name))
	dst := filepath.Join(staging, name)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0o644)
}

// regenerateBridgeSecrets rewrites config/mctest.yml with the target
// instance's own slot and a fresh devmcp token, so a restored instance never
// reuses another instance's bridge secrets.
func (b *Baselines) regenerateBridgeSecrets(ctx context.Context, target, instanceID string) error {
	slot := instance.Slot{}
	if err := b.DB.QueryRowContext(ctx, `SELECT slot, devmcp FROM ports WHERE instance_id = ?`,
		instanceID).Scan(&slot.Index, &slot.DevMCP); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	secrets, err := instance.BridgeSecrets(instanceID, slot)
	if err != nil {
		return err
	}
	path := filepath.Join(target, "config", "mctest.yml")
	// An external capture of an old server may have no config/ at all
	// (mctest.yml is mctest-only): create it instead of failing the restore.
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, secrets, 0o600)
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

// RecoverRestores repairs what a killed restore left behind. Run at startup
// before serving, BEFORE DiscardStaging: per instance, a leftover aside dir is
// moved back when the target is missing (the kill hit between the swap's two
// renames) and deleted when the target is present (the swap completed);
// restore-failed dirs are discarded. Staging is left to DiscardStaging, which
// startup runs after this.
func (b *Baselines) RecoverRestores() error {
	rows, err := b.DB.Query(`SELECT id, COALESCE(dir, '') FROM instances`)
	if err != nil {
		return err
	}
	type inst struct{ id, dir string }
	var insts []inst
	for rows.Next() {
		var in inst
		if err := rows.Scan(&in.id, &in.dir); err != nil {
			rows.Close()
			return err
		}
		insts = append(insts, in)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, in := range insts {
		root := in.dir
		if root == "" {
			if b.DataRoot == "" {
				continue
			}
			root = filepath.Join(b.DataRoot, "instances", in.id)
		}
		if err := b.recoverInstanceRestores(root); err != nil {
			return err
		}
	}
	return nil
}

func (b *Baselines) recoverInstanceRestores(root string) error {
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	target := filepath.Join(root, "server")
	base := filepath.Base(target)
	var asides, failed []string
	for _, e := range entries {
		switch {
		case strings.HasPrefix(e.Name(), base+".restore-old-"):
			asides = append(asides, filepath.Join(root, e.Name()))
		case strings.HasPrefix(e.Name(), base+".restore-failed-"):
			failed = append(failed, filepath.Join(root, e.Name()))
		}
	}
	sort.Strings(asides)
	for _, aside := range asides {
		if _, err := os.Stat(target); errors.Is(err, os.ErrNotExist) {
			if err := os.Rename(aside, target); err != nil {
				return err
			}
			continue
		}
		if err := fsutil.SafeDeleteTree(root, aside); err != nil {
			return err
		}
	}
	for _, dir := range failed {
		if err := fsutil.SafeDeleteTree(root, dir); err != nil {
			return err
		}
	}
	return nil
}
