package instance

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mctest/internal/daemon/auth"
	"mctest/internal/store"
)

func newTestDB(t *testing.T) (*sql.DB, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s.DB(), dir
}

func testLifecycle(t *testing.T, db *sql.DB, cfg LifecycleConfig) *Lifecycle {
	t.Helper()
	if cfg.PortPoolSize == 0 {
		cfg.PortPoolSize = 8
	}
	if cfg.RAMBudgetMB == 0 {
		cfg.RAMBudgetMB = 8192
	}
	if cfg.DiskBudgetBytes == 0 {
		cfg.DiskBudgetBytes = 20 << 30
	}
	if cfg.MaxConcurrentInstances == 0 {
		cfg.MaxConcurrentInstances = 3
	}
	if cfg.DefaultHeapMB == 0 {
		cfg.DefaultHeapMB = 1024
	}
	if cfg.MinHeapMB == 0 {
		cfg.MinHeapMB = 512
	}
	pm, err := NewPorts(cfg.PortPoolSize)
	if err != nil {
		t.Fatal(err)
	}
	// Lifecycle tests drive fake processes: never let a real host port decide
	// whether a start succeeds (a leftover server on 25567 turns the test into
	// a hang). The real bind check is covered by ports_test.
	pm.bind = func(int) error { return nil }
	return NewLifecycle(db, pm, cfg)
}

func internalCtx() context.Context {
	return auth.WithInternalPrincipal(context.Background(), "test")
}

