package instance_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"mctest/internal/baseline"
	"mctest/internal/daemon/auth"
	"mctest/internal/fsutil"
	"mctest/internal/instance"
	"mctest/internal/store"
)

// resetFixture is a STOPPED instance with a real server tree, a port
// reservation and fake job/port/snapshot seams.
type resetFixture struct {
	t         *testing.T
	ctx       context.Context
	db        *sql.DB
	root      string
	id        string
	serverDir string
	lc        *instance.Lifecycle
	r         *instance.Reset

	jobPIDs   []uint32
	busy      map[int]bool
	snapCalls []string
	snapErr   error
	// onSnapshot runs inside the fake safety snapshot, i.e. between the
	// preflight and the deletion boundary.
	onSnapshot func()
}

func newResetFixture(t *testing.T) *resetFixture {
	t.Helper()
	root := t.TempDir()
	s, err := store.Open(filepath.Join(root, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	f := &resetFixture{
		t:    t,
		ctx:  auth.WithInternalPrincipal(context.Background(), "reset-test"),
		db:   s.DB(),
		root: root,
		id:   "inst-1",
		busy: map[int]bool{},
	}
	f.serverDir = filepath.Join(root, "instances", f.id, "server")
	for _, d := range []string{
		filepath.Join(f.serverDir, "world", "region"),
		filepath.Join(f.serverDir, "world_nether", "DIM-1"),
		filepath.Join(f.serverDir, "world_the_end", "DIM1"),
		filepath.Join(f.serverDir, "logs"),
		filepath.Join(f.serverDir, "plugins", "Essentials", "userdata"),
		filepath.Join(f.serverDir, "config"),
	} {
		mustMkdirAll(t, d)
	}
	for rel, content := range map[string]string{
		filepath.Join("world", "level.dat"):                         "level",
		filepath.Join("world", "region", "r.0.0.mca"):               "region",
		filepath.Join("world_nether", "DIM-1", "region.mca"):        "nether",
		filepath.Join("world_the_end", "DIM1", "region.mca"):        "end",
		filepath.Join("logs", "latest.log"):                         "log",
		filepath.Join("plugins", "Essentials", "userdata", "x.yml"): "data",
		filepath.Join("plugins", "Foo.jar"):                         "jar",
		filepath.Join("config", "mctest.yml"):                       "cfg",
		"server.properties":                                         "level-name=world\n",
		"ops.json":                                                  "[]",
	} {
		mustWriteFile(t, filepath.Join(f.serverDir, rel), content)
	}

	if _, err := f.db.Exec(`INSERT INTO instances(id, state, category, owner, cleanup_policy, heap_mb, dir, slot)
		VALUES (?,?,?,?,?,?,?,?)`, f.id, "STOPPED", "temporary", "user", "preserve-manual", 1024,
		filepath.Join(root, "instances", f.id), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`INSERT INTO ports(instance_id, slot, game, devmcp, paperws) VALUES (?,?,?,?,?)`,
		f.id, 1, 25566, 25374, 25575); err != nil {
		t.Fatal(err)
	}

	pm, err := instance.NewPorts(8)
	if err != nil {
		t.Fatal(err)
	}
	f.lc = instance.NewLifecycle(f.db, pm, instance.LifecycleConfig{
		PortPoolSize: 8, RAMBudgetMB: 8192, DiskBudgetBytes: 20 << 30,
		MaxConcurrentInstances: 3, DefaultHeapMB: 1024, MinHeapMB: 512,
	})
	f.r = f.newReset()
	return f
}

// newReset builds a Reset over the fixture's fakes. Job, ports and the safety
// snapshot are seams: the real job lookup, bind test and baseline capture are
// heavy and platform dependent.
func (f *resetFixture) newReset() *instance.Reset {
	return instance.NewReset(f.lc, instance.ResetConfig{
		JobPIDs: func(string) ([]uint32, error) { return f.jobPIDs, nil },
		PortFree: func(port int) error {
			if f.busy[port] {
				return errors.New("address already in use")
			}
			return nil
		},
		SafetySnapshot: func(_ context.Context, id, kind string) error {
			f.snapCalls = append(f.snapCalls, id+":"+kind)
			if f.onSnapshot != nil {
				f.onSnapshot()
			}
			return f.snapErr
		},
	})
}

func (f *resetFixture) worldFile(rel ...string) string {
	return filepath.Join(append([]string{f.serverDir, "world"}, rel...)...)
}

func mustMkdirAll(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func mustExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("%s should exist: %v", path, err)
	}
}

func mustNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("%s should be gone, err = %v", path, err)
	}
}

