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
	seedPorts(t, db, "i2", 1, 25567, 25375, 25576)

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

func (e restoreEnv) restoreRefs(t *testing.T) int {
	t.Helper()
	return countRows(t, e.db, `SELECT COUNT(*) FROM artifact_refs WHERE ref_type = 'restore'`)
}

func dirExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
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
			if n := e.restoreRefs(t); n != 0 {
				t.Errorf("failed restore left %d refs behind", n)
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
		if n := e.restoreRefs(t); n != 0 {
			t.Errorf("failed restore left %d refs behind", n)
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
		// config/mctest.yml is regenerated with the target's own secrets and
		// server.properties/ops.json/whitelist.json are re-keyed to the target's
		// identity on restore, so they intentionally diverge from the manifest.
		exclude := map[string]bool{"config/mctest.yml": true, "server.properties": true, "ops.json": true, "whitelist.json": true}
		got := treeHashMap(t, e.target)
		want := map[string]string{}
		for _, f := range append([]FileRecord{}, e.bl.Manifest.Files...) {
			if exclude[f.Path] {
				continue
			}
			want[f.Path] = f.SHA256
		}
		for _, j := range e.bl.Manifest.Jars {
			want[j.Path] = j.SHA256
		}
		for path, sha := range want {
			if got[path] != sha {
				t.Errorf("restored target %s = %s, want %s", path, got[path], sha)
			}
		}
		// The only file allowed to diverge from the manifest is the
		// regenerated mctest.yml.
		extras := []string{}
		for path := range got {
			if _, ok := want[path]; !ok && !exclude[path] {
				extras = append(extras, path)
			}
		}
		if len(extras) > 0 {
			t.Errorf("restored target has unexpected files: %v", extras)
		}
		if n := e.restoreRefs(t); n != 0 {
			t.Errorf("successful restore left %d refs behind", n)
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
	if n := e.restoreRefs(t); n != 0 {
		t.Errorf("disk-full restore left %d refs behind", n)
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
	if n := e.restoreRefs(t); n != 0 {
		t.Errorf("interrupted restore left %d refs behind", n)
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

// TestRestoreRechecksStoppedBeforeSwap: a start that flips the instance state
// during staging aborts the restore before the swap.
func TestRestoreRechecksStoppedBeforeSwap(t *testing.T) {
	e := newRestoreEnv(t)
	before := treeHash(t, e.target)
	afterRestoreStaging = func(string) error {
		if _, err := e.db.Exec(`UPDATE instances SET state = 'STARTING' WHERE id = 'i2'`); err != nil {
			t.Errorf("flip state: %v", err)
		}
		return nil
	}
	defer func() { afterRestoreStaging = nil }()

	err := e.restore(t)
	if auth.CodeOf(err) != "INVALID_STATE" {
		t.Fatalf("err = %v, want INVALID_STATE", err)
	}
	if got := treeHash(t, e.target); got != before {
		t.Error("restore swapped the target of a starting instance")
	}
	if n := e.restoreRefs(t); n != 0 {
		t.Errorf("aborted restore left %d refs behind", n)
	}
}

// TestStartupRestoreRecovery: RecoverRestores repairs what a killed restore
// left next to the target.
func TestStartupRestoreRecovery(t *testing.T) {
	t.Run("aside with no target restores the old data", func(t *testing.T) {
		e := newRestoreEnv(t)
		want := treeHash(t, e.target)
		aside := e.target + ".restore-old-crash"
		if err := os.Rename(e.target, aside); err != nil {
			t.Fatal(err)
		}
		if err := e.b.RecoverRestores(); err != nil {
			t.Fatal(err)
		}
		if got := treeHash(t, e.target); got != want {
			t.Error("old target not restored from the aside dir")
		}
		if dirExists(aside) {
			t.Error("aside kept after recovery")
		}
	})

	t.Run("target and aside: aside deleted", func(t *testing.T) {
		e := newRestoreEnv(t)
		before := treeHash(t, e.target)
		aside := e.target + ".restore-old-done"
		writeFixtureFile(t, filepath.Join(aside, "junk"), "old target")
		if err := e.b.RecoverRestores(); err != nil {
			t.Fatal(err)
		}
		if got := treeHash(t, e.target); got != before {
			t.Error("recovery touched a present target")
		}
		if dirExists(aside) {
			t.Error("completed swap's aside not deleted")
		}
	})

	t.Run("restore-failed dir discarded", func(t *testing.T) {
		e := newRestoreEnv(t)
		before := treeHash(t, e.target)
		failed := e.target + ".restore-failed-x"
		writeFixtureFile(t, filepath.Join(failed, "junk"), "half swapped")
		if err := e.b.RecoverRestores(); err != nil {
			t.Fatal(err)
		}
		if dirExists(failed) {
			t.Error("restore-failed dir not discarded")
		}
		if got := treeHash(t, e.target); got != before {
			t.Error("recovery touched the target")
		}
	})

	t.Run("staging is left to DiscardStaging", func(t *testing.T) {
		e := newRestoreEnv(t)
		stale := filepath.Join(e.b.Root, ".staging", "restore-stale")
		writeFixtureFile(t, filepath.Join(stale, "partial"), "partial")
		if err := e.b.RecoverRestores(); err != nil {
			t.Fatal(err)
		}
		if !dirExists(stale) {
			t.Error("RecoverRestores discarded staging on its own; startup must recover restores first")
		}
		if err := e.b.DiscardStaging(); err != nil {
			t.Fatal(err)
		}
		if dirExists(stale) {
			t.Error("stale staging not discarded")
		}
	})
}

// TestRestoreRegeneratesBridgeSecrets (IMPL-23): a restore must never hand the
// restored instance another instance's devmcp token or craftwire name. After
// the swap, config/mctest.yml is regenerated with the target instance's own
// slot and a fresh token instead of being restored from the baseline.
func TestRestoreRegeneratesBridgeSecrets(t *testing.T) {
	b, db := newBaselineStore(t)

	// Source instance i1 with its own bridge secrets.
	srcRoot := filepath.Join(t.TempDir(), "instances", "i1")
	srcServer := filepath.Join(srcRoot, "server")
	writeFixtureFile(t, filepath.Join(srcServer, "config", "mctest.yml"),
		"instance: i1\ncraftwire_instance: 0-i1\ndevmcp_port: 12345\ndevmcp_token: source-token\n")
	writeFixtureFile(t, filepath.Join(srcServer, "server.jar"), "fake server jar")
	seedInstance(t, db, "i1", instance.STOPPED, "user", srcRoot)
	bl, err := b.CaptureStopped(context.Background(), "i1", KindSnapshot)
	if err != nil {
		t.Fatal(err)
	}

	// Target instance i2 with different (stale) bridge secrets.
	instRoot := filepath.Join(t.TempDir(), "instances", "i2")
	target := filepath.Join(instRoot, "server")
	if err := os.MkdirAll(filepath.Join(target, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(t, filepath.Join(target, "config", "mctest.yml"),
		"instance: i2\ncraftwire_instance: 0-i2\ndevmcp_port: 12345\ndevmcp_token: target-token\n")
	seedInstance(t, db, "i2", instance.STOPPED, "user", instRoot)
	seedPorts(t, db, "i2", 1, 25567, 25375, 25576)

	cache := filepath.Join(t.TempDir(), "cache")
	b.CacheDir = cache
	for _, j := range bl.Manifest.Jars {
		data, err := os.ReadFile(filepath.Join(srcServer, filepath.FromSlash(j.Path)))
		if err != nil {
			t.Fatal(err)
		}
		writeFixtureFile(t, filepath.Join(cache, j.SHA256), string(data))
	}

	if err := b.RestoreTo(context.Background(), bl.ID, "i2"); err != nil {
		t.Fatalf("restore: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(target, "config", "mctest.yml"))
	if err != nil {
		t.Fatal(err)
	}
	content := string(got)
	if strings.Contains(content, "devmcp_token: source-token") {
		t.Fatal("restore reused the source instance's devmcp token")
	}
	if strings.Contains(content, "devmcp_token: target-token") {
		t.Fatal("restore kept the target instance's old devmcp token")
	}
	if !strings.Contains(content, "instance: i2\n") {
		t.Fatalf("restore did not re-key mctest.yml to the target: %q", content)
	}
	if !strings.Contains(content, "craftwire_instance: 1-i2") {
		t.Fatalf("restore reused the source instance's craftwire name: %q", content)
	}
	if !strings.Contains(content, "devmcp_port: 25375\n") {
		t.Fatalf("restore did not set the target's devmcp port: %q", content)
	}
}

// TestRestoreKeepsTargetIdentity (#150): the baseline carries the source's
// server-port, rcon/query endpoints and ops identities; the restored target
// keeps its own port and identity files instead.
func TestRestoreKeepsTargetIdentity(t *testing.T) {
	e := newRestoreEnv(t) // target i2: slot 1, game 25567
	writeFixtureFile(t, filepath.Join(e.target, "server.properties"),
		"level-name=target\nserver-port=30000\nenable-rcon=true\nenable-query=true\nrcon.port=30001\nrcon.password=source-secret\n")
	writeFixtureFile(t, filepath.Join(e.target, "ops.json"), `[{"uuid":"target","name":"TargetAdmin"}]`)
	writeFixtureFile(t, filepath.Join(e.target, "whitelist.json"), `[{"uuid":"target","name":"TargetAdmin"}]`)

	if err := e.restore(t); err != nil {
		t.Fatal(err)
	}

	props, err := os.ReadFile(filepath.Join(e.target, "server.properties"))
	if err != nil {
		t.Fatal(err)
	}
	got := string(props)
	for _, want := range []string{"server-port=25567", "enable-rcon=false", "enable-query=false", "level-name=world"} {
		if !strings.Contains(got, want) {
			t.Errorf("server.properties missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "server-port=25565") || strings.Contains(got, "server-port=30000") {
		t.Errorf("source or stale target port kept:\n%s", got)
	}
	for _, name := range []string{"ops.json", "whitelist.json"} {
		data, err := os.ReadFile(filepath.Join(e.target, name))
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != `[{"uuid":"target","name":"TargetAdmin"}]` {
			t.Errorf("%s = %s, want the target's own identity", name, data)
		}
	}
}

// TestRestoreAfterSwapOutcomes (#170): a baseline without config/ (an external
// capture of an old server) restores and gets its bridge secrets written, and a
// post-swap failure that cannot be rolled back is reported as RESTORE_PARTIAL
// (the target was already replaced), not as a plain failure.
func TestRestoreAfterSwapOutcomes(t *testing.T) {
	setup := func(t *testing.T, srcFiles map[string]string) restoreEnv {
		t.Helper()
		b, db := newBaselineStore(t)
		srcRoot := filepath.Join(t.TempDir(), "instances", "i1")
		srcServer := filepath.Join(srcRoot, "server")
		for rel, content := range srcFiles {
			writeFixtureFile(t, filepath.Join(srcServer, filepath.FromSlash(rel)), content)
		}
		seedInstance(t, db, "i1", instance.STOPPED, "user", srcRoot)
		bl, err := b.CaptureStopped(context.Background(), "i1", KindSnapshot)
		if err != nil {
			t.Fatal(err)
		}
		instRoot := filepath.Join(t.TempDir(), "instances", "i2")
		target := filepath.Join(instRoot, "server")
		writeFixtureFile(t, filepath.Join(target, "old-world", "level.dat"), "prior target data")
		seedInstance(t, db, "i2", instance.STOPPED, "user", instRoot)
		seedPorts(t, db, "i2", 1, 25567, 25375, 25576)
		cache := filepath.Join(t.TempDir(), "cache")
		b.CacheDir = cache
		for _, j := range bl.Manifest.Jars {
			data, err := os.ReadFile(filepath.Join(srcServer, filepath.FromSlash(j.Path)))
			if err != nil {
				t.Fatal(err)
			}
			writeFixtureFile(t, filepath.Join(cache, j.SHA256), string(data))
		}
		return restoreEnv{b: b, db: db, bl: bl, target: target, cache: cache}
	}

	t.Run("missing config dir is created", func(t *testing.T) {
		e := setup(t, map[string]string{
			"world/level.dat": "baseline world",
			"server.jar":      "fake server jar",
		})
		if err := e.restore(t); err != nil {
			t.Fatalf("restore: %v", err)
		}
		data, err := os.ReadFile(filepath.Join(e.target, "config", "mctest.yml"))
		if err != nil {
			t.Fatalf("bridge secrets not written: %v", err)
		}
		if !strings.Contains(string(data), "instance: i2\n") {
			t.Fatalf("mctest.yml not re-keyed to the target: %q", data)
		}
	})

	t.Run("post-swap failure is RESTORE_PARTIAL", func(t *testing.T) {
		// config is a regular file, so the bridge-secret rewrite fails only
		// after the swap.
		e := setup(t, map[string]string{
			"config":          "not a directory",
			"world/level.dat": "baseline world",
			"server.jar":      "fake server jar",
		})
		err := e.restore(t)
		if auth.CodeOf(err) != "RESTORE_PARTIAL" {
			t.Fatalf("err = %v, want RESTORE_PARTIAL", err)
		}
		if _, err := os.Stat(filepath.Join(e.target, "world", "level.dat")); err != nil {
			t.Fatalf("target was not swapped in: %v", err)
		}
		if _, err := os.Stat(filepath.Join(e.target, "old-world")); err == nil {
			t.Fatal("prior target still in place: the swap should have happened")
		}
	})
}

// treeHashMap is treeHash as a path->sha map, useful for excluding files whose
// content is intentionally regenerated on restore (config/mctest.yml).
func treeHashMap(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	files, err := hashTree(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		out[f.Path] = f.SHA256
	}
	return out
}
