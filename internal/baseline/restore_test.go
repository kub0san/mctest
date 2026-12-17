package baseline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"mctest/internal/daemon/auth"
	"mctest/internal/instance"
)

// treeHash is a stable digest of every file under root (path:sha), used to
// prove a target is byte-identical before and after a failed restore.
func treeHash(t *testing.T, root string) string {
	t.Helper()
	files, err := hashTree(root)
	if err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	for _, f := range files {
		fmt.Fprintf(&sb, "%s:%s\n", f.Path, f.SHA256)
	}
	return sb.String()
}

// baselineTreeHash is what a restored target must look like: the manifest's
// copied files plus the jars.
func baselineTreeHash(m Manifest) string {
	recs := append([]FileRecord{}, m.Files...)
	recs = append(recs, m.Jars...)
	sort.Slice(recs, func(i, j int) bool { return recs[i].Path < recs[j].Path })
	var sb strings.Builder
	for _, f := range recs {
		fmt.Fprintf(&sb, "%s:%s\n", f.Path, f.SHA256)
	}
	return sb.String()
}

type restoreEnv struct {
	b      *Baselines
	db     *sql.DB
	bl     Baseline
	target string
	cache  string
}

// newRestoreEnv captures a real baseline from a fixture instance, prepares a
// second STOPPED instance with an existing target tree, and fills the cache
// with the baseline's jars.
func newRestoreEnv(t *testing.T) restoreEnv {
	t.Helper()
	b, db := newBaselineStore(t)
	src := captureFixture(t, b, db)
	bl, err := b.CaptureStopped(context.Background(), src.ID, KindSnapshot)
	if err != nil {
		t.Fatal(err)
	}

	instRoot := filepath.Join(t.TempDir(), "instances", "i2")
	target := filepath.Join(instRoot, "server")
	writeFixtureFile(t, filepath.Join(target, "old-world", "level.dat"), "prior target data")
	writeFixtureFile(t, filepath.Join(target, "server.properties"), "level-name=old\n")
	seedInstance(t, db, "i2", instance.STOPPED, "user", instRoot)

	cache := filepath.Join(t.TempDir(), "cache")
	b.CacheDir = cache
	for _, j := range bl.Manifest.Jars {
		data, err := os.ReadFile(filepath.Join(src.ServerDir(), filepath.FromSlash(j.Path)))
		if err != nil {
			t.Fatal(err)
		}
		writeFixtureFile(t, filepath.Join(cache, j.SHA256), string(data))
	}
	return restoreEnv{b: b, db: db, bl: bl, target: target, cache: cache}
}

func (e restoreEnv) jarSha(t *testing.T) string {
	t.Helper()
	if len(e.bl.Manifest.Jars) == 0 {
		t.Fatal("fixture baseline has no jars")
	}
	return e.bl.Manifest.Jars[0].SHA256
}

func (e restoreEnv) restore(t *testing.T) error {
	t.Helper()
	return e.b.RestoreTo(context.Background(), e.bl.ID, "i2")
}

// TestRestoreVerifyFirst (IMPL-21): a missing artifact or a sha mismatch fails
// RESTORE_FAILED with the sha list and leaves the target untouched.
func TestRestoreVerifyFirst(t *testing.T) {
	cases := []struct {
		name   string
		damage func(t *testing.T, e restoreEnv) string
	}{
		{
			name: "missing artifact",
			damage: func(t *testing.T, e restoreEnv) string {
				sha := e.jarSha(t)
				if err := os.Remove(filepath.Join(e.cache, sha)); err != nil {
					t.Fatal(err)
				}
				return sha
			},
		},
		{
			name: "sha mismatch",
			damage: func(t *testing.T, e restoreEnv) string {
				sha := e.jarSha(t)
				writeFixtureFile(t, filepath.Join(e.cache, sha), "corrupted bytes")
				return sha
			},
		},
		{
			name: "corrupt baseline file",
			damage: func(t *testing.T, e restoreEnv) string {
				f := e.bl.Manifest.Files[0]
				writeFixtureFile(t, filepath.Join(e.bl.Dir, filepath.FromSlash(f.Path)), "rotated bytes")
				return f.SHA256
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newRestoreEnv(t)
			before := treeHash(t, e.target)
			sha := tc.damage(t, e)

			err := e.restore(t)
			if auth.CodeOf(err) != "RESTORE_FAILED" {
				t.Fatalf("err = %v, want RESTORE_FAILED", err)
			}
			if !strings.Contains(err.Error(), sha) {
				t.Errorf("error %q does not list sha %s", err, sha)
			}
			if got := treeHash(t, e.target); got != before {
				t.Error("failed restore mutated the target")
			}
		})
	}
}

