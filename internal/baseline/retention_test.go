package baseline

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"mctest/internal/daemon/auth"
	"mctest/internal/instance"
)

func fixedClock(t time.Time) func() time.Time { return func() time.Time { return t } }

// seedRetentionInstance inserts an instance row with an explicit category:
// persistent instances are admin-managed, temporary ones are disposable.
func seedRetentionInstance(t *testing.T, db *sql.DB, id string, st instance.State, cat instance.Category, dir string) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO instances(id, state, category, owner, cleanup_policy, heap_mb, dir)
		VALUES (?,?,?,?,?,?,?)`, id, string(st), string(cat), "user", "immediate", 1024, dir)
	if err != nil {
		t.Fatalf("seed instance: %v", err)
	}
}

// seedRetentionBaseline inserts a READY baseline row as a finished capture
// leaves it: a real directory of payload bytes, a stored manifest and one
// baseline artifact ref.
func seedRetentionBaseline(t *testing.T, b *Baselines, db *sql.DB, id string, created time.Time, instID string, payload int) {
	t.Helper()
	dir := filepath.Join(b.Root, id)
	writeFixtureFile(t, filepath.Join(dir, "world", "region.mca"), strings.Repeat("x", payload))
	m := Manifest{ID: id, Kind: KindSnapshot, CreatedAt: created, InstanceID: instID}
	mb, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var inst any
	if instID != "" {
		inst = instID
	}
	if _, err := db.Exec(`INSERT INTO baselines(id, kind, state, instance_id, owner, dir, manifest_json, created_at)
		VALUES (?,?,?,?,?,?,?,?)`,
		id, KindSnapshot, BaselineReady, inst, "user", dir, string(mb), created.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	addRef(t, db, shaOf(id+"-jar"), "baseline", id)
}

func baselineExists(t *testing.T, db *sql.DB, id string) bool {
	t.Helper()
	return countRows(t, db, `SELECT COUNT(*) FROM baselines WHERE id = ?`, id) == 1
}

// TestRetentionCapsCountAndDisk: retention enforces BOTH the count cap and the
// disk budget, evicting the oldest first, and never a baseline of a running or
// persistent instance.
func TestRetentionCapsCountAndDisk(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	seedProtected := func(t *testing.T, b *Baselines, db *sql.DB) (runDir, persistDir string) {
		t.Helper()
		runDir = filepath.Join(t.TempDir(), "instances", "run1")
		writeFixtureFile(t, filepath.Join(runDir, "server", "world", "level.dat"), "live")
		seedRetentionInstance(t, db, "run1", instance.READY, instance.Temporary, runDir)
		persistDir = filepath.Join(t.TempDir(), "instances", "p1")
		writeFixtureFile(t, filepath.Join(persistDir, "server", "world", "level.dat"), "persistent")
		seedRetentionInstance(t, db, "p1", instance.STOPPED, instance.Persistent, persistDir)
		return runDir, persistDir
	}
	seedFive := func(t *testing.T, b *Baselines, db *sql.DB, payload int) {
		t.Helper()
		instOf := map[string]string{"bl1": "run1", "bl3": "p1"}
		for i, id := range []string{"bl1", "bl2", "bl3", "bl4", "bl5"} {
			seedRetentionBaseline(t, b, db, id, now.Add(time.Duration(i-5)*time.Hour), instOf[id], payload)
		}
	}

	t.Run("count cap", func(t *testing.T) {
		b, db := newBaselineStore(t)
		runDir, persistDir := seedProtected(t, b, db)
		seedFive(t, b, db, 10)
		addRef(t, db, shaOf("live-instance-jar"), "instance", "run1")

		r := &Retention{Baselines: b, MaxCount: 3, DiskBudgetBytes: 1 << 40, Now: fixedClock(now)}
		pruned, err := r.Prune(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"bl2", "bl4"}; !reflect.DeepEqual(pruned, want) {
			t.Fatalf("pruned = %v, want %v (oldest first, skipping running bl1 and persistent bl3)", pruned, want)
		}
		if n := countRows(t, db, `SELECT COUNT(*) FROM baselines`); n != 3 {
			t.Errorf("baselines = %d, want 3", n)
		}
		for _, id := range []string{"bl2", "bl4"} {
			if baselineExists(t, db, id) {
				t.Errorf("%s row survived", id)
			}
			if n := countRows(t, db, `SELECT COUNT(*) FROM artifact_refs WHERE ref_id = ?`, id); n != 0 {
				t.Errorf("%s refs not released: %d", id, n)
			}
			if _, err := os.Stat(filepath.Join(b.Root, id)); !os.IsNotExist(err) {
				t.Errorf("%s dir survived: %v", id, err)
			}
		}
		for _, id := range []string{"bl1", "bl3", "bl5"} {
			if !baselineExists(t, db, id) {
				t.Errorf("%s was pruned", id)
			}
		}
		if n := countRows(t, db, `SELECT COUNT(*) FROM artifact_refs WHERE ref_type = 'instance' AND ref_id = 'run1'`); n != 1 {
			t.Errorf("running instance refs = %d, want 1: pruning a baseline must not touch instance refs", n)
		}
		for _, dir := range []string{runDir, persistDir} {
			if _, err := os.Stat(dir); err != nil {
				t.Errorf("instance dir %s touched: %v", dir, err)
			}
		}
	})

	t.Run("disk budget", func(t *testing.T) {
		b, db := newBaselineStore(t)
		seedProtected(t, b, db)
		seedFive(t, b, db, 100) // 5 x 100 bytes; budget fits two

		r := &Retention{Baselines: b, MaxCount: 10, DiskBudgetBytes: 250, Now: fixedClock(now)}
		pruned, err := r.Prune(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"bl2", "bl4", "bl5"}; !reflect.DeepEqual(pruned, want) {
			t.Fatalf("pruned = %v, want %v", pruned, want)
		}
		if n := countRows(t, db, `SELECT COUNT(*) FROM baselines`); n != 2 {
			t.Errorf("baselines = %d, want 2 (the protected ones)", n)
		}
	})
}

// TestRetentionDiskBudgetCountsTheWholeDataSet: disk_budget_gb is one budget
// over the managed data set, so cache growth counts even when the baselines
// alone fit.
func TestRetentionDiskBudgetCountsTheWholeDataSet(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	b, db := newBaselineStore(t)
	for i, id := range []string{"bl1", "bl2", "bl3", "bl4", "bl5"} {
		seedRetentionBaseline(t, b, db, id, now.Add(time.Duration(i-5)*time.Hour), "", 100)
	}
	// 500 bytes of baselines plus 100 bytes of cache; a 550 byte budget fits
	// the baselines but not the cache.
	writeFixtureFile(t, filepath.Join(b.DataRoot, "cache", "server", "paper.jar"), strings.Repeat("c", 100))

	r := &Retention{Baselines: b, MaxCount: 10, DiskBudgetBytes: 550, Now: fixedClock(now)}
	pruned, err := r.Prune(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"bl1"}; !reflect.DeepEqual(pruned, want) {
		t.Fatalf("pruned = %v, want %v (oldest first, to make room for the cache)", pruned, want)
	}
}

// TestPreResetSafetySnapshotCountsAgainstCap: the pre-reset safety snapshot is
// a normal baseline row, so it counts against the cap and may evict the oldest
// baseline instead of being exempt.
func TestPreResetSafetySnapshotCountsAgainstCap(t *testing.T) {
	ctx := context.Background()
	b, db := newBaselineStore(t)
	inst := captureFixture(t, b, db)
	now := time.Now().UTC()
	seedRetentionBaseline(t, b, db, "bl-old", now.Add(-3*time.Hour), "", 10)
	seedRetentionBaseline(t, b, db, "bl-mid", now.Add(-2*time.Hour), "", 10)

	safety, err := b.CaptureStopped(ctx, inst.ID, KindSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	r := &Retention{Baselines: b, MaxCount: 2, DiskBudgetBytes: 1 << 40, Now: fixedClock(now)}
	pruned, err := r.Prune(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"bl-old"}; !reflect.DeepEqual(pruned, want) {
		t.Fatalf("pruned = %v, want %v", pruned, want)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM baselines`); n != 2 {
		t.Errorf("baselines = %d, want 2: the safety snapshot counts against the cap", n)
	}
	if _, err := b.Get(ctx, safety.ID); err != nil {
		t.Errorf("the newest safety snapshot was pruned: %v", err)
	}
	if !baselineExists(t, db, "bl-mid") {
		t.Error("bl-mid was pruned")
	}
}