// TestLevelNameEscapeRefusedBeforeDelete: a level-name that leaves the server
// root is PATH_ESCAPE and nothing outside is touched.
func TestLevelNameEscapeRefusedBeforeDelete(t *testing.T) {
	f := newResetFixture(t)
	outside := filepath.Join(f.root, "instances", "outside")
	marker := filepath.Join(outside, "marker.txt")
	mustWriteFile(t, marker, "keep")
	mustWriteFile(t, filepath.Join(f.serverDir, "server.properties"), `level-name=..\..\outside`+"\n")

	err := f.r.WorldReset(f.ctx, f.id, false, nil)
	if got := auth.CodeOf(err); got != "PATH_ESCAPE" {
		t.Fatalf("err = %v (code %q), want PATH_ESCAPE", err, got)
	}
	mustExist(t, marker)
	mustExist(t, f.worldFile("level.dat"))
	if len(f.snapCalls) != 0 {
		t.Errorf("safety snapshot ran despite an invalid plan: %v", f.snapCalls)
	}
}

// TestWorldResetKeepsPluginsConfig: world, dimensions and logs go; plugins,
// config, server.properties and ops.json stay.
func TestWorldResetKeepsPluginsConfig(t *testing.T) {
	f := newResetFixture(t)
	if err := f.r.WorldReset(f.ctx, f.id, false, nil); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"world", "world_nether", "world_the_end", "logs"} {
		mustNotExist(t, filepath.Join(f.serverDir, rel))
	}
	for _, rel := range []string{
		filepath.Join("plugins", "Essentials", "userdata", "x.yml"),
		filepath.Join("plugins", "Foo.jar"),
		filepath.Join("config", "mctest.yml"),
		"server.properties",
		"ops.json",
	} {
		mustExist(t, filepath.Join(f.serverDir, rel))
	}
	if len(f.snapCalls) != 1 || f.snapCalls[0] != f.id+":pre-reset" {
		t.Errorf("snapCalls = %v, want exactly one pre-reset capture", f.snapCalls)
	}
}

