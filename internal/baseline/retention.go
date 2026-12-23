package baseline

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"time"

	"mctest/internal/daemon/auth"
	"mctest/internal/fsutil"
	"mctest/internal/instance"
)

// Retention enforces the hard baseline caps (§14, R13): a count cap and a disk
// budget, evicting the oldest baseline first. A baseline of a running or of a
// persistent instance is never pruned: those are not disposable data.
type Retention struct {
	Baselines *Baselines
	// MaxCount is retention_max_baselines. Zero or negative disables the
	// count cap.
	MaxCount int
	// DiskBudgetBytes is disk_budget_gb in bytes. Zero or negative disables
	// the budget.
	DiskBudgetBytes int64
	// Now is the clock used by age-based purge; nil means time.Now.
	Now func() time.Time
}

// PurgeOptions selects what a manual purge deletes. KeepIDs always wins.
type PurgeOptions struct {
	// OlderThan purges baselines created before now-OlderThan.
	OlderThan time.Duration
	// KeepIDs are never purged.
	KeepIDs []string
	// All purges every baseline (except KeepIDs), ignoring OlderThan.
	All bool
}

func (r *Retention) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// retentionRow is one READY baseline as retention sees it.
type retentionRow struct {
	id      string
	created time.Time
	instID  string
	dir     string
	size    int64
}

// readyBaselines loads the READY rows, oldest first (deterministic order by
// parsed created_at, then id).
func (r *Retention) readyBaselines(ctx context.Context) ([]retentionRow, error) {
	rows, err := r.Baselines.DB.QueryContext(ctx,
		`SELECT id, created_at, COALESCE(instance_id,''), dir FROM baselines WHERE state = ?`, BaselineReady)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []retentionRow
	for rows.Next() {
		var row retentionRow
		var created string
		if err := rows.Scan(&row.id, &created, &row.instID, &row.dir); err != nil {
			return nil, err
		}
		row.created = parseTS(created)
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].created.Equal(out[j].created) {
			return out[i].created.Before(out[j].created)
		}
		return out[i].id < out[j].id
	})
	return out, nil
}

// Prune evicts baselines until both caps hold again, oldest first, and returns
// the pruned IDs. It stops when no evictable baseline is left: the caps are a
// target, never a licence to delete protected data.
//
// The disk cap is the whole managed data set (fsutil.DataRootUsage: instances,
// baselines, artifact and download caches, staging, backups), not just
// baselines: create admission measures the same set, so the two enforcers can
// never each spend the full budget on a disjoint subset. Baselines are the only
// evictable data, so when the caches or instances alone exceed the budget every
// evictable baseline goes.
func (r *Retention) Prune(ctx context.Context) ([]string, error) {
	if r.Baselines == nil || r.Baselines.DB == nil {
		return nil, errors.New("baselines are not configured")
	}
	rows, err := r.readyBaselines(ctx)
	if err != nil {
		return nil, err
	}
	var total int64
	if r.Baselines.DataRoot != "" {
		total, err = fsutil.DataRootUsage(r.Baselines.DataRoot)
		if err != nil {
			return nil, err
		}
	}
	for i := range rows {
		size, err := fsutil.DirSize(rows[i].dir)
		if err != nil {
			return nil, err
		}
		rows[i].size = size
		if r.Baselines.DataRoot == "" {
			// No data root: baselines are all this retention can measure.
			total += size
		}
	}
	remaining := len(rows)
	var pruned []string
	for _, row := range rows {
		overCount := r.MaxCount > 0 && remaining > r.MaxCount
		overDisk := r.DiskBudgetBytes > 0 && total > r.DiskBudgetBytes
		if !overCount && !overDisk {
			break
		}
		protected, err := r.Baselines.instanceProtects(ctx, row.instID)
		if err != nil {
			return pruned, err
		}
		if protected {
			continue
		}
		started, err := r.Baselines.beginDelete(ctx, row.id)
		if err != nil {
			return pruned, err
		}
		if !started {
			continue // another deleter owns this row now
		}
		if err := r.Baselines.finishDelete(ctx, row.id, row.dir); err != nil {
			return pruned, err
		}
		pruned = append(pruned, row.id)
		remaining--
		total -= row.size
	}
	return pruned, nil
}

