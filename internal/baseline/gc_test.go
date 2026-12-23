package baseline

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func shaOf(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// putArtifact writes a cache entry named by sha with content that hashes to it.
func putArtifact(t *testing.T, cache, content string) string {
	t.Helper()
	sha := shaOf(content)
	writeFixtureFile(t, filepath.Join(cache, sha), content)
	return sha
}

func addRef(t *testing.T, db *sql.DB, sha, refType, refID string) {
	t.Helper()
	if _, err := db.Exec(`INSERT OR IGNORE INTO artifact_refs(sha256, ref_type, ref_id) VALUES (?,?,?)`,
		sha, refType, refID); err != nil {
		t.Fatal(err)
	}
}

func artifactExists(cache, sha string) bool {
	_, err := os.Stat(filepath.Join(cache, sha))
	return err == nil
}

// pastGrace returns a clock far enough ahead that trash entries are purged.
func pastGrace() func() time.Time {
	return func() time.Time { return time.Now().Add(time.Hour) }
}

// TestCachePruneKeepsReferenced (T8): a sha referenced by a baseline, a live
// instance or a .bak rollback survives; an unreferenced one is pruned.
func TestCachePruneKeepsReferenced(t *testing.T) {
	_, db := newBaselineStore(t)
	cache := filepath.Join(t.TempDir(), "cache")
	refs := &ArtifactRefs{DB: db, CacheDir: cache, Now: pastGrace()}

	shaBaseline := putArtifact(t, cache, "baseline jar")
	shaInstance := putArtifact(t, cache, "instance jar")
	shaBak := putArtifact(t, cache, "bak jar")
	shaDead := putArtifact(t, cache, "nobody needs me")
	addRef(t, db, shaBaseline, "baseline", "bl1")
	addRef(t, db, shaInstance, "instance", "i1")
	addRef(t, db, shaBak, "bak", "i1")

	pruned, err := refs.GC(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(pruned) != 1 || pruned[0] != shaDead {
		t.Fatalf("pruned = %v, want [%s]", pruned, shaDead)
	}
	for _, sha := range []string{shaBaseline, shaInstance, shaBak} {
		if !artifactExists(cache, sha) {
			t.Errorf("referenced artifact %s was pruned", sha)
		}
	}
	if artifactExists(cache, shaDead) {
		t.Error("unreferenced artifact survived")
	}
}

// TestGCTrashGrace: a pruned artifact is parked in trash first and deleted only
// after the grace period, so nothing vanishes while a reference can commit.
func TestGCTrashGrace(t *testing.T) {
	_, db := newBaselineStore(t)
	cache := filepath.Join(t.TempDir(), "cache")
	refs := &ArtifactRefs{DB: db, CacheDir: cache, TrashGrace: time.Minute}
	sha := putArtifact(t, cache, "graceful")

	if _, err := refs.GC(context.Background()); err != nil {
		t.Fatal(err)
	}
	if artifactExists(cache, sha) {
		t.Fatal("artifact still in the cache")
	}
	if !artifactExists(filepath.Join(cache, "trash"), sha) {
		t.Fatal("artifact not parked in trash")
	}

	refs.Now = pastGrace()
	if _, err := refs.GC(context.Background()); err != nil {
		t.Fatal(err)
	}
	if artifactExists(filepath.Join(cache, "trash"), sha) {
		t.Error("trash not purged after the grace period")
	}
}

// TestDeployDuringGC: a deploy ref committed between GC starting and its scan
// must keep the artifact.
func TestDeployDuringGC(t *testing.T) {
	_, db := newBaselineStore(t)
	cache := filepath.Join(t.TempDir(), "cache")
	refs := &ArtifactRefs{DB: db, CacheDir: cache, Now: pastGrace()}
	sha := putArtifact(t, cache, "deployed jar")

	refs.beforeScan = func() {
		if _, err := db.Exec(`INSERT INTO artifact_refs(sha256, ref_type, ref_id) VALUES (?, 'deploy', 'p1')`, sha); err != nil {
			t.Errorf("deploy ref: %v", err)
		}
	}
	defer func() { refs.beforeScan = nil }()

	pruned, err := refs.GC(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(pruned) != 0 {
		t.Fatalf("pruned = %v, want none", pruned)
	}
	if !artifactExists(cache, sha) {
		t.Error("GC deleted an artifact a deploy just referenced")
	}
}

// TestCaptureStagingDuringGC: capture records refs when staging starts, so a GC
// running during the copy never deletes an artifact the capture is using.
func TestCaptureStagingDuringGC(t *testing.T) {
	b, db := newBaselineStore(t)
	inst := captureFixture(t, b, db)
	cache := filepath.Join(t.TempDir(), "cache")
	jarData, err := os.ReadFile(filepath.Join(inst.ServerDir(), "server.jar"))
	if err != nil {
		t.Fatal(err)
	}
	jarSha := putArtifact(t, cache, string(jarData))
	refs := &ArtifactRefs{DB: db, CacheDir: cache, Now: pastGrace()}

	afterCopyHook = func(string) {
		if _, err := refs.GC(context.Background()); err != nil {
			t.Errorf("GC during capture: %v", err)
		}
		if !artifactExists(cache, jarSha) {
			t.Error("GC deleted an artifact while capture was staging it")
		}
	}
	defer func() { afterCopyHook = nil }()

	bl, err := b.CaptureStopped(context.Background(), inst.ID, KindSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	if !artifactExists(cache, jarSha) {
		t.Error("artifact gone after capture")
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM artifact_refs WHERE ref_type = 'staging'`); n != 0 {
		t.Errorf("staging refs left behind: %d", n)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM artifact_refs WHERE ref_type = 'baseline' AND ref_id = ?`, bl.ID); n == 0 {
		t.Error("capture did not record baseline refs")
	}
}

// TestCaptureCachingDuringGC (#169): the refs are recorded before the jars are
// cached, so a GC running in that window must not prune an artifact the capture
// is about to depend on.
func TestCaptureCachingDuringGC(t *testing.T) {
	b, db := newBaselineStore(t)
	inst := captureFixture(t, b, db)
	cache := filepath.Join(t.TempDir(), "cache")
	b.CacheDir = cache
	refs := &ArtifactRefs{DB: db, CacheDir: cache, Now: pastGrace()}

	afterCacheHook = func() {
		if _, err := refs.GC(context.Background()); err != nil {
			t.Errorf("GC during capture: %v", err)
		}
	}
	defer func() { afterCacheHook = nil }()

	bl, err := b.CaptureStopped(context.Background(), inst.ID, KindSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range bl.Manifest.Jars {
		if !artifactExists(cache, j.SHA256) {
			t.Errorf("GC pruned jar %s before capture recorded its reference", j.Path)
		}
	}
}

// TestGCGraceProtectsFreshlyParked: the grace starts when an artifact is
// parked, not when it was cached. An artifact cached days ago must survive the
// purge of the very GC call that parked it.
func TestGCGraceProtectsFreshlyParked(t *testing.T) {
	_, db := newBaselineStore(t)
	cache := filepath.Join(t.TempDir(), "cache")
	refs := &ArtifactRefs{DB: db, CacheDir: cache, TrashGrace: time.Minute}
	sha := putArtifact(t, cache, "cached long ago")
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(filepath.Join(cache, sha), old, old); err != nil {
		t.Fatal(err)
	}

	if _, err := refs.GC(context.Background()); err != nil {
		t.Fatal(err)
	}
	if artifactExists(cache, sha) {
		t.Fatal("artifact still in the cache")
	}
	if !artifactExists(filepath.Join(cache, "trash"), sha) {
		t.Fatal("artifact purged in the same call that parked it: the grace did not start at park time")
	}
}

// TestGCTrashCrashRecovery: a crash between parking an artifact and committing
// leaves it in trash with an old mtime while it is still referenced. The next
// GC recovers it instead of purging it.
func TestGCTrashCrashRecovery(t *testing.T) {
	_, db := newBaselineStore(t)
	cache := filepath.Join(t.TempDir(), "cache")
	refs := &ArtifactRefs{DB: db, CacheDir: cache, TrashGrace: time.Minute}
	sha := putArtifact(t, cache, "claimed mid-GC")
	addRef(t, db, sha, "restore", "r1")

	// Exactly what the crash leaves: the rename happened, the commit did not,
	// so no undo ran.
	trash := filepath.Join(cache, "trash")
	if err := os.MkdirAll(trash, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(cache, sha), filepath.Join(trash, sha)); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(filepath.Join(trash, sha), old, old); err != nil {
		t.Fatal(err)
	}

	if _, err := refs.GC(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !artifactExists(cache, sha) {
		t.Error("referenced artifact was purged from trash instead of recovered")
	}
	if artifactExists(trash, sha) {
		t.Error("trash copy left behind after recovery")
	}
}