// TestResetPreflight: every refusal happens before any deletion.
func TestResetPreflight(t *testing.T) {
	t.Run("not stopped", func(t *testing.T) {
		f := newResetFixture(t)
		if _, err := f.db.Exec(`UPDATE instances SET state = 'READY' WHERE id = ?`, f.id); err != nil {
			t.Fatal(err)
		}
		err := f.r.WorldReset(f.ctx, f.id, false, nil)
		if got := auth.CodeOf(err); got != "INVALID_STATE" {
			t.Fatalf("err = %v (code %q), want INVALID_STATE", err, got)
		}
		mustExist(t, f.worldFile("level.dat"))
	})

	t.Run("job holds processes", func(t *testing.T) {
		f := newResetFixture(t)
		f.jobPIDs = []uint32{4242}
		err := f.r.WorldReset(f.ctx, f.id, false, nil)
		if got := auth.CodeOf(err); got != "SERVER_RUNNING" {
			t.Fatalf("err = %v (code %q), want SERVER_RUNNING", err, got)
		}
		if !strings.Contains(err.Error(), "4242") {
			t.Errorf("error does not name the process: %v", err)
		}
		mustExist(t, f.worldFile("level.dat"))
	})

	for _, port := range []int{25566, 25374, 25575} {
		t.Run("port "+strconv.Itoa(port)+" occupied", func(t *testing.T) {
			f := newResetFixture(t)
			f.busy[port] = true
			err := f.r.WorldReset(f.ctx, f.id, false, nil)
			if got := auth.CodeOf(err); got != "PORT_UNAVAILABLE" {
				t.Fatalf("err = %v (code %q), want PORT_UNAVAILABLE", err, got)
			}
			if !strings.Contains(err.Error(), strconv.Itoa(port)) {
				t.Errorf("error does not name port %d: %v", port, err)
			}
			mustExist(t, f.worldFile("level.dat"))
		})
	}

	t.Run("safety snapshot fails", func(t *testing.T) {
		f := newResetFixture(t)
		f.snapErr = errors.New("capture verify failed")
		err := f.r.WorldReset(f.ctx, f.id, false, nil)
		if err == nil || !strings.Contains(err.Error(), "capture verify failed") {
			t.Fatalf("err = %v, want the snapshot failure", err)
		}
		if len(f.snapCalls) != 1 {
			t.Errorf("snapCalls = %v, want one attempted capture", f.snapCalls)
		}
		mustExist(t, f.worldFile("level.dat"))
	})

	t.Run("clear plugin data confirmation mismatch", func(t *testing.T) {
		f := newResetFixture(t)
		wrong := []string{
			filepath.Join(f.serverDir, "plugins", "Essentials"),
			filepath.Join(f.serverDir, "plugins", "Other"),
		}
		err := f.r.WorldReset(f.ctx, f.id, true, wrong)
		if got := auth.CodeOf(err); got != "INVALID_REQUEST" {
			t.Fatalf("err = %v (code %q), want INVALID_REQUEST", err, got)
		}
		for _, want := range []string{"Essentials", "Other"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error does not list %q (both sets must be shown): %v", want, err)
			}
		}
		mustExist(t, filepath.Join(f.serverDir, "plugins", "Essentials", "userdata", "x.yml"))
		mustExist(t, f.worldFile("level.dat"))
		if len(f.snapCalls) != 0 {
			t.Errorf("safety snapshot ran despite a refused confirmation: %v", f.snapCalls)
		}
	})

	t.Run("clear plugin data exact match", func(t *testing.T) {
		f := newResetFixture(t)
		second := filepath.Join(f.serverDir, "plugins", "WorldGuard")
		mustMkdirAll(t, second)
		// Order-insensitive: the confirmation may list the dirs in any order.
		confirmed := []string{second, filepath.Join(f.serverDir, "plugins", "Essentials")}
		if err := f.r.WorldReset(f.ctx, f.id, true, confirmed); err != nil {
			t.Fatal(err)
		}
		mustNotExist(t, filepath.Join(f.serverDir, "plugins", "Essentials"))
		mustNotExist(t, second)
		mustExist(t, filepath.Join(f.serverDir, "plugins", "Foo.jar"))
		mustNotExist(t, filepath.Join(f.serverDir, "world"))
	})
}

// TestOneEscapingCandidateAbortsAll: one bad candidate aborts the whole plan,
// so the valid world is not partially deleted.
func TestOneEscapingCandidateAbortsAll(t *testing.T) {
	f := newResetFixture(t)
	outside := filepath.Join(f.root, "instances", "outside")
	marker := filepath.Join(outside, "precious.txt")
	mustWriteFile(t, marker, "keep")
	mustWriteFile(t, filepath.Join(f.serverDir, "bukkit.yml"),
		"worlds:\n  world:\n    seed: 1\n  ..\\..\\outside:\n    seed: 2\n")

	err := f.r.WorldReset(f.ctx, f.id, false, nil)
	if got := auth.CodeOf(err); got != "PATH_ESCAPE" {
		t.Fatalf("err = %v (code %q), want PATH_ESCAPE", err, got)
	}
	mustExist(t, f.worldFile("level.dat"))
	mustExist(t, marker)
	if len(f.snapCalls) != 0 {
		t.Errorf("safety snapshot ran despite an invalid plan: %v", f.snapCalls)
	}
}