// TestGCVersusRestoreSerialization (IMPL-21): whichever side commits first, the
// outcome is either a complete restore with a surviving artifact or a clean
// RESTORE_FAILED with an untouched target - never a partial instance.
func TestGCVersusRestoreSerialization(t *testing.T) {
	// releaseRefs simulates a concurrent baseline delete that already dropped
	// its refs: the cached jar is unreferenced until a restore claims it.
	releaseRefs := func(t *testing.T, e restoreEnv) {
		t.Helper()
		if _, err := e.db.Exec(`DELETE FROM artifact_refs WHERE ref_type = 'baseline' AND ref_id = ?`, e.bl.ID); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("GC begins before the restore ref commit", func(t *testing.T) {
		e := newRestoreEnv(t)
		releaseRefs(t, e)
		before := treeHash(t, e.target)
		jarSha := e.jarSha(t)
		refs := &ArtifactRefs{DB: e.db, CacheDir: e.cache, Now: pastGrace()}

		beforeRestoreRefCommit = func() {
			if _, err := refs.GC(context.Background()); err != nil {
				t.Errorf("GC: %v", err)
			}
		}
		defer func() { beforeRestoreRefCommit = nil }()

		err := e.restore(t)
		if auth.CodeOf(err) != "RESTORE_FAILED" {
			t.Fatalf("err = %v, want RESTORE_FAILED", err)
		}
		if !strings.Contains(err.Error(), jarSha) {
			t.Errorf("error %q does not list sha %s", err, jarSha)
		}
		if got := treeHash(t, e.target); got != before {
			t.Error("target is not byte-identical after the failed restore")
		}
	})

	t.Run("restore ref commits before GC scans", func(t *testing.T) {
		e := newRestoreEnv(t)
		releaseRefs(t, e)
		jarSha := e.jarSha(t)
		refs := &ArtifactRefs{DB: e.db, CacheDir: e.cache, Now: pastGrace()}

		afterRestoreRefCommit = func() {
			pruned, err := refs.GC(context.Background())
			if err != nil {
				t.Errorf("GC: %v", err)
			}
			if len(pruned) != 0 {
				t.Errorf("GC pruned %v after the restore claimed them", pruned)
			}
		}
		defer func() { afterRestoreRefCommit = nil }()

		if err := e.restore(t); err != nil {
			t.Fatal(err)
		}
		if !artifactExists(e.cache, jarSha) {
			t.Error("artifact deleted despite the restore ref")
		}
		if got, want := treeHash(t, e.target), baselineTreeHash(e.bl.Manifest); got != want {
			t.Errorf("restored target mismatch:\ngot  %s\nwant %s", got, want)
		}
	})
}

var errDiskFull = errors.New("no space left on device")

// TestDiskFullDuringStaging (IMPL-22): a staging write failing midway leaves
// the prior target intact and no partial staging behind.
func TestDiskFullDuringStaging(t *testing.T) {
	e := newRestoreEnv(t)
	before := treeHash(t, e.target)
	writes := 0
	restoreCopyHook = func(src, dst string) error {
		writes++
		if writes == 3 {
			return fmt.Errorf("write %s: %w", dst, errDiskFull)
		}
		return nil
	}
	defer func() { restoreCopyHook = nil }()

	err := e.restore(t)
	if !errors.Is(err, errDiskFull) {
		t.Fatalf("err = %v, want disk-full", err)
	}
	if got := treeHash(t, e.target); got != before {
		t.Error("disk-full staging mutated the target")
	}
	entries, err := os.ReadDir(filepath.Join(e.b.Root, ".staging"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("partial staging left behind: %v", entries)
	}
}

// TestInterruptedRestoreKeepsPriorTarget: a kill between staging and the swap
// leaves the prior target intact; the staged copy is discarded on restart.
func TestInterruptedRestoreKeepsPriorTarget(t *testing.T) {
	e := newRestoreEnv(t)
	before := treeHash(t, e.target)
	afterRestoreStaging = func(staging string) error {
		if _, err := os.Stat(staging); err != nil {
			t.Errorf("staging missing before the swap: %v", err)
		}
		return errors.New("simulated process kill")
	}
	defer func() { afterRestoreStaging = nil }()

	if err := e.restore(t); err == nil {
		t.Fatal("restore succeeded despite the simulated kill")
	}
	if got := treeHash(t, e.target); got != before {
		t.Error("interrupted restore mutated the target")
	}
	if err := e.b.DiscardStaging(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(e.b.Root, ".staging"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("staging not discarded on restart: %v", entries)
	}
}