// TestPartiallySanitizedIsVisible: a baseline whose plugin data could not be
// sanitized is served with partially_sanitized and unsanitized_categories, so
// the API/UI never claims full sanitization.
func TestPartiallySanitizedIsVisible(t *testing.T) {
	ctx := context.Background()
	b, db := newBaselineStore(t)
	inst := captureFixture(t, b, db)
	bl, err := b.CaptureStopped(ctx, inst.ID, KindSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	got, err := b.Get(ctx, bl.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Manifest.PartiallySanitized {
		t.Fatal("a baseline with unsanitizable plugin data is not labeled partially sanitized")
	}
	found := false
	for _, c := range got.Manifest.UnsanitizedCategories {
		if strings.HasPrefix(c, "Essentials:") {
			found = true
		}
	}
	if !found {
		t.Fatalf("unsanitized_categories = %v, want the Essentials plugin data area", got.Manifest.UnsanitizedCategories)
	}
	// The API serves the Baseline itself as JSON: the honest labels must be in it.
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"partially_sanitized":true`, `"unsanitized_categories":[`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("metadata %s missing from %s", want, raw)
		}
	}
}

// TestInterruptedDeletingRecovers: a prune/purge killed between marking
// DELETING and removing the row is finished at startup, exactly once, without
// touching refs or files that belong to anything else.
func TestInterruptedDeletingRecovers(t *testing.T) {
	ctx := context.Background()
	b, db := newBaselineStore(t)
	dir := filepath.Join(b.Root, "bl-del")
	writeFixtureFile(t, filepath.Join(dir, "world", "r.mca"), "data")
	goneDir := filepath.Join(b.Root, "bl-gone") // files already deleted before the crash
	for id, d := range map[string]string{"bl-del": dir, "bl-gone": goneDir} {
		if _, err := db.Exec(`INSERT INTO baselines(id, kind, state, instance_id, owner, dir, manifest_json, created_at)
			VALUES (?, 'snapshot', 'DELETING', NULL, 'user', ?, '{}', ?)`,
			id, d, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
		addRef(t, db, shaOf("still-needed"), "baseline", id)
	}
	addRef(t, db, shaOf("still-needed"), "instance", "i1")

	// Twice: every step tolerates a previous partial run.
	for i := 0; i < 2; i++ {
		if err := b.ReconcileDeleting(ctx); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM baselines`); n != 0 {
		t.Errorf("DELETING rows left: %d", n)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM artifact_refs WHERE ref_type = 'baseline'`); n != 0 {
		t.Errorf("baseline refs left: %d", n)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM artifact_refs WHERE ref_type = 'instance' AND ref_id = 'i1'`); n != 1 {
		t.Errorf("instance refs = %d, want 1: recovery must release only the baseline's own refs", n)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("baseline dir survived: %v", err)
	}
}

// TestRetentionPurgeModes: manual purge selects by mode (everything but keeps,
// or by age), requires a mode, and refuses to purge a running instance's
// baseline.
func TestRetentionPurgeModes(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	t.Run("refuses a running instance's baseline", func(t *testing.T) {
		b, db := newBaselineStore(t)
		seedRetentionInstance(t, db, "run1", instance.READY, instance.Temporary, filepath.Join(t.TempDir(), "instances", "run1"))
		seedRetentionBaseline(t, b, db, "bl1", now.Add(-2*time.Hour), "run1", 10)
		seedRetentionBaseline(t, b, db, "bl2", now.Add(-time.Hour), "", 10)
		r := &Retention{Baselines: b, Now: fixedClock(now)}
		err := r.Purge(ctx, PurgeOptions{All: true})
		if auth.CodeOf(err) != "INVALID_STATE" {
			t.Fatalf("err = %v, want INVALID_STATE", err)
		}
		if n := countRows(t, db, `SELECT COUNT(*) FROM baselines`); n != 2 {
			t.Errorf("baselines = %d, want 2: a refused purge deletes nothing", n)
		}
	})

	t.Run("refuses a persistent stopped instance's baseline (#57)", func(t *testing.T) {
		b, db := newBaselineStore(t)
		seedRetentionInstance(t, db, "p1", instance.STOPPED, instance.Persistent, filepath.Join(t.TempDir(), "instances", "p1"))
		seedRetentionBaseline(t, b, db, "bl1", now.Add(-2*time.Hour), "p1", 10)
		seedRetentionBaseline(t, b, db, "bl2", now.Add(-time.Hour), "", 10)
		r := &Retention{Baselines: b, Now: fixedClock(now)}
		for _, opts := range []PurgeOptions{{All: true}, {OlderThan: time.Minute}} {
			err := r.Purge(ctx, opts)
			if auth.CodeOf(err) != "INVALID_STATE" {
				t.Fatalf("Purge(%+v) err = %v, want INVALID_STATE", opts, err)
			}
			if n := countRows(t, db, `SELECT COUNT(*) FROM baselines`); n != 2 {
				t.Errorf("baselines = %d after Purge(%+v), want 2: a refused purge deletes nothing", n, opts)
			}
		}
	})

	t.Run("all but keep", func(t *testing.T) {
		b, db := newBaselineStore(t)
		for i, id := range []string{"bl1", "bl2", "bl3"} {
			seedRetentionBaseline(t, b, db, id, now.Add(time.Duration(i-3)*time.Hour), "", 10)
		}
		r := &Retention{Baselines: b, Now: fixedClock(now)}
		if err := r.Purge(ctx, PurgeOptions{All: true, KeepIDs: []string{"bl2"}}); err != nil {
			t.Fatal(err)
		}
		if !baselineExists(t, db, "bl2") {
			t.Error("kept baseline was purged")
		}
		for _, id := range []string{"bl1", "bl3"} {
			if baselineExists(t, db, id) {
				t.Errorf("%s survived", id)
			}
			if n := countRows(t, db, `SELECT COUNT(*) FROM artifact_refs WHERE ref_id = ?`, id); n != 0 {
				t.Errorf("%s refs not released", id)
			}
		}
	})

	t.Run("by age", func(t *testing.T) {
		b, db := newBaselineStore(t)
		seedRetentionBaseline(t, b, db, "bl-old", now.Add(-2*time.Hour), "", 10)
		seedRetentionBaseline(t, b, db, "bl-new", now.Add(-10*time.Minute), "", 10)
		r := &Retention{Baselines: b, Now: fixedClock(now)}
		if err := r.Purge(ctx, PurgeOptions{OlderThan: time.Hour}); err != nil {
			t.Fatal(err)
		}
		if baselineExists(t, db, "bl-old") {
			t.Error("baseline older than the cutoff survived")
		}
		if !baselineExists(t, db, "bl-new") {
			t.Error("baseline inside the cutoff was purged")
		}
	})

	t.Run("requires a mode", func(t *testing.T) {
		b, _ := newBaselineStore(t)
		r := &Retention{Baselines: b, Now: fixedClock(now)}
		if err := r.Purge(ctx, PurgeOptions{}); auth.CodeOf(err) != "INVALID_REQUEST" {
			t.Fatalf("err = %v, want INVALID_REQUEST", err)
		}
	})
}

// TestDiscardRemovesRowAndFilesIdempotently: the saga's rollback may repeat a
// Discard after a crash, so a gone baseline is a no-op, never a wedge.
func TestDiscardRemovesRowAndFilesIdempotently(t *testing.T) {
	ctx := context.Background()
	b, db := newBaselineStore(t)
	seedRetentionBaseline(t, b, db, "bl1", time.Now(), "", 10)

	if err := b.Discard(ctx, "bl1"); err != nil {
		t.Fatal(err)
	}
	if baselineExists(t, db, "bl1") {
		t.Fatal("the baseline row survived Discard")
	}
	if _, err := os.Stat(filepath.Join(b.Root, "bl1")); !os.IsNotExist(err) {
		t.Fatalf("the baseline files survived Discard: %v", err)
	}
	if err := b.Discard(ctx, "bl1"); err != nil {
		t.Fatalf("the second Discard must be a no-op: %v", err)
	}
}