// TestPlanWorldDirsDiscoversBukkitWorldsAndContainer: bukkit.yml world keys
// resolve under the configured world container, which is itself a candidate;
// a same-named dir in the server root is not a world.
func TestPlanWorldDirsDiscoversBukkitWorldsAndContainer(t *testing.T) {
	f := newResetFixture(t)
	container := filepath.Join(f.serverDir, "worlds")
	mustMkdirAll(t, filepath.Join(container, "alpha"))
	mustMkdirAll(t, filepath.Join(f.serverDir, "alpha"))
	mustWriteFile(t, filepath.Join(f.serverDir, "bukkit.yml"),
		"settings:\n  world-container: worlds\n  allow-end: true\nworlds:\n  alpha:\n    seed: 1\n")

	got, err := f.r.PlanWorldDirs(f.serverDir, "world")
	if err != nil {
		t.Fatal(err)
	}
	gotSet := map[string]bool{}
	for _, p := range got {
		gotSet[strings.ToLower(p)] = true
	}
	for _, want := range []string{filepath.Join(container, "alpha"), container} {
		c, err := fsutil.CanonicalPath(want)
		if err != nil {
			t.Fatal(err)
		}
		if !gotSet[strings.ToLower(c)] {
			t.Errorf("plan %v misses %q", got, want)
		}
	}
	rootAlpha, err := fsutil.CanonicalPath(filepath.Join(f.serverDir, "alpha"))
	if err != nil {
		t.Fatal(err)
	}
	if gotSet[strings.ToLower(rootAlpha)] {
		t.Errorf("plan %v included the server-root alpha, which is not a world", got)
	}
}

// TestSafetySnapshotCreatedAndCounted: the pre-reset snapshot is a real,
// verified baseline of the world, taken before deletion, and it counts against
// retention like any other baseline.
func TestSafetySnapshotCreatedAndCounted(t *testing.T) {
	f := newResetFixture(t)
	b := &baseline.Baselines{DB: f.db, Root: filepath.Join(f.root, "baselines"), DataRoot: f.root}
	var requested []string
	f.r = instance.NewReset(f.lc, instance.ResetConfig{
		JobPIDs:  func(string) ([]uint32, error) { return nil, nil },
		PortFree: func(int) error { return nil },
		SafetySnapshot: func(ctx context.Context, id, kind string) error {
			requested = append(requested, kind)
			// The baselines schema has exactly two kinds (§14); the pre-reset
			// safety snapshot is a world snapshot labeled by the seam.
			_, err := b.CaptureStopped(ctx, id, baseline.KindSnapshot)
			return err
		},
	})
	old := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)
	if _, err := f.db.Exec(`INSERT INTO baselines(id, kind, state, instance_id, owner, dir, manifest_json, created_at)
		VALUES ('bl-old','snapshot','READY',NULL,'user','','{}',?)`, old); err != nil {
		t.Fatal(err)
	}

	if err := f.r.WorldReset(f.ctx, f.id, false, nil); err != nil {
		t.Fatal(err)
	}
	if len(requested) != 1 || requested[0] != "pre-reset" {
		t.Fatalf("safety snapshot requested as %v, want exactly one pre-reset capture", requested)
	}

	var id string
	if err := f.db.QueryRow(`SELECT id FROM baselines WHERE id <> 'bl-old'`).Scan(&id); err != nil {
		t.Fatalf("no safety snapshot row: %v", err)
	}
	bl, err := b.Get(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(bl.Manifest.WorldDirs) == 0 {
		t.Error("the pre-reset snapshot captured no world dirs: it must run before deletion")
	}

	ret := &baseline.Retention{Baselines: b, MaxCount: 1}
	pruned, err := ret.Prune(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pruned) != 1 || pruned[0] != "bl-old" {
		t.Fatalf("pruned = %v, want the older baseline: the safety snapshot counts against the cap", pruned)
	}
	if _, err := b.Get(f.ctx, id); err != nil {
		t.Errorf("the pre-reset safety snapshot was pruned: %v", err)
	}
}

