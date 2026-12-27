package baseline

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"mctest/internal/daemon/auth"
	"mctest/internal/instance"
	"mctest/internal/store"
)

func newBaselineStore(t *testing.T) (*Baselines, *sql.DB) {
	t.Helper()
	dir := t.TempDir()
	s, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	b := &Baselines{DB: s.DB(), Root: filepath.Join(dir, "baselines"), DataRoot: dir}
	return b, s.DB()
}

func seedInstance(t *testing.T, db *sql.DB, id string, st instance.State, owner, dir string) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO instances(id, state, category, owner, cleanup_policy, heap_mb, dir)
		VALUES (?,?,?,?,?,?,?)`, id, string(st), "temporary", owner, "immediate", 1024, dir)
	if err != nil {
		t.Fatalf("seed instance: %v", err)
	}
}

func seedPorts(t *testing.T, db *sql.DB, id string, slot, game, devmcp, paperws int) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO ports(instance_id, slot, game, devmcp, paperws) VALUES (?,?,?,?,?)`,
		id, slot, game, devmcp, paperws)
	if err != nil {
		t.Fatalf("seed ports: %v", err)
	}
}

func countRows(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// captureFixture builds a stopped instance with a real server tree and seeds
// its STOPPED row. It returns the instance.
func captureFixture(t *testing.T, b *Baselines, db *sql.DB) instance.Instance {
	t.Helper()
	root := filepath.Join(t.TempDir(), "instances", "i1")
	server := filepath.Join(root, "server")
	av := testUUID("AgentView")
	writeFixtureFile(t, filepath.Join(server, "world", "playerdata", av+".dat"), "player")
	writeFixtureFile(t, filepath.Join(server, "world", "playerdata", testUUID("stranger")+".dat"), "player")
	writeFixtureFile(t, filepath.Join(server, "world", "region", "r.0.0.mca"), "region")
	writeFixtureFile(t, filepath.Join(server, "plugins", "Essentials", "userdata", "x.yml"), "plugin data")
	writeFixtureFile(t, filepath.Join(server, "plugins", "Foo.jar"), "fake plugin jar")
	writeFixtureFile(t, filepath.Join(server, "server.jar"), "fake server jar")
	writeFixtureFile(t, filepath.Join(server, "server.properties"), "level-name=world\nserver-port=25565\n")
	writeFixtureFile(t, filepath.Join(server, "config", "mctest.yml"), "secret: true\n")
	writeFixtureFile(t, filepath.Join(server, "ops.json"), "[]")
	writeFixtureFile(t, filepath.Join(server, "logs", "latest.log"), "not captured")
	b.Profile = CaptureProfile{
		Allowed:   []Identity{{Name: "AgentView"}, {Name: "qcart"}},
		Usercache: usercacheFor("AgentView", "qcart"),
	}
	seedInstance(t, db, "i1", instance.STOPPED, "user", root)
	inst, err := b.loadInstance(context.Background(), "i1")
	if err != nil {
		t.Fatal(err)
	}
	return inst
}

func TestCaptureRequiresStopped(t *testing.T) {
	b, db := newBaselineStore(t)
	root := filepath.Join(t.TempDir(), "instances", "i1")
	if err := os.MkdirAll(filepath.Join(root, "server"), 0o755); err != nil {
		t.Fatal(err)
	}
	seedInstance(t, db, "i1", instance.READY, "user", root)
	_, err := b.CaptureStopped(context.Background(), "i1", "snapshot")
	if auth.CodeOf(err) != "INVALID_STATE" {
		t.Fatalf("err = %v, want INVALID_STATE", err)
	}
}

// TestCapturePostCheckRejectsConcurrentStart: a start that flips the state
// while the copy is running must discard the capture, not register it READY.
func TestCapturePostCheckRejectsConcurrentStart(t *testing.T) {
	b, db := newBaselineStore(t)
	inst := captureFixture(t, b, db)
	afterCopyHook = func(string) {
		if _, err := db.Exec(`UPDATE instances SET state = 'STARTING' WHERE id = 'i1'`); err != nil {
			t.Errorf("flip state: %v", err)
		}
	}
	defer func() { afterCopyHook = nil }()

	_, err := b.CaptureStopped(context.Background(), inst.ID, "snapshot")
	if auth.CodeOf(err) != "INVALID_STATE" {
		t.Fatalf("err = %v, want INVALID_STATE", err)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM baselines`); n != 0 {
		t.Fatalf("baselines=%d, a capture that lost the STOPPED race must not register", n)
	}
	entries, err := os.ReadDir(filepath.Join(b.Root, ".staging"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("staging not discarded: %v", entries)
	}
}

// TestCaptureRefusesSessionLock: a locked world is in use; capture must refuse
// instead of silently skipping the lock.
func TestCaptureRefusesSessionLock(t *testing.T) {
	b, db := newBaselineStore(t)
	inst := captureFixture(t, b, db)
	writeFixtureFile(t, filepath.Join(inst.ServerDir(), "world", "session.lock"), "locked")

	_, err := b.CaptureStopped(context.Background(), inst.ID, "snapshot")
	if auth.CodeOf(err) != "INVALID_STATE" || !strings.Contains(err.Error(), "session.lock") {
		t.Fatalf("err = %v, want INVALID_STATE mentioning session.lock", err)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM baselines`); n != 0 {
		t.Fatalf("baselines=%d, a locked world must not register", n)
	}
}

func TestCaptureContentsAndAtomicity(t *testing.T) {
	b, db := newBaselineStore(t)
	inst := captureFixture(t, b, db)
	ctx := context.Background()

	bl, err := b.CaptureStopped(ctx, inst.ID, "snapshot")
	if err != nil {
		t.Fatal(err)
	}
	if bl.State != BaselineReady || bl.Kind != "snapshot" || bl.Owner != "user" {
		t.Fatalf("baseline = %+v", bl)
	}
	dir := filepath.Join(b.Root, bl.ID)
	av := testUUID("AgentView")
	for _, rel := range []string{
		"manifest.json",
		filepath.Join("world", "playerdata", av+".dat"),
		filepath.Join("world", "region", "r.0.0.mca"),
		filepath.Join("plugins", "Essentials", "userdata", "x.yml"),
		"config" + string(filepath.Separator) + "mctest.yml",
		"server.properties",
		"ops.json",
		filepath.Join("logs", "latest.log"),
	} {
		if _, err := os.Stat(filepath.Join(dir, rel)); err != nil {
			t.Fatalf("%s not captured: %v", rel, err)
		}
	}
	for _, rel := range []string{"server.jar", filepath.Join("plugins", "Foo.jar")} {
		if _, err := os.Stat(filepath.Join(dir, rel)); err == nil {
			t.Fatalf("%s must not be copied", rel)
		}
	}
	if hasPlayerFile(dir, "stranger") {
		t.Fatal("stranger playerdata kept in the baseline")
	}

	// Jars are recorded by name + sha256 instead of copied.
	got, err := b.Get(ctx, bl.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantJars := map[string]bool{"server.jar": false, "plugins/Foo.jar": false}
	for _, j := range got.Manifest.Jars {
		if _, ok := wantJars[filepath.ToSlash(j.Path)]; ok {
			wantJars[filepath.ToSlash(j.Path)] = true
			if j.SHA256 == "" {
				t.Fatalf("jar %s has no sha256", j.Path)
			}
		}
	}
	for name, seen := range wantJars {
		if !seen {
			t.Fatalf("jar %s not recorded", name)
		}
	}

	// Every manifest file hash matches what is on disk.
	for _, f := range got.Manifest.Files {
		sum, err := hashFile(filepath.Join(dir, filepath.FromSlash(f.Path)))
		if err != nil {
			t.Fatal(err)
		}
		if sum != f.SHA256 {
			t.Fatalf("%s: manifest %s != disk %s", f.Path, f.SHA256, sum)
		}
	}

	// A copy failure leaves no row and no staging debris.
	copyFileHook = func(src, dst string) error {
		if strings.HasSuffix(src, "server.properties") {
			return errors.New("simulated killed copier")
		}
		return nil
	}
	if _, err := b.CaptureStopped(ctx, inst.ID, "snapshot"); err == nil {
		t.Fatal("capture must fail when a copy fails")
	}
	copyFileHook = nil
	if n := countRows(t, db, `SELECT COUNT(*) FROM baselines`); n != 1 {
		t.Fatalf("baselines=%d, want 1 (no half-registered row)", n)
	}
	entries, err := os.ReadDir(filepath.Join(b.Root, ".staging"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("staging not discarded: %v", entries)
	}

	// A staging dir left by a killed process is discarded at startup.
	stale := filepath.Join(b.Root, ".staging", "dead", "world")
	if err := os.MkdirAll(stale, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := b.DiscardStaging(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(b.Root, ".staging", "dead")); !os.IsNotExist(err) {
		t.Fatalf("stale staging survived: %v", err)
	}
}

// TestCaptureCapturesPreviouslyIgnoredFiles: files outside the old capture
// subset (eula.txt, whitelist.json, banned-players.json, logs) are now
// captured so a restore cannot destroy them (#10).
func TestCaptureCapturesPreviouslyIgnoredFiles(t *testing.T) {
	b, db := newBaselineStore(t)
	root := filepath.Join(t.TempDir(), "instances", "i1")
	server := filepath.Join(root, "server")
	av := testUUID("AgentView")
	writeFixtureFile(t, filepath.Join(server, "world", "playerdata", av+".dat"), "player")
	writeFixtureFile(t, filepath.Join(server, "plugins", "Essentials", "userdata", "x.yml"), "plugin data")
	writeFixtureFile(t, filepath.Join(server, "server.jar"), "fake server jar")
	writeFixtureFile(t, filepath.Join(server, "server.properties"), "level-name=world\n")
	writeFixtureFile(t, filepath.Join(server, "eula.txt"), "eula=true\n")
	writeFixtureFile(t, filepath.Join(server, "whitelist.json"), "[]")
	writeFixtureFile(t, filepath.Join(server, "banned-players.json"), "[]")
	writeFixtureFile(t, filepath.Join(server, "logs", "latest.log"), "startup log")
	b.Profile = CaptureProfile{
		Allowed:   []Identity{{Name: "AgentView"}},
		Usercache: usercacheFor("AgentView"),
	}
	seedInstance(t, db, "i1", instance.STOPPED, "user", root)
	inst, err := b.loadInstance(context.Background(), "i1")
	if err != nil {
		t.Fatal(err)
	}

	bl, err := b.CaptureStopped(context.Background(), inst.ID, "snapshot")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(b.Root, bl.ID)
	for _, rel := range []string{
		"eula.txt", "whitelist.json", "banned-players.json",
		filepath.Join("logs", "latest.log"),
	} {
		if _, err := os.Stat(filepath.Join(dir, rel)); err != nil {
			t.Fatalf("%s not captured: %v", rel, err)
		}
	}
	// Jars remain content-addressed, not copied as regular files.
	if _, err := os.Stat(filepath.Join(dir, "server.jar")); err == nil {
		t.Fatal("server.jar must not be copied as a file")
	}
	if _, err := os.Stat(filepath.Join(dir, "plugins", "Essentials", "userdata", "x.yml")); err != nil {
		t.Fatalf("plugin data not captured: %v", err)
	}
}

func TestReportMatchesSnapshotContents(t *testing.T) {
	b, db := newBaselineStore(t)
	inst := captureFixture(t, b, db)
	av := testUUID("AgentView")

	afterCopyHook = func(staging string) {
		// A plugin dir created only in the live tree must not be reported.
		writeFixtureFile(t, filepath.Join(inst.ServerDir(), "plugins", "Ghost", "config.yml"), "live only")
		// A file removed from the staged copy must not be listed.
		_ = os.Remove(filepath.Join(staging, "world", "playerdata", av+".dat"))
	}
	defer func() { afterCopyHook = nil }()

	bl, err := b.CaptureStopped(context.Background(), inst.ID, "snapshot")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range bl.Manifest.UnsanitizedCategories {
		if strings.HasPrefix(c, "Ghost:") {
			t.Fatalf("live-only plugin dir reported: %v", bl.Manifest.UnsanitizedCategories)
		}
	}
	foundEssentials := false
	for _, c := range bl.Manifest.UnsanitizedCategories {
		if c == "Essentials:userdata" {
			foundEssentials = true
		}
	}
	if !foundEssentials {
		t.Fatalf("staged plugin data missing from report: %v", bl.Manifest.UnsanitizedCategories)
	}
	for _, f := range bl.Manifest.Files {
		if strings.Contains(f.Path, av) {
			t.Fatalf("removed staged file still listed: %s", f.Path)
		}
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return port
}

// TestListDoesNotLoadManifests (#171): List is one summary query. A row whose
// stored manifest is unreadable still lists with its summary columns, and Get
// stays the only reader that validates the manifest.
func TestListDoesNotLoadManifests(t *testing.T) {
	b, db := newBaselineStore(t)
	inst := captureFixture(t, b, db)
	bl, err := b.CaptureStopped(context.Background(), inst.ID, KindSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE baselines SET manifest_json = '{not json' WHERE id = ?`, bl.ID); err != nil {
		t.Fatal(err)
	}

	got, err := b.List(context.Background(), "")
	if err != nil {
		t.Fatalf("List loaded a manifest: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("List = %d rows, want 1", len(got))
	}
	if g := got[0]; g.ID != bl.ID || g.Kind != bl.Kind || g.State != BaselineReady ||
		g.Owner != "user" || g.InstanceID != inst.ID || g.CreatedAt.IsZero() || g.Dir == "" {
		t.Fatalf("summary row = %+v", got[0])
	}
	// Owner scoping is unchanged.
	if rows, err := b.List(context.Background(), "someone-else"); err != nil || len(rows) != 0 {
		t.Fatalf("foreign owner: %d rows, err %v", len(rows), err)
	}
	// Get still parses (and here rejects) the manifest.
	if _, err := b.Get(context.Background(), bl.ID); err == nil {
		t.Fatal("Get must still parse the manifest")
	}
}

func TestCaptureExternalStoppedNeverUsesInstanceID(t *testing.T) {
	b, db := newBaselineStore(t)
	root := t.TempDir()
	port := freePort(t)
	writeFixtureFile(t, filepath.Join(root, "server.properties"), "level-name=world\nserver-port="+strconv.Itoa(port)+"\n")
	writeFixtureFile(t, filepath.Join(root, "world", "playerdata", testUUID("AgentView")+".dat"), "player")
	writeFixtureFile(t, filepath.Join(root, "plugins", "Essentials", "userdata", "x.yml"), "plugin data")

	profile := CaptureProfile{
		Owner:     "migration",
		Allowed:   []Identity{{Name: "AgentView"}},
		Usercache: usercacheFor("AgentView"),
	}
	id, err := b.CaptureExternalStopped(context.Background(), root, profile)
	if err != nil {
		t.Fatal(err)
	}
	if id == "" {
		t.Fatal("no baseline id")
	}
	bl, err := b.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if bl.State != BaselineReady {
		t.Fatalf("state = %s, want READY", bl.State)
	}
	if bl.InstanceID != "" {
		t.Fatalf("external capture fabricated instance id %q", bl.InstanceID)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM instances`); n != 0 {
		t.Fatalf("instances=%d, external capture must not create one", n)
	}
	// Hashes were verified: every manifest entry matches the baseline copy.
	for _, f := range bl.Manifest.Files {
		sum, err := hashFile(filepath.Join(b.Root, id, filepath.FromSlash(f.Path)))
		if err != nil {
			t.Fatal(err)
		}
		if sum != f.SHA256 {
			t.Fatalf("%s: %s != %s", f.Path, sum, f.SHA256)
		}
	}

	// A live session lock refuses the capture.
	writeFixtureFile(t, filepath.Join(root, "world", "session.lock"), "locked")
	if _, err := b.CaptureExternalStopped(context.Background(), root, profile); err == nil {
		t.Fatal("session.lock must refuse the capture")
	}
	os.Remove(filepath.Join(root, "world", "session.lock"))

	// A listening server port refuses the capture.
	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if _, err := b.CaptureExternalStopped(context.Background(), root, profile); err == nil {
		t.Fatal("a listening server port must refuse the capture")
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM baselines`); n != 1 {
		t.Fatalf("baselines=%d, refused captures must not register", n)
	}
}

// TestCaptureExternalStoppedHonorsContext: the external capture runs on the
// caller's context, so a canceled migration aborts the copy instead of waiting
// for the whole server folder.
func TestCaptureExternalStoppedHonorsContext(t *testing.T) {
	b, _ := newBaselineStore(t)
	root := t.TempDir()
	port := freePort(t)
	writeFixtureFile(t, filepath.Join(root, "server.properties"), "level-name=world\nserver-port="+strconv.Itoa(port)+"\n")
	writeFixtureFile(t, filepath.Join(root, "world", "level.dat"), "world")
	writeFixtureFile(t, filepath.Join(root, "world", "region", "r.0.0.mca"), "region")
	writeFixtureFile(t, filepath.Join(root, "plugins", "Foo", "data.yml"), "data")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	copied := 0
	copyFileHook = func(string, string) error {
		copied++
		if copied == 1 {
			cancel()
		}
		return nil
	}
	defer func() { copyFileHook = nil }()

	if _, err := b.CaptureExternalStopped(ctx, root, CaptureProfile{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

// TestCaptureRefusesReparsePoint (#217): a junction inside the server tree is
// not traversed by the walk, so capturing it would silently omit its content
// while a restore would destroy the link. The capture must fail closed.
func TestCaptureRefusesReparsePoint(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("junction test is windows-only")
	}
	b, db := newBaselineStore(t)
	inst := captureFixture(t, b, db)
	outside := t.TempDir()
	writeFixtureFile(t, filepath.Join(outside, "content.dat"), "not reachable after restore")
	link := filepath.Join(inst.ServerDir(), "world", "linked")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, outside).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J: %v\n%s", err, out)
	}

	_, err := b.CaptureStopped(context.Background(), inst.ID, KindSnapshot)
	if err == nil || !strings.Contains(err.Error(), "linked") {
		t.Fatalf("err = %v, want a refusal naming the reparse point", err)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM baselines`); n != 0 {
		t.Fatalf("baselines=%d, a refused capture must not register", n)
	}
}

// TestResolveWorldDirsPropagatesReadError (#61): an unreadable
// server.properties must not silently fall back to level-name=world.
func TestResolveWorldDirsPropagatesReadError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod-based unreadable file test is POSIX-only")
	}
	root := t.TempDir()
	path := filepath.Join(root, "server.properties")
	if err := os.WriteFile(path, []byte("level-name=custom\n"), 0o000); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveWorldDirs(root); err == nil {
		t.Fatal("unreadable server.properties silently fell back to world")
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	// Missing properties are fine (default world), but no nonexistent dir is returned.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if dirs, err := resolveWorldDirs(root); err != nil || len(dirs) != 0 {
		t.Fatalf("missing properties: dirs=%v err=%v", dirs, err)
	}
}