func seedInstance(t *testing.T, db *sql.DB, id string, st State, cat Category, owner string, pol Policy, dir string) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO instances(id, state, category, owner, cleanup_policy, heap_mb, dir)
		VALUES (?,?,?,?,?,?,?)`, id, string(st), string(cat), owner, string(pol), 1024, dir)
	if err != nil {
		t.Fatalf("seed instance %s: %v", id, err)
	}
}

func seedOperation(t *testing.T, db *sql.DB, id, kind, instanceID, state, intent string) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO operations(id, kind, instance_id, state, desired_terminal_action)
		VALUES (?,?,?,?,?)`, id, kind, instanceID, state, intent)
	if err != nil {
		t.Fatalf("seed operation %s: %v", id, err)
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

func instanceState(t *testing.T, db *sql.DB, id string) State {
	t.Helper()
	var s string
	if err := db.QueryRow(`SELECT state FROM instances WHERE id=?`, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return State(s)
}

func operationState(t *testing.T, db *sql.DB, id string) string {
	t.Helper()
	var s string
	if err := db.QueryRow(`SELECT state FROM operations WHERE id=?`, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

type fakeProcess struct{}

func (fakeProcess) PID() uint32                  { return 4242 }
func (fakeProcess) WaitExit(time.Duration) error { return nil }
func (fakeProcess) KillJob() error               { return nil }
func (fakeProcess) Close()                       {}

func fakeHooks(cfg *LifecycleConfig) {
	cfg.StartProcess = func(context.Context, Instance) (Process, error) { return &fakeProcess{}, nil }
	cfg.StopProcess = func(context.Context, Process, time.Duration) error { return nil }
}

// liveHooks makes cfg start a process that stays alive until its done channel
// is closed, so tests can exercise a running server without a JVM. Each start
// gets a fresh process; the test cleanup closes them so watchers exit.
func liveHooks(cfg *LifecycleConfig, t *testing.T) {
	t.Helper()
	cfg.StartProcess = func(context.Context, Instance) (Process, error) {
		p := &gatedProcess{done: make(chan struct{})}
		t.Cleanup(p.exit)
		return p, nil
	}
}

// exitOnStopHooks combines liveHooks with a console-stop seam that really
// exits the process, so stop/destroy paths complete in tests.
func exitOnStopHooks(cfg *LifecycleConfig, t *testing.T) {
	t.Helper()
	liveHooks(cfg, t)
	cfg.StopProcess = func(_ context.Context, p Process, timeout time.Duration) error {
		gp, ok := p.(*gatedProcess)
		if !ok {
			return errors.New("unexpected process type")
		}
		gp.exit()
		return nil
	}
}

func TestDestroyStopFailureDoesNotDelete(t *testing.T) {
	db, root := newTestDB(t)
	dir := filepath.Join(root, "instances", "inst-1")
	world := filepath.Join(dir, "server", "world", "level.dat")
	if err := os.MkdirAll(filepath.Dir(world), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(world, []byte("world"), 0o644); err != nil {
		t.Fatal(err)
	}
	seedInstance(t, db, "inst-1", STOPPED, Temporary, "user", Immediate, dir)

	cfg := LifecycleConfig{}
	liveHooks(&cfg, t)
	cfg.StopProcess = func(context.Context, Process, time.Duration) error {
		return errors.New("stop failed")
	}
	l := testLifecycle(t, db, cfg)
	ctx := internalCtx()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.ports.AllocateTx(ctx, tx, "inst-1"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Start(ctx, "inst-1"); err != nil {
		t.Fatalf("start: %v", err)
	}

	op, err := l.Destroy(ctx, "inst-1")
	if err != nil {
		t.Fatalf("Destroy must report the failure on the operation, not as a transport error: %v", err)
	}
	if op.State != OpFailed || op.Error == nil {
		t.Fatalf("destroy after failed stop = %+v, want failed operation (never overwritten to succeeded)", op)
	}
	if got := instanceState(t, db, "inst-1"); got == DELETED {
		t.Fatal("destroy deleted the instance even though stopping failed")
	}
	if _, err := os.Stat(world); err != nil {
		t.Fatalf("destroy deleted world files even though stopping failed: %v", err)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM ports WHERE instance_id='inst-1'`); n != 1 {
		t.Fatalf("port row count = %d, want 1 (no cleanup after failed stop)", n)
	}
	if len(l.procs) != 1 {
		t.Fatalf("tracked process handles = %d, want 1 kept for retry", len(l.procs))
	}
}

// TestRestartStopFailureDoesNotStartSecondProcess: a Restart whose stop fails
// reports the failure on the operation, never starts a second process and
// keeps the tracked handle. The process must be alive before the restart, or
// the watcher could mark the instance FAILED first and Restart would refuse it
// up front instead of reaching the failing stop.
func TestRestartStopFailureDoesNotStartSecondProcess(t *testing.T) {
	db, root := newTestDB(t)
	dir := filepath.Join(root, "instances", "inst-1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	seedInstance(t, db, "inst-1", STOPPED, Temporary, "user", Immediate, dir)

	proc := &trackedProcess{done: make(chan struct{})}
	t.Cleanup(proc.exit)
	starts := 0
	cfg := LifecycleConfig{
		StartProcess: func(context.Context, Instance) (Process, error) {
			starts++
			return proc, nil
		},
	}
	l := testLifecycle(t, db, cfg)
	ctx := internalCtx()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.ports.AllocateTx(ctx, tx, "inst-1"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if op, err := l.Start(ctx, "inst-1"); err != nil || op.State != OpSucceeded {
		t.Fatalf("start: op=%+v err=%v", op, err)
	}
	if got := instanceState(t, db, "inst-1"); got != READY {
		t.Fatalf("state before restart = %s, want READY", got)
	}

	l.cfg.StopProcess = func(context.Context, Process, time.Duration) error {
		return errors.New("stop failed")
	}
	op, err := l.Restart(ctx, "inst-1")
	if err != nil {
		t.Fatalf("Restart must report the failure on the operation: %v", err)
	}
	if op.State != OpFailed || op.Error == nil {
		t.Fatalf("restart after failed stop = %+v, want failed operation with a report", op)
	}
	if starts != 1 {
		t.Fatalf("restart started %d processes, want no second start", starts)
	}
	if l.procs["inst-1"] != proc {
		t.Fatal("restart overwrote the tracked process handle")
	}
}

// TestRestartRefusesFailedWithTrackedHandle documents the split: FAILED is
// recovered with Start (which retries the tracked stop) or Destroy, never with
// Restart. Restart must refuse it up front and leave the handle untouched
// (#162).
func TestRestartRefusesFailedWithTrackedHandle(t *testing.T) {
	db, root := newTestDB(t)
	dir := filepath.Join(root, "instances", "inst-1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	seedInstance(t, db, "inst-1", FAILED, Temporary, "user", Immediate, dir)

	proc := &trackedProcess{done: make(chan struct{})}
	t.Cleanup(proc.exit)
	starts := 0
	l := testLifecycle(t, db, LifecycleConfig{
		StartProcess: func(context.Context, Instance) (Process, error) {
			starts++
			return proc, nil
		},
	})
	l.procs["inst-1"] = proc

	if _, err := l.Restart(internalCtx(), "inst-1"); auth.CodeOf(err) != "INVALID_STATE" {
		t.Fatalf("Restart(FAILED) error = %v, want INVALID_STATE", err)
	}
	if starts != 0 {
		t.Fatalf("refused restart started %d processes", starts)
	}
	if l.procs["inst-1"] != proc {
		t.Fatal("refused restart dropped the tracked handle")
	}
}

func TestTransitionTable(t *testing.T) {
	cases := []struct {
		from State
		ev   Event
		to   State
		ok   bool
	}{
		{STOPPED, EvStart, STARTING, true},
		{READY, EvStopReq, STOPPING, true},
		{READY, EvDestroy, STOPPING, true}, // durable intent: stop first
		{READY, EvCleanup, CLEANUP, false}, // no shortcut from READY
		{STOPPING, EvExited, STOPPED, true},
		{STOPPED, EvDestroyIntent, CLEANUP, true}, // intent applied after exit
		{CLEANUP, EvCleanupErr, CLEANUP_FAILED, true},
		{CLEANUP_FAILED, EvRetryCleanup, CLEANUP, true},
		{STARTING, EvReadinessOK, READY, true},
		{READY, EvCrash, FAILED, true},
		{FAILED, EvRetryStart, STARTING, true},
	}
	for _, c := range cases {
		got, err := Next(c.from, c.ev)
		if c.ok {
			if err != nil {
				t.Errorf("Next(%s, %s) error: %v", c.from, c.ev, err)
				continue
			}
			if got != c.to {
				t.Errorf("Next(%s, %s) = %s, want %s", c.from, c.ev, got, c.to)
			}
		} else if err == nil {
			t.Errorf("Next(%s, %s) = %s, want refusal", c.from, c.ev, got)
		} else if auth.CodeOf(err) != "INVALID_STATE" {
			t.Errorf("Next(%s, %s) error code = %q, want INVALID_STATE", c.from, c.ev, auth.CodeOf(err))
		}
	}
}

func TestAgentCreateSucceeds(t *testing.T) {
	db, _ := newTestDB(t)
	l := testLifecycle(t, db, LifecycleConfig{})
	seedCredential(t, db, "agent-1", "agent")
	seedSession(t, db, "sess-1", "agent-1", "agent:agent-1:sess-1")

	op, err := l.Create(agentCtx("agent-1", "sess-1"), CreateRequest{HeapMB: 1024, Autostart: false})
	if err != nil {
		t.Fatalf("legitimate agent create: %v", err)
	}
	if op.Kind != "create" || op.State != OpSucceeded {
		t.Fatalf("operation = kind %q state %q, want create/succeeded", op.Kind, op.State)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM reservations WHERE released_at IS NULL`); n != 1 {
		t.Fatalf("held reservations = %d, want 1 (the reservation must be committed)", n)
	}
	var owner, category, state string
	if err := db.QueryRow(`SELECT owner, category, state FROM instances WHERE id=?`, op.InstanceID).
		Scan(&owner, &category, &state); err != nil {
		t.Fatal(err)
	}
	if owner != "agent:agent-1:sess-1" || category != string(Temporary) || state != string(STOPPED) {
		t.Fatalf("instance = owner %q category %q state %q", owner, category, state)
	}
}

func TestStopFailureSurfacesError(t *testing.T) {
	db, root := newTestDB(t)
	dir := filepath.Join(root, "instances", "inst-1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	seedInstance(t, db, "inst-1", STOPPED, Temporary, "user", Immediate, dir)

	// A live process keeps the instance READY: an immediately-exiting fake
	// would race the watcher into FAILED and Stop would be refused instead.
	proc := &trackedProcess{done: make(chan struct{})}
	t.Cleanup(proc.exit)
	cfg := LifecycleConfig{
		StartProcess: func(context.Context, Instance) (Process, error) { return proc, nil },
	}
	l := testLifecycle(t, db, cfg)
	ctx := internalCtx()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.ports.AllocateTx(ctx, tx, "inst-1"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if op, err := l.Start(ctx, "inst-1"); err != nil || op.State != OpSucceeded {
		t.Fatalf("start: op=%+v err=%v", op, err)
	}

	stopErr := errors.New("console stop failed")
	l.cfg.StopProcess = func(context.Context, Process, time.Duration) error { return stopErr }
	op, err := l.Stop(ctx, "inst-1")
	if err != nil {
		t.Fatalf("Stop must report the failure on the operation, not as a transport error: %v", err)
	}
	if op.State != OpFailed || op.Error == nil {
		t.Fatalf("failing stop produced %+v, want a failed operation with a report", op)
	}
	if !strings.Contains(op.Error.Message, stopErr.Error()) {
		t.Fatalf("report %q does not carry the stop error", op.Error.Message)
	}
	if got := instanceState(t, db, "inst-1"); got != FAILED {
		t.Fatalf("instance state = %s, want FAILED (never a false success)", got)
	}
}

// TestStopTransitionsToStopped: a READY instance whose process stops cleanly
// transitions to STOPPED and releases the tracked process handle (#2).
func TestStopTransitionsToStopped(t *testing.T) {
	db, root := newTestDB(t)
	dir := filepath.Join(root, "instances", "inst-1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	seedInstance(t, db, "inst-1", STOPPED, Temporary, "user", Immediate, dir)

	released := make(chan struct{})
	cfg := LifecycleConfig{}
	exitOnStopHooks(&cfg, t)
	origStop := cfg.StopProcess
	cfg.StopProcess = func(ctx context.Context, p Process, timeout time.Duration) error {
		if err := origStop(ctx, p, timeout); err != nil {
			return err
		}
		close(released)
		return nil
	}
	l := testLifecycle(t, db, cfg)
	ctx := internalCtx()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.ports.AllocateTx(ctx, tx, "inst-1"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Start(ctx, "inst-1"); err != nil {
		t.Fatalf("start: %v", err)
	}
	if got := instanceState(t, db, "inst-1"); got != READY {
		t.Fatalf("state = %s, want READY", got)
	}

	op, err := l.Stop(ctx, "inst-1")
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	if op.State != OpSucceeded {
		t.Fatalf("op = %s, want succeeded", op.State)
	}
	if got := instanceState(t, db, "inst-1"); got != STOPPED {
		t.Fatalf("state = %s, want STOPPED", got)
	}
	if len(l.procs) != 0 {
		t.Fatalf("procs = %d, want 0 (process released after stop)", len(l.procs))
	}
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("process was not released after stop")
	}
}

// TestStopDoesNotHoldLockDuringStop: the lifecycle lock is not held during the
// blocking process stop, so a stop on one instance does not block stops on
// other instances (#2).
func TestStopDoesNotHoldLockDuringStop(t *testing.T) {
	db, root := newTestDB(t)
	ids := []string{"inst-1", "inst-2"}
	for _, id := range ids {
		dir := filepath.Join(root, "instances", id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		seedInstance(t, db, id, STOPPED, Temporary, "user", Immediate, dir)
	}

	// StopProcess blocks until released, so we can observe lock contention.
	stopGate := make(chan struct{})
	var started sync.WaitGroup
	cfg := LifecycleConfig{}
	exitOnStopHooks(&cfg, t)
	origStop := cfg.StopProcess
	cfg.StopProcess = func(ctx context.Context, p Process, timeout time.Duration) error {
		started.Done() // StopProcess has been entered
		<-stopGate     // block until released
		return origStop(ctx, p, timeout)
	}
	l := testLifecycle(t, db, cfg)
	ctx := internalCtx()
	for _, id := range ids {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := l.ports.AllocateTx(ctx, tx, id); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if _, err := l.Start(ctx, id); err != nil {
			t.Fatalf("start %s: %v", id, err)
		}
	}

	started.Add(2)
	go func() { _, _ = l.Stop(ctx, "inst-1") }()
	go func() { _, _ = l.Stop(ctx, "inst-2") }()
	started.Wait() // both StopProcess calls entered: neither blocked on l.mu

	// Both instances must be STOPPING (stop in progress). If l.mu were held
	// during StopProcess, the second Stop would block here and started.Wait
	// would never return.
	for _, id := range ids {
		if got := instanceState(t, db, id); got != STOPPING {
			t.Fatalf("%s state = %s, want STOPPING (stop not blocked on lock)", id, got)
		}
	}

	close(stopGate) // release both stops
	time.Sleep(2 * time.Second)
	for _, id := range ids {
		if got := instanceState(t, db, id); got != STOPPED {
			t.Fatalf("%s state = %s, want STOPPED after stop released", id, got)
		}
	}
}

func TestOneMutatingOperationPerInstance(t *testing.T) {
	db, _ := newTestDB(t)
	seedInstance(t, db, "inst-1", STOPPED, Temporary, "user", Immediate, "")
	seedOperation(t, db, "op-1", "start", "inst-1", "queued", "none")

	if _, err := db.Exec(`INSERT INTO operations(id, kind, instance_id, state) VALUES ('op-2','start','inst-1','running')`); err == nil {
		t.Fatal("a second mutating operation for the same instance must be rejected by the partial unique index")
	}

	if _, err := db.Exec(`UPDATE operations SET state='succeeded' WHERE id='op-1'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO operations(id, kind, instance_id, state) VALUES ('op-2','start','inst-1','running')`); err != nil {
		t.Fatalf("after the first operation finished a new one must be allowed: %v", err)
	}
}

func TestDestroyIntentSurvivesCrash(t *testing.T) {
	db, root := newTestDB(t)
	l := testLifecycle(t, db, LifecycleConfig{})
	ctx := internalCtx()

	dir := filepath.Join(root, "instances", "inst-1")
	world := filepath.Join(dir, "server", "world", "level.dat")
	if err := os.MkdirAll(filepath.Dir(world), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(world, []byte("world"), 0o644); err != nil {
		t.Fatal(err)
	}
	seedInstance(t, db, "inst-1", READY, Temporary, "user", Immediate, dir)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.ports.AllocateTx(ctx, tx, "inst-1"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// The daemon crashed mid-stop: the instance is STOPPING with the durable
	// destroy intent persisted on both rows.
	seedOperation(t, db, "op-1", "destroy", "inst-1", "running", "destroy")
	if _, err := db.Exec(`UPDATE instances SET state='STOPPING', terminal_intent='destroy' WHERE id='inst-1'`); err != nil {
		t.Fatal(err)
	}

	// Restart: a fresh lifecycle over the same database resumes the intent.
	l2 := testLifecycle(t, db, LifecycleConfig{})
	op, err := l2.ResumeDestroy(ctx, "inst-1")
	if err != nil {
		t.Fatalf("ResumeDestroy: %v", err)
	}
	if op.State != OpSucceeded {
		t.Fatalf("operation state = %q, want succeeded", op.State)
	}
	if got := instanceState(t, db, "inst-1"); got != DELETED {
		t.Fatalf("instance state = %s, want DELETED", got)
	}
	if _, err := os.Stat(world); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("world file must be gone after destroy, stat err = %v", err)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM ports WHERE instance_id='inst-1'`); n != 0 {
		t.Fatalf("port row left after destroy: %d", n)
	}

	// A cleanup error is reported on a failed operation, never a silent
	// STOPPED orphan.
	dir2 := filepath.Join(root, "instances", "inst-2")
	if err := os.MkdirAll(dir2, 0o755); err != nil {
		t.Fatal(err)
	}
	seedInstance(t, db, "inst-2", CLEANUP, Temporary, "user", Immediate, dir2)
	seedOperation(t, db, "op-2", "destroy", "inst-2", "running", "destroy")
	l3 := testLifecycle(t, db, LifecycleConfig{
		RemoveInstanceDir: func(string) error { return fmt.Errorf("locked by another process") },
	})
	op2, err := l3.ResumeDestroy(ctx, "inst-2")
	if err != nil {
		t.Fatalf("ResumeDestroy cleanup error must be carried by the operation, got %v", err)
	}
	if op2.State != OpFailed || op2.Error == nil {
		t.Fatalf("cleanup failure must produce a failed operation with a report, got %+v", op2)
	}
	if got := instanceState(t, db, "inst-2"); got != CLEANUP_FAILED {
		t.Fatalf("instance state = %s, want CLEANUP_FAILED (never a silent STOPPED orphan)", got)
	}
	if !strings.Contains(op2.Error.Message, "locked by another process") {
		t.Fatalf("report must carry the cleanup error, got %q", op2.Error.Message)
	}
}

// TestDestroyDoesNotHoldWriteTxDuringRemoval (#33): removing a whole server
// tree can take minutes, and the store has one writer connection. While the
// instance directory is being removed, the port slot and reservation must
// already be released and another writer transaction must commit promptly
// instead of blocking behind the deletion.
func TestDestroyDoesNotHoldWriteTxDuringRemoval(t *testing.T) {
	db, root := newTestDB(t)
	ctx := internalCtx()
	id := "inst-remove"
	dir := filepath.Join(root, "instances", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	seedInstance(t, db, id, STOPPED, Temporary, "user", Immediate, dir)
	seedOperation(t, db, "op-seed", "create", id, OpSucceeded, "none")
	seedOperation(t, db, "op-destroy", "destroy", id, OpRunning, "destroy")
	if _, err := db.Exec(`INSERT INTO ports(instance_id, slot, game, devmcp, paperws) VALUES (?,1,25567,25375,25576)`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO reservations(id, instance_id, operation_id, heap_mb, non_heap_mb, disk_estimate_bytes, slot)
		VALUES ('res-1', ?, 'op-seed', 1024, 256, 100, 1)`, id); err != nil {
		t.Fatal(err)
	}

	var releasedBefore, slotsBefore int
	var concurrentErr error
	cfg := LifecycleConfig{RemoveInstanceDir: func(path string) error {
		// Any other writer must get through while the deletion runs.
		done := make(chan error, 1)
		go func() {
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				done <- err
				return
			}
			if _, err := tx.ExecContext(ctx, `UPDATE operations SET updated_at = updated_at WHERE id = 'op-seed'`); err != nil {
				_ = tx.Rollback()
				done <- err
				return
			}
			done <- tx.Commit()
		}()
		select {
		case concurrentErr = <-done:
		case <-time.After(2 * time.Second):
			concurrentErr = errors.New("a writer was blocked while the instance directory was being removed")
		}
		releasedBefore = countRows(t, db, `SELECT COUNT(*) FROM reservations WHERE instance_id = ? AND released_at IS NULL`, id)
		slotsBefore = countRows(t, db, `SELECT COUNT(*) FROM ports WHERE instance_id = ?`, id)
		return os.RemoveAll(path)
	}}
	l := testLifecycle(t, db, cfg)
	op, err := l.ResumeDestroy(ctx, id)
	if err != nil {
		t.Fatalf("ResumeDestroy: %v", err)
	}
	if op.State != OpSucceeded {
		t.Fatalf("destroy operation = %+v, want succeeded", op)
	}
	if concurrentErr != nil {
		t.Fatalf("writer during removal: %v", concurrentErr)
	}
	if releasedBefore != 0 || slotsBefore != 0 {
		t.Fatalf("during removal: held reservations=%d, port slots=%d; want quota already released", releasedBefore, slotsBefore)
	}
	if got := instanceState(t, db, id); got != DELETED {
		t.Fatalf("state = %s, want DELETED", got)
	}
}

func TestRestartNeverRunsSessionCleanup(t *testing.T) {
	db, root := newTestDB(t)
	dir := filepath.Join(root, "instances", "inst-1")
	world := filepath.Join(dir, "server", "world", "level.dat")
	if err := os.MkdirAll(filepath.Dir(world), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(world, []byte("world"), 0o644); err != nil {
		t.Fatal(err)
	}
	seedInstance(t, db, "inst-1", READY, Temporary, "user", Immediate, dir)

	cfg := LifecycleConfig{}
	liveHooks(&cfg, t)
	l := testLifecycle(t, db, cfg)
	ctx := internalCtx()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.ports.AllocateTx(ctx, tx, "inst-1"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	op, err := l.Restart(ctx, "inst-1")
	if err != nil {
		t.Fatalf("Restart: %v", err)
	}
	if op.Kind != "restart" || op.State != OpSucceeded {
		t.Fatalf("operation = kind %q state %q, want restart/succeeded", op.Kind, op.State)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM operations WHERE instance_id='inst-1'`); n != 1 {
		t.Fatalf("restart produced %d operations, want exactly 1", n)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM operations WHERE instance_id='inst-1' AND kind='cleanup'`); n != 0 {
		t.Fatalf("restart ran %d cleanup operations, want 0", n)
	}
	if _, err := os.Stat(world); err != nil {
		t.Fatalf("restart must not touch world files: %v", err)
	}
	if got := instanceState(t, db, "inst-1"); got != READY {
		t.Fatalf("instance state after restart = %s, want READY", got)
	}
}

// TestStartAfterReassignGlobal proves the cutover's slot-0 reassignment keeps
// the ports row keyed to the instance id: loadInstance and RecheckStartTx look
// it up by that id, so a migrated global can start (and reset) afterwards.
func TestStartAfterReassignGlobal(t *testing.T) {
	db, root := newTestDB(t)
	dir := filepath.Join(root, "instances", "i-new")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	seedInstance(t, db, "i-new", STOPPED, Temporary, "migration", PreserveManual, dir)

	cfg := LifecycleConfig{}
	fakeHooks(&cfg)
	l := testLifecycle(t, db, cfg)
	ctx := internalCtx()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.ports.AllocateTx(ctx, tx, "i-new"); err != nil {
		t.Fatal(err)
	}
	if _, err := l.ports.ReassignGlobalTx(ctx, tx, "i-new"); err != nil {
		t.Fatal(err)
	}
	// The saga records the slot on the instance row in the same transaction.
	if _, err := tx.ExecContext(ctx, `UPDATE instances SET slot = 0 WHERE id = 'i-new'`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	inst, err := loadInstance(ctx, db, "i-new")
	if err != nil {
		t.Fatal(err)
	}
	if inst.Slot.Index != 0 || inst.Slot.Game != 25566 {
		t.Fatalf("slot after reassign = %+v, want slot 0", inst.Slot)
	}

	tx, err = db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	err = l.RecheckStartTx(ctx, tx, "i-new")
	tx.Rollback()
	if err != nil {
		t.Fatalf("RecheckStartTx after reassign: %v", err)
	}

	// Start bind-tests the real slot-0 ports; skip when this host already
	// holds them (e.g. the real server is running) instead of touching it.
	for _, port := range []int{25566, 25374, 25575} {
		ln, lerr := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if lerr != nil {
			t.Skipf("slot-0 port %d is in use on this host", port)
		}
		ln.Close()
	}
	op, err := l.Start(ctx, "i-new")
	if err != nil {
		t.Fatalf("start after reassign: %v", err)
	}
	if op.State != OpSucceeded {
		t.Fatalf("start operation = %+v, want succeeded", op)
	}
}

// TestCreateHonoursStartGate: after a RECOVERED startup the gate must refuse
// creates too, not only starts - an autostart create launches directly.
func TestCreateHonoursStartGate(t *testing.T) {
	db, _ := newTestDB(t)
	l := testLifecycle(t, db, LifecycleConfig{})
	l.SetStartGate(func(string) error {
		return auth.Coded("RECOVERY_UNCONFIRMED", "confirm the recovered state first")
	})
	_, err := l.Create(internalCtx(), CreateRequest{Autostart: false})
	if auth.CodeOf(err) != "RECOVERY_UNCONFIRMED" {
		t.Fatalf("create error = %v, want RECOVERY_UNCONFIRMED", err)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM instances`); n != 0 {
		t.Fatalf("instances = %d, want 0 (refused before reserving)", n)
	}
}

// gatedProcess is a live process until done is closed; WaitExit(0) reports it
// running, WaitExit(-1) blocks for the real exit.
type gatedProcess struct {
	done chan struct{}
	once sync.Once
}

// exit closes the process exactly once, so seams and test cleanup can both end
// it without a close-of-closed panic.
func (p *gatedProcess) exit() { p.once.Do(func() { close(p.done) }) }

func (*gatedProcess) PID() uint32 { return 99 }
func (p *gatedProcess) WaitExit(timeout time.Duration) error {
	if timeout == 0 {
		return errors.New("running")
	}
	<-p.done
	return nil
}
func (*gatedProcess) KillJob() error { return nil }
func (*gatedProcess) Close()         {}

// drainGateProcess is a live process with pipe-backed stdio, so tests can
// prove a launch path drains the raw streams into the mctest console log (#148).
type drainGateProcess struct {
	gatedProcess
	outR, errR io.ReadCloser
}

func (p *drainGateProcess) Stdout() io.ReadCloser { return p.outR }
func (p *drainGateProcess) Stderr() io.ReadCloser { return p.errR }

// TestStartDrainsProcessOutput: startForOperation (the start and restart launch
// path) must drain stdout/stderr so a full pipe cannot deadlock the server, and
// must keep them out of the server-owned latest.log (#148).
func TestStartDrainsProcessOutput(t *testing.T) {
	db, root := newTestDB(t)
	dir := filepath.Join(root, "instances", "inst-1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	seedInstance(t, db, "inst-1", STOPPED, Temporary, "user", Immediate, dir)
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		outW.Close()
		t.Fatal(err)
	}
	proc := &drainGateProcess{gatedProcess: gatedProcess{done: make(chan struct{})}, outR: outR, errR: errR}
	t.Cleanup(proc.exit)
	l := testLifecycle(t, db, LifecycleConfig{
		StartProcess: func(context.Context, Instance) (Process, error) { return proc, nil },
	})
	ctx := internalCtx()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.ports.AllocateTx(ctx, tx, "inst-1"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Start(ctx, "inst-1"); err != nil {
		t.Fatalf("start: %v", err)
	}
	fmt.Fprintln(outW, "drained console line")
	_ = outW.Close()
	_ = errW.Close()

	console := filepath.Join(dir, "server", "logs", "mctest-console.log")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if b, rerr := os.ReadFile(console); rerr == nil && strings.Contains(string(b), "drained console line") {
			if _, serr := os.Stat(filepath.Join(dir, "server", "logs", "latest.log")); !os.IsNotExist(serr) {
				t.Fatalf("drain wrote the server-owned latest.log: %v", serr)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	b, _ := os.ReadFile(console)
	t.Fatalf("console log = %q, want the drained line", b)
}

// TestReadyProcessExitMarksFailed: a READY server that crashes must not stay
// READY; the wait goroutine is the production driver of EvCrash.
func TestReadyProcessExitMarksFailed(t *testing.T) {
	db, root := newTestDB(t)
	dir := filepath.Join(root, "instances", "inst-1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	seedInstance(t, db, "inst-1", STOPPED, Temporary, "user", Immediate, dir)
	proc := &gatedProcess{done: make(chan struct{})}
	l := testLifecycle(t, db, LifecycleConfig{
		StartProcess: func(context.Context, Instance) (Process, error) { return proc, nil },
	})
	ctx := internalCtx()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.ports.AllocateTx(ctx, tx, "inst-1"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	op, err := l.Start(ctx, "inst-1")
	if err != nil || op.State != OpSucceeded {
		t.Fatalf("start = %+v, %v", op, err)
	}
	if got := instanceState(t, db, "inst-1"); got != READY {
		t.Fatalf("state = %s, want READY", got)
	}
	proc.exit()
	deadline := time.Now().Add(5 * time.Second)
	for instanceState(t, db, "inst-1") != FAILED {
		if time.Now().After(deadline) {
			t.Fatalf("state = %s, want FAILED after the process exited", instanceState(t, db, "inst-1"))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestDestroyFailedWithLiveProcessDoesNotDelete: FAILED with a tracked handle
// means the process may still run; destroy must stop it first and never delete
// its files on a failed stop.
func TestDestroyFailedWithLiveProcessDoesNotDelete(t *testing.T) {
	db, root := newTestDB(t)
	dir := filepath.Join(root, "instances", "inst-1")
	world := filepath.Join(dir, "server", "world", "level.dat")
	if err := os.MkdirAll(filepath.Dir(world), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(world, []byte("world"), 0o644); err != nil {
		t.Fatal(err)
	}
	seedInstance(t, db, "inst-1", FAILED, Temporary, "user", Immediate, dir)
	l := testLifecycle(t, db, LifecycleConfig{
		StopProcess: func(context.Context, Process, time.Duration) error {
			return errors.New("stop failed")
		},
	})
	ctx := internalCtx()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.ports.AllocateTx(ctx, tx, "inst-1"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	l.procs["inst-1"] = &fakeProcess{}

	op, err := l.Destroy(ctx, "inst-1")
	if err != nil {
		t.Fatalf("destroy transport error: %v", err)
	}
	if op.State != OpFailed {
		t.Fatalf("operation = %+v, want failed", op)
	}
	if _, err := os.Stat(world); err != nil {
		t.Fatalf("destroy deleted a live server's files: %v", err)
	}
	if _, ok := l.procs["inst-1"]; !ok {
		t.Fatal("the process handle was dropped even though stopping failed")
	}
}

// TestShutdownStopsEveryInstance: daemon exit stops every running server
// gracefully and never deletes files; a second sweep is a no-op.
func TestShutdownStopsEveryInstance(t *testing.T) {
	db, root := newTestDB(t)
	instancesDir := filepath.Join(root, "instances")
	if err := os.MkdirAll(instancesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ids := []string{"inst-1", "inst-2"}
	for _, id := range ids {
		instDir := filepath.Join(instancesDir, id)
		writeTestFile(t, filepath.Join(instDir, "server", "world", "level.dat"), "world")
		seedInstance(t, db, id, STOPPED, Temporary, "user", Immediate, instDir)
	}
	cfg := LifecycleConfig{}
	exitOnStopHooks(&cfg, t)
	l := testLifecycle(t, db, cfg)
	ctx := internalCtx()
	for _, id := range ids {
		startInstance(t, l, db, id)
	}
	if err := l.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	for _, id := range ids {
		if got := instanceState(t, db, id); got != STOPPED {
			t.Fatalf("%s state = %s, want STOPPED", id, got)
		}
		if _, err := os.Stat(filepath.Join(instancesDir, id, "server", "world", "level.dat")); err != nil {
			t.Fatalf("%s world files missing after shutdown: shutdown must not delete: %v", id, err)
		}
	}
	// A second sweep finds nothing running and succeeds.
	if err := l.Shutdown(ctx); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
}

// TestWatchProcessStartFailsBeforeReady: a process that exits before the READY
// transition must fail the operation and the instance instead of leaving
// STARTING (and a running operation) stale.
func TestWatchProcessStartFailsBeforeReady(t *testing.T) {
	db, root := newTestDB(t)
	dir := filepath.Join(root, "instances", "inst-1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	seedInstance(t, db, "inst-1", STARTING, Temporary, "user", Immediate, dir)
	seedOperation(t, db, "op-1", "start", "inst-1", OpRunning, "none")
	proc := &gatedProcess{done: make(chan struct{})}
	proc.exit()
	l := testLifecycle(t, db, LifecycleConfig{DataRoot: root})
	l.procs["inst-1"] = proc

	l.watchProcess("inst-1", proc, Operation{ID: "op-1"})

	if got := instanceState(t, db, "inst-1"); got != FAILED {
		t.Fatalf("state = %s, want FAILED", got)
	}
	if got := operationState(t, db, "op-1"); got != OpFailed {
		t.Fatalf("operation = %s, want failed", got)
	}
	// The on-disk mirror must reflect the watcher-driven failure (#99).
	data, err := os.ReadFile(filepath.Join(dir, MirrorName))
	if err != nil {
		t.Fatalf("read mirror: %v", err)
	}
	if !strings.Contains(string(data), `"state": "FAILED"`) {
		t.Fatalf("mirror did not reflect FAILED: %s", data)
	}
}

// trackedProcess is a live process that records whether its handle was closed.
type trackedProcess struct {
	done   chan struct{}
	once   sync.Once
	mu     sync.Mutex
	closed bool
}

func (p *trackedProcess) exit() { p.once.Do(func() { close(p.done) }) }
func (*trackedProcess) PID() uint32 { return 7 }
func (p *trackedProcess) WaitExit(timeout time.Duration) error {
	if timeout == 0 {
		select {
		case <-p.done:
			return nil
		default:
			return errors.New("running")
		}
	}
	<-p.done
	return nil
}
func (*trackedProcess) KillJob() error { return nil }
func (p *trackedProcess) Close() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
}
func (p *trackedProcess) isClosed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}

// TestConcurrentStopAndDestroyKeepOneProcessOwner pins the M1 interleaving: a
// Stop blocked inside StopProcess releases l.mu, and a concurrent Destroy must
// neither drive/close the same process handle a second time nor let the stale
// stop resurrect the DELETED row and recreate the instance directory.
func TestConcurrentStopAndDestroyKeepOneProcessOwner(t *testing.T) {
	db, root := newTestDB(t)
	dir := filepath.Join(root, "instances", "inst-1")
	writeTestFile(t, filepath.Join(dir, "server", "world", "level.dat"), "world")
	seedInstance(t, db, "inst-1", STOPPED, Temporary, "user", Immediate, dir)

	proc := &gatedProcess{done: make(chan struct{})}
	t.Cleanup(proc.exit)
	var calls int32
	firstEntered := make(chan struct{})
	gate := make(chan struct{})
	cfg := LifecycleConfig{
		DataRoot:     root,
		StartProcess: func(context.Context, Instance) (Process, error) { return proc, nil },
	}
	cfg.StopProcess = func(_ context.Context, _ Process, _ time.Duration) error {
		if atomic.AddInt32(&calls, 1) == 1 {
			close(firstEntered)
			<-gate // hold the first stop so Destroy can interleave
		}
		proc.exit()
		return nil
	}
	l := testLifecycle(t, db, cfg)
	ctx := internalCtx()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.ports.AllocateTx(ctx, tx, "inst-1"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if op, err := l.Start(ctx, "inst-1"); err != nil || op.State != OpSucceeded {
		t.Fatalf("start: op=%+v err=%v", op, err)
	}

	stopDone := make(chan struct{})
	go func() { _, _ = l.Stop(ctx, "inst-1"); close(stopDone) }()
	<-firstEntered

	destroyDone := make(chan struct{})
	go func() { _, _ = l.Destroy(ctx, "inst-1"); close(destroyDone) }()
	select {
	case <-destroyDone:
	case <-time.After(5 * time.Second):
		t.Fatal("destroy blocked behind the in-flight stop")
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("StopProcess calls = %d, want 1: destroy drove a handle owned by the stop", n)
	}
	close(gate)
	<-stopDone

	if got := instanceState(t, db, "inst-1"); got != DELETED {
		t.Fatalf("state = %s, want DELETED (a stale stop must not resurrect it)", got)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("instance directory recreated after destroy: stat err = %v", err)
	}
	if len(l.procs) != 0 {
		t.Fatalf("tracked process handles = %d, want 0", len(l.procs))
	}
}

// TestRestartStateWriteErrorKeepsLockUsable: a failed state write during
// Restart must return an error, never unlock l.mu twice (which panics the whole
// daemon with "unlock of unlocked mutex").
func TestRestartStateWriteErrorKeepsLockUsable(t *testing.T) {
	db, root := newTestDB(t)
	dir := filepath.Join(root, "instances", "inst-1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	seedInstance(t, db, "inst-1", READY, Temporary, "user", Immediate, dir)
	if _, err := db.Exec(`CREATE TRIGGER abort_ready_stop BEFORE UPDATE ON instances
		WHEN OLD.state = 'READY' AND NEW.state = 'STOPPING'
		BEGIN SELECT RAISE(ABORT, 'injected state write failure'); END;`); err != nil {
		t.Fatal(err)
	}
	l := testLifecycle(t, db, LifecycleConfig{})
	if _, err := l.Restart(internalCtx(), "inst-1"); err == nil {
		t.Fatal("restart must report the failed state write")
	}
	// Reaching this point at all proves the unlock is balanced; take the lock
	// once more so an imbalance would still be caught here.
	l.mu.Lock()
	l.mu.Unlock()
}

// TestStartFromFailedStopsTrackedProcessFirst: FAILED with a tracked handle
// means the old JVM may still run. Starting must retry its stop (and close it)
// before launching a second process, never overwrite or leak the handle.
func TestStartFromFailedStopsTrackedProcessFirst(t *testing.T) {
	db, root := newTestDB(t)
	dir := filepath.Join(root, "instances", "inst-1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	seedInstance(t, db, "inst-1", STOPPED, Temporary, "user", Immediate, dir)

	starts := 0
	var first *trackedProcess
	cfg := LifecycleConfig{}
	cfg.StartProcess = func(context.Context, Instance) (Process, error) {
		starts++
		p := &trackedProcess{done: make(chan struct{})}
		t.Cleanup(p.exit)
		if starts == 1 {
			first = p
		}
		return p, nil
	}
	stopFails := true
	stopCalls := 0
	cfg.StopProcess = func(_ context.Context, p Process, _ time.Duration) error {
		if stopFails {
			return errors.New("stop failed")
		}
		if tp, ok := p.(*trackedProcess); ok {
			stopCalls++
			tp.exit()
		}
		return nil
	}
	l := testLifecycle(t, db, cfg)
	ctx := internalCtx()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.ports.AllocateTx(ctx, tx, "inst-1"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Start(ctx, "inst-1"); err != nil {
		t.Fatalf("first start: %v", err)
	}
	if _, err := l.Stop(ctx, "inst-1"); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if got := instanceState(t, db, "inst-1"); got != FAILED {
		t.Fatalf("state after failed stop = %s, want FAILED", got)
	}
	if _, ok := l.procs["inst-1"]; !ok {
		t.Fatal("failed stop must keep the process handle for a retry")
	}

	stopFails = false
	op, err := l.Start(ctx, "inst-1")
	if err != nil {
		t.Fatalf("start from FAILED: %v", err)
	}
	if op.State != OpSucceeded {
		t.Fatalf("start operation = %+v, want succeeded", op)
	}
	if stopCalls != 1 {
		t.Fatalf("old handle stopped %d times, want 1 (start must stop it first)", stopCalls)
	}
	if !first.isClosed() {
		t.Fatal("old process handle was leaked instead of closed")
	}
	if l.procs["inst-1"] == Process(first) {
		t.Fatal("process handle overwritten without stopping the old process")
	}
}