// TestResetAbortsWhenStateChangesDuringSnapshot: a start that slips in while
// the safety snapshot runs must abort the reset before any delete.
func TestResetAbortsWhenStateChangesDuringSnapshot(t *testing.T) {
	f := newResetFixture(t)
	f.onSnapshot = func() {
		if _, err := f.db.Exec(`UPDATE instances SET state = 'STARTING' WHERE id = ?`, f.id); err != nil {
			t.Errorf("flip state: %v", err)
		}
	}
	err := f.r.WorldReset(f.ctx, f.id, false, nil)
	if got := auth.CodeOf(err); got != "INVALID_STATE" {
		t.Fatalf("err = %v (code %q), want INVALID_STATE", err, got)
	}
	mustExist(t, f.worldFile("level.dat"))
	mustExist(t, filepath.Join(f.serverDir, "logs", "latest.log"))
	mustExist(t, filepath.Join(f.serverDir, "plugins", "Essentials", "userdata", "x.yml"))
}

// TestWorldResetDoesNotHoldLifecycleLock: the safety snapshot and the deletion
// run outside the daemon-wide lock, and the instance stays claimed meanwhile so
// a destroy cannot race the reset's deletion (#167).
func TestWorldResetDoesNotHoldLifecycleLock(t *testing.T) {
	f := newResetFixture(t)
	inSnapshot := make(chan struct{})
	release := make(chan struct{})
	f.onSnapshot = func() {
		close(inSnapshot)
		<-release
	}
	done := make(chan error, 1)
	go func() { done <- f.r.WorldReset(f.ctx, f.id, false, nil) }()
	<-inSnapshot

	destroyRes := make(chan error, 1)
	go func() {
		_, err := f.lc.Destroy(f.ctx, f.id)
		destroyRes <- err
	}()
	select {
	case err := <-destroyRes:
		if got := auth.CodeOf(err); got != "INVALID_STATE" {
			t.Errorf("destroy during reset: err = %v (code %q), want INVALID_STATE", err, got)
		}
	case <-time.After(2 * time.Second):
		close(release)
		<-done
		t.Fatal("destroy blocked behind WorldReset: the daemon-wide lock is held during the safety snapshot")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	mustNotExist(t, filepath.Join(f.serverDir, "world"))
}

// TestDeleteBoundaryPreservesWorldOnError: a failure before the boundary (the
// safety snapshot) leaves the world complete; a failure after it reports what
// was deleted and what remains.
func TestDeleteBoundaryPreservesWorldOnError(t *testing.T) {
	t.Run("failure before the boundary", func(t *testing.T) {
		f := newResetFixture(t)
		f.snapErr = errors.New("snapshot verify failed")
		if err := f.r.WorldReset(f.ctx, f.id, false, nil); err == nil {
			t.Fatal("want an error")
		}
		mustExist(t, f.worldFile("level.dat"))
		mustExist(t, f.worldFile("region", "r.0.0.mca"))
	})

	t.Run("failure after the boundary", func(t *testing.T) {
		f := newResetFixture(t)
		world := filepath.Join(f.serverDir, "world")
		worldCanon, err := fsutil.CanonicalPath(world)
		if err != nil {
			t.Fatal(err)
		}
		// Re-create a file in the world root right before its final removal:
		// the directory can no longer be removed, a deterministic mid-delete
		// failure that does not depend on platform locking.
		fsutil.SetPreDeleteHookForTest(func(path string) {
			if strings.EqualFold(path, worldCanon) {
				_ = os.WriteFile(filepath.Join(world, "late.txt"), []byte("late"), 0o644)
			}
		})
		defer fsutil.SetPreDeleteHookForTest(nil)

		err = f.r.WorldReset(f.ctx, f.id, false, nil)
		var pe *fsutil.PartialDeleteError
		if !errors.As(err, &pe) {
			t.Fatalf("err = %T %v, want *PartialDeleteError", err, err)
		}
		if len(pe.Deleted) == 0 {
			t.Error("no deleted entries reported")
		}
		if !strings.Contains(strings.Join(pe.Remaining, ";"), "world") {
			t.Errorf("remaining = %v, want the world dir", pe.Remaining)
		}
		mustNotExist(t, f.worldFile("level.dat"))
	})
}