// Purge deletes baselines on demand: everything but KeepIDs (All), or those
// older than OlderThan. It refuses (and deletes nothing) while any selected
// baseline belongs to a running instance.
func (r *Retention) Purge(ctx context.Context, opts PurgeOptions) error {
	if !opts.All && opts.OlderThan <= 0 {
		return auth.Coded("INVALID_REQUEST", "purge requires All or OlderThan")
	}
	rows, err := r.readyBaselines(ctx)
	if err != nil {
		return err
	}
	keep := make(map[string]bool, len(opts.KeepIDs))
	for _, id := range opts.KeepIDs {
		keep[id] = true
	}
	cutoff := r.now().Add(-opts.OlderThan)
	var selected []retentionRow
	for _, row := range rows {
		if keep[row.id] {
			continue
		}
		if !opts.All && !row.created.Before(cutoff) {
			continue
		}
		selected = append(selected, row)
	}
	// Check every target before deleting any: a refused purge is a no-op.
	for _, row := range selected {
		live, err := r.Baselines.instanceLive(ctx, row.instID)
		if err != nil {
			return err
		}
		if live {
			return auth.Coded("INVALID_STATE", "baseline %s belongs to a running instance", row.id)
		}
	}
	for _, row := range selected {
		started, err := r.Baselines.beginDelete(ctx, row.id)
		if err != nil {
			return err
		}
		if !started {
			continue
		}
		if err := r.Baselines.finishDelete(ctx, row.id, row.dir); err != nil {
			return err
		}
	}
	return nil
}

// instanceProtects reports whether instID's baselines are off-limits to
// automatic pruning: a live process, or admin-managed persistent data.
func (b *Baselines) instanceProtects(ctx context.Context, instID string) (bool, error) {
	state, category, found, err := b.instanceRow(ctx, instID)
	if err != nil || !found {
		return false, err
	}
	return !terminalInstanceState(state) || category == string(instance.Persistent), nil
}

// instanceLive reports whether instID has a live server process.
func (b *Baselines) instanceLive(ctx context.Context, instID string) (bool, error) {
	state, _, found, err := b.instanceRow(ctx, instID)
	if err != nil || !found {
		return false, err
	}
	return !terminalInstanceState(state), nil
}

func (b *Baselines) instanceRow(ctx context.Context, instID string) (state, category string, found bool, err error) {
	if instID == "" {
		return "", "", false, nil
	}
	err = b.DB.QueryRowContext(ctx, `SELECT state, category FROM instances WHERE id = ?`, instID).
		Scan(&state, &category)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	return state, category, true, nil
}

// terminalInstanceState reports a state with no live server process: its
// baselines are not protected by the running-instance rule.
func terminalInstanceState(s string) bool {
	switch instance.State(s) {
	case instance.STOPPED, instance.FAILED, instance.CLEANUP, instance.CLEANUP_FAILED, instance.DELETED:
		return true
	}
	return false
}

// beginDelete moves a READY baseline to DELETING and releases its refs in one
// transaction. It reports false when the row is no longer READY (another
// deleter or a restore owns it).
func (b *Baselines) beginDelete(ctx context.Context, id string) (bool, error) {
	tx, err := b.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE baselines SET state = ? WHERE id = ? AND state = ?`,
		BaselineDeleting, id, BaselineReady)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM artifact_refs WHERE ref_id = ?`, id); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// finishDelete completes a DELETING baseline: files first, then the row, so a
// crash leaves a DELETING row ReconcileDeleting can finish. Both steps tolerate
// a previous partial run (missing files, already-released refs).
func (b *Baselines) finishDelete(ctx context.Context, id, dir string) error {
	if _, err := b.DB.ExecContext(ctx, `DELETE FROM artifact_refs WHERE ref_id = ?`, id); err != nil {
		return err
	}
	if dir != "" {
		if err := fsutil.SafeDeleteTree(b.Root, dir); err != nil {
			return err
		}
	}
	_, err := b.DB.ExecContext(ctx, `DELETE FROM baselines WHERE id = ? AND state = ?`, id, BaselineDeleting)
	return err
}

// Discard deletes one baseline through the retention delete path. It is
// idempotent: an absent row is not an error, so a resumed saga rollback can
// repeat it.
func (b *Baselines) Discard(ctx context.Context, id string) error {
	var dir string
	err := b.DB.QueryRowContext(ctx, `SELECT dir FROM baselines WHERE id = ?`, id).Scan(&dir)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	ok, err := b.beginDelete(ctx, id)
	if err != nil {
		return err
	}
	if !ok {
		// Not READY (a concurrent deleter owns it): leave it to that deleter.
		return nil
	}
	return b.finishDelete(ctx, id, dir)
}

// ReconcileDeleting finishes deletes a crash interrupted. Run at startup: for
// every DELETING row it releases the refs once ("WHERE ref_id = baseline id"),
// deletes the files once (a missing tree is fine) and removes the row. Safe to
// run any number of times.
func (b *Baselines) ReconcileDeleting(ctx context.Context) error {
	rows, err := b.DB.QueryContext(ctx, `SELECT id, dir FROM baselines WHERE state = ?`, BaselineDeleting)
	if err != nil {
		return err
	}
	type pending struct{ id, dir string }
	var todo []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.id, &p.dir); err != nil {
			rows.Close()
			return err
		}
		todo = append(todo, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, p := range todo {
		if err := b.finishDelete(ctx, p.id, p.dir); err != nil {
			return err
		}
	}
	return nil
}


