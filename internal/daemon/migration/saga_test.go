package migration

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"mctest/internal/baseline"
	"mctest/internal/daemon/auth"
	"mctest/internal/instance"
)

// ---------------------------------------------------------------------------
// Fakes: the saga never touches a real server, bridge or old folder here.
// ---------------------------------------------------------------------------

type fakeLifecycleOps struct {
	mu         sync.Mutex
	inst       map[string]instance.Instance
	running    map[string]bool
	starts     []string
	stops      []string
	destroys   []string
	startErr   error
	stopErr    error
	destroyErr error
	calls      *[]string
}

func (f *fakeLifecycleOps) Get(ctx context.Context, id string) (instance.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	inst, ok := f.inst[id]
	if !ok {
		return instance.Instance{}, errors.New("NOT_FOUND")
	}
	if f.running[id] {
		inst.State = instance.READY
	} else if inst.State == instance.READY {
		inst.State = instance.STOPPED
	}
	return inst, nil
}

func (f *fakeLifecycleOps) Start(ctx context.Context, id string) (instance.Operation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts = append(f.starts, id)
	if f.calls != nil {
		*f.calls = append(*f.calls, "start:"+id)
	}
	if f.startErr != nil {
		return instance.Operation{ID: "op-start", State: instance.OpFailed,
			Error: &instance.OpError{Code: "START_FAILED", Message: f.startErr.Error()}}, nil
	}
	f.running[id] = true
	inst := f.inst[id]
	inst.State = instance.READY
	f.inst[id] = inst
	return instance.Operation{ID: "op-start", State: instance.OpSucceeded}, nil
}

func (f *fakeLifecycleOps) Stop(ctx context.Context, id string) (instance.Operation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops = append(f.stops, id)
	if f.calls != nil {
		*f.calls = append(*f.calls, "stop:"+id)
	}
	if f.stopErr != nil {
		return instance.Operation{ID: "op-stop", State: instance.OpFailed,
			Error: &instance.OpError{Code: "STOP_FAILED", Message: f.stopErr.Error()}}, nil
	}
	f.running[id] = false
	inst := f.inst[id]
	inst.State = instance.STOPPED
	f.inst[id] = inst
	return instance.Operation{ID: "op-stop", State: instance.OpSucceeded}, nil
}

func (f *fakeLifecycleOps) Destroy(ctx context.Context, id string) (instance.Operation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.destroys = append(f.destroys, id)
	if f.calls != nil {
		*f.calls = append(*f.calls, "destroy:"+id)
	}
	if f.destroyErr != nil {
		return instance.Operation{ID: "op-destroy", State: instance.OpFailed,
			Error: &instance.OpError{Code: "CLEANUP_FAILED", Message: f.destroyErr.Error()}}, nil
	}
	if _, ok := f.inst[id]; !ok {
		return instance.Operation{}, auth.Coded("NOT_FOUND", "instance %s not found", id)
	}
	delete(f.inst, id)
	f.running[id] = false
	return instance.Operation{ID: "op-destroy", State: instance.OpSucceeded}, nil
}

type fakeOldServer struct {
	running          bool
	stops            int
	starts           int
	stopErr          error
	startErr         error
	stopKillsOnError bool
	calls            *[]string
}

func (f *fakeOldServer) Running(ctx context.Context) (bool, error) { return f.running, nil }

func (f *fakeOldServer) PortFree(ctx context.Context) (bool, error) { return !f.running, nil }

func (f *fakeOldServer) Stop(ctx context.Context) error {
	f.stops++
	if f.calls != nil {
		*f.calls = append(*f.calls, "old-stop")
	}
	if f.stopErr != nil {
		if f.stopKillsOnError {
			f.running = false
		}
		return f.stopErr
	}
	f.running = false
	return nil
}

func (f *fakeOldServer) Start(ctx context.Context) error {
	f.starts++
	if f.calls != nil {
		*f.calls = append(*f.calls, "old-start")
	}
	if f.startErr != nil {
		return f.startErr
	}
	f.running = true
	return nil
}

type fakeBaselines struct {
	captures   int
	nextID     string
	captured   []baseline.Baseline
	restored   []string
	discarded  []string
	captureErr error
	restoreErr error
	discardErr error
	calls      *[]string
}

func (f *fakeBaselines) CaptureExternalStopped(ctx context.Context, root string, profile baseline.CaptureProfile) (baseline.BaselineID, error) {
	f.captures++
	if f.calls != nil {
		*f.calls = append(*f.calls, "capture")
	}
	if f.captureErr != nil {
		return "", f.captureErr
	}
	id := f.nextID
	if id == "" {
		id = "bl-1"
	}
	f.captured = append(f.captured, baseline.Baseline{
		ID:        id,
		State:     baseline.BaselineReady,
		Owner:     profile.Owner,
		CreatedAt: time.Unix(int64(len(f.captured)), 0),
	})
	return id, nil
}

func (f *fakeBaselines) Get(ctx context.Context, id string) (baseline.Baseline, error) {
	for _, b := range f.captured {
		if b.ID == id {
			return b, nil
		}
	}
	return baseline.Baseline{}, auth.Coded("NOT_FOUND", "baseline %s not found", id)
}

func (f *fakeBaselines) List(ctx context.Context, owner string) ([]baseline.Baseline, error) {
	var out []baseline.Baseline
	for _, b := range f.captured {
		if owner == "" || b.Owner == owner {
			out = append(out, b)
		}
	}
	return out, nil
}

func (f *fakeBaselines) RestoreTo(ctx context.Context, baselineID, instanceID string) error {
	f.restored = append(f.restored, baselineID+":"+instanceID)
	return f.restoreErr
}

// Discard is deliberately strict: discarding a gone baseline is an error, so a
// resumed rollback must tolerate NOT_FOUND instead of wedging.
func (f *fakeBaselines) Discard(ctx context.Context, id string) error {
	f.discarded = append(f.discarded, id)
	if f.discardErr != nil {
		return f.discardErr
	}
	for i, b := range f.captured {
		if b.ID == id {
			f.captured = append(f.captured[:i], f.captured[i+1:]...)
			return nil
		}
	}
	return auth.Coded("NOT_FOUND", "baseline %s is already gone", id)
}

type fakeBridgeConfigs struct {
	applied   []CutoverConfig
	verified  []CutoverConfig
	applyErr  error
	verifyErr error
	calls     *[]string
}

func (f *fakeBridgeConfigs) Apply(ctx context.Context, c CutoverConfig) error {
	f.applied = append(f.applied, c)
	if f.calls != nil {
		*f.calls = append(*f.calls, "config-apply")
	}
	return f.applyErr
}

func (f *fakeBridgeConfigs) Verify(ctx context.Context, c CutoverConfig) error {
	f.verified = append(f.verified, c)
	return f.verifyErr
}

type fakeSmoke struct {
	calls int
	err   error
	log   *[]string
}

func (f *fakeSmoke) Smoke(ctx context.Context, inst instance.Instance) error {
	f.calls++
	if f.log != nil {
		*f.log = append(*f.log, "smoke")
	}
	return f.err
}

type fakeChatBridge struct {
	calls          int
	effective      int
	switched       bool
	rollbacks      int
	result         BridgeSwitchResult
	switchErr      error
	rollbackErr    error
	partialOnError bool
	log            *[]string
}

// Switch models the documented contract: idempotent. A crash may re-drive it,
// but the bridge changes state at most once.
func (f *fakeChatBridge) Switch(ctx context.Context) (BridgeSwitchResult, error) {
	f.calls++
	if f.log != nil {
		*f.log = append(*f.log, "bridge-switch")
	}
	if f.switchErr != nil {
		if f.partialOnError && !f.switched {
			f.switched = true
			f.effective++
		}
		return BridgeSwitchResult{}, f.switchErr
	}
	if !f.switched {
		f.switched = true
		f.effective++
	}
	return f.result, nil
}

func (f *fakeChatBridge) Rollback(ctx context.Context) error {
	f.rollbacks++
	if f.log != nil {
		*f.log = append(*f.log, "bridge-rollback")
	}
	if f.rollbackErr != nil {
		return f.rollbackErr
	}
	f.switched = false
	return nil
}

type fakeDeleter struct {
	roots []string
	err   error
	log   *[]string
}

func (f *fakeDeleter) DeleteOld(ctx context.Context, root string) error {
	f.roots = append(f.roots, root)
	if f.log != nil {
		*f.log = append(*f.log, "delete-old")
	}
	if f.err != nil {
		return f.err
	}
	return os.RemoveAll(root)
}

// ---------------------------------------------------------------------------
// Environment
// ---------------------------------------------------------------------------

type sagaEnv struct {
	db       *sql.DB
	ports    *instance.PortManager
	lc       *fakeLifecycleOps
	old      *fakeOldServer
	bl       *fakeBaselines
	configs  *fakeBridgeConfigs
	smoke    *fakeSmoke
	bridge   *fakeChatBridge
	deleter  *fakeDeleter
	calls    []string
	dataRoot string
	oldRoot  string
	inst     instance.Instance
	newSlot  instance.Slot
	// Provisioning sagas (saga_slot_test.go): the real lifecycle, the
	// migration provisioner stand-in and an optional Destroy failure.
	realLC     *instance.Lifecycle
	prov       *fakeSlotHolder
	destroyErr error
}

func newSagaEnv(t *testing.T) *sagaEnv {
	t.Helper()
	db, root := newTestDB(t)
	e := &sagaEnv{
		db:       db,
		dataRoot: filepath.Join(root, "data"),
		oldRoot:  filepath.Join(root, "old-server"),
	}
	if err := os.MkdirAll(e.oldRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	ports, err := instance.NewPorts(8)
	if err != nil {
		t.Fatal(err)
	}
	e.ports = ports
	ctx := context.Background()

	// The old server still owns slot 0.
	mustExec(t, db, `INSERT INTO ports(instance_id, slot, game, devmcp, paperws) VALUES ('global', 0, 25566, 25374, 25575)`)
	// The migration slot is held by P6.1's provisioning.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ports.AllocateTx(ctx, tx, MigrationLockID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// The new global on its migration slot.
	tx, err = db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	e.newSlot, err = ports.AllocateTx(ctx, tx, "i-new")
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	instDir := filepath.Join(e.dataRoot, "instances", "i-new")
	serverDir := filepath.Join(instDir, "server")
	if err := os.MkdirAll(serverDir, 0o755); err != nil {
		t.Fatal(err)
	}
	props := "motd=test\nserver-port=" + itoa(e.newSlot.Game) + "\n"
	if err := os.WriteFile(filepath.Join(serverDir, "server.properties"), []byte(props), 0o644); err != nil {
		t.Fatal(err)
	}
	e.inst = instance.Instance{ID: "i-new", State: instance.STOPPED, Category: instance.Temporary,
		Owner: "migration", Dir: instDir, Slot: e.newSlot}
	mustExec(t, db, `INSERT INTO instances(id, state, category, owner, slot) VALUES ('i-new', 'STOPPED', 'temporary', 'migration', ?)`,
		e.newSlot.Index)

	e.lc = &fakeLifecycleOps{inst: map[string]instance.Instance{"i-new": e.inst}, running: map[string]bool{}, calls: &e.calls}
	e.old = &fakeOldServer{running: true, calls: &e.calls}
	e.bl = &fakeBaselines{calls: &e.calls}
	e.configs = &fakeBridgeConfigs{calls: &e.calls}
	e.smoke = &fakeSmoke{log: &e.calls}
	e.bridge = &fakeChatBridge{
		result: BridgeSwitchResult{InboxPath: `C:\inbox\qcart-inbox.jsonl`, Verified: true},
		log:    &e.calls,
	}
	e.deleter = &fakeDeleter{log: &e.calls}
	return e
}

func (e *sagaEnv) saga(fault FaultHook) *Saga {
	return NewSaga(SagaConfig{
		DB:        e.db,
		Ports:     e.ports,
		Lifecycle: e.lc,
		Baselines: e.bl,
		Configs:   e.configs,
		OldServer: e.old,
		Smoke:     e.smoke,
		Bridge:    e.bridge,
		Deleter:   e.deleter,
		OldRoot:   e.oldRoot,
		DataRoot:  e.dataRoot,
		Fault:     fault,
	})
}

func (e *sagaEnv) opts(confirm bool) RunOptions {
	return RunOptions{
		Gates:         []GateResult{{Name: "all gates", Passed: true}},
		ConfirmDelete: confirm,
		NewInstance:   e.inst,
	}
}

// faultOnce injects one failure at a step boundary, like a killed daemon.
func faultOnce(step Step, phase string) FaultHook {
	return faultSeq(faultPoint{step, phase})
}

type faultPoint struct {
	step  Step
	phase string
}

// faultSeq injects each point once, in whatever order the saga reaches them.
func faultSeq(points ...faultPoint) FaultHook {
	fired := make([]bool, len(points))
	return func(step Step, phase string) error {
		for i, p := range points {
			if !fired[i] && p.step == step && p.phase == phase {
				fired[i] = true
				return errors.New("injected crash at " + string(step) + "/" + phase)
			}
		}
		return nil
	}
}

func sagaState(t *testing.T, db *sql.DB) string {
	t.Helper()
	var st string
	if err := db.QueryRow(`SELECT state FROM migration_saga ORDER BY rowid DESC LIMIT 1`).Scan(&st); err != nil {
		t.Fatal(err)
	}
	return st
}

func sagaDecisionJSON(t *testing.T, db *sql.DB) string {
	t.Helper()
	var d string
	if err := db.QueryRow(`SELECT decisions_json FROM migration_saga ORDER BY rowid DESC LIMIT 1`).Scan(&d); err != nil {
		t.Fatal(err)
	}
	return d
}

func journalCount(t *testing.T, db *sql.DB, step Step, phase string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM migration_journal WHERE step = ? AND phase = ?`, string(step), phase).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func callIndex(calls []string, want string) int {
	for i, c := range calls {
		if c == want {
			return i
		}
	}
	return -1
}

// ---------------------------------------------------------------------------
// T18: a pre-commit failure aborts and leaves the old server alone.
// ---------------------------------------------------------------------------

func TestAbortBeforeCommitLeavesOldRunning(t *testing.T) {
	t.Run("preflight failure", func(t *testing.T) {
		e := newSagaEnv(t)
		err := e.saga(faultOnce(StepPreflight, "before")).Run(context.Background(), e.opts(true))
		if err == nil {
			t.Fatal("want an abort error")
		}
		if !e.old.running || e.old.stops != 0 {
			t.Fatalf("old server was touched: running=%t stops=%d", e.old.running, e.old.stops)
		}
		if n := portCount(t, e.db, MigrationLockID); n != 0 {
			t.Fatalf("migration slot rows = %d, want 0 (freed)", n)
		}
		if st := sagaState(t, e.db); st != sagaAborted {
			t.Fatalf("saga state = %s, want %s", st, sagaAborted)
		}
	})

	t.Run("unclean stop restarts old", func(t *testing.T) {
		e := newSagaEnv(t)
		e.old.stopErr = errors.New("stop failed")
		e.old.stopKillsOnError = true // the process did die, but the stop reported failure
		err := e.saga(nil).Run(context.Background(), e.opts(true))
		if err == nil {
			t.Fatal("want an abort error")
		}
		if !e.old.running {
			t.Fatal("old server not restored after an unclean stop")
		}
		if e.old.starts != 1 {
			t.Fatalf("old server starts = %d, want 1 (verified restart)", e.old.starts)
		}
		if n := portCount(t, e.db, MigrationLockID); n != 0 {
			t.Fatalf("migration slot rows = %d, want 0 (freed)", n)
		}
	})
}

// ---------------------------------------------------------------------------
// A crash between journal-before and journal-after: resume inspects reality.
// ---------------------------------------------------------------------------

func TestJournalResumeInspectsActualState(t *testing.T) {
	e := newSagaEnv(t)
	hook := faultOnce(StepReassignSlot, "after_reassign")
	err := e.saga(hook).Run(context.Background(), e.opts(true))
	var nd *NeedsDecisionError
	if !errors.As(err, &nd) || nd.Step != StepReassignSlot {
		t.Fatalf("run error = %v, want a pending decision at %s", err, StepReassignSlot)
	}
	if n := journalCount(t, e.db, StepReassignSlot, "before"); n != 1 {
		t.Fatalf("S4 before entries = %d, want 1", n)
	}
	if n := journalCount(t, e.db, StepReassignSlot, "after"); n != 0 {
		t.Fatalf("S4 after entries = %d, want 0 (the step was in flight)", n)
	}
	// The DB reassignment happened; the file/config reconcile did not.
	if s := slotOf(t, e.db, "i-new"); s.Index != 0 {
		t.Fatalf("i-new slot = %d, want 0", s.Index)
	}
	propsPath := filepath.Join(e.inst.Dir, "server", "server.properties")
	if got := parseProperties(t, propsPath)["server-port"]; got != itoa(e.newSlot.Game) {
		t.Fatalf("server-port = %q, want the migration port %d (reconcile not done yet)", got, e.newSlot.Game)
	}

	if err := e.saga(nil).Decide(context.Background(), Decision{ResumeForward: true, Reason: "reviewed the partial state"}); err != nil {
		t.Fatalf("decide: %v", err)
	}
	if err := e.saga(nil).Resume(context.Background()); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if got := parseProperties(t, propsPath)["server-port"]; got != "25566" {
		t.Fatalf("server-port after resume = %q, want 25566", got)
	}
	if len(e.configs.applied) == 0 || e.configs.applied[len(e.configs.applied)-1].Slot.Index != 0 {
		t.Fatalf("bridge configs not reconciled to slot 0: %+v", e.configs.applied)
	}
	if e.old.starts != 0 {
		t.Fatal("resume assumed the old process was still running and restarted it")
	}
	if st := sagaState(t, e.db); st != sagaDone {
		t.Fatalf("saga state = %s, want %s", st, sagaDone)
	}
}

// ---------------------------------------------------------------------------
// IMPL-28: recovery after the stop-old commit point.
// ---------------------------------------------------------------------------

func TestRecoveryAfterOldStop(t *testing.T) {
	t.Run("rollback restarts old and verifies it", func(t *testing.T) {
		e := newSagaEnv(t)
		err := e.saga(faultOnce(StepCaptureOld, "before")).Run(context.Background(), e.opts(true))
		var nd *NeedsDecisionError
		if !errors.As(err, &nd) {
			t.Fatalf("run error = %v, want a pending decision", err)
		}
		if e.old.running {
			t.Fatal("old server should be stopped after the commit point")
		}
		if err := e.saga(nil).Decide(context.Background(), Decision{ResumeForward: false, Reason: "operator abort"}); err != nil {
			t.Fatal(err)
		}
		if err := e.saga(nil).Resume(context.Background()); err != nil {
			t.Fatalf("resume rollback: %v", err)
		}
		if !e.old.running {
			t.Fatal("rollback did not restart the old server")
		}
		if e.old.starts != 1 {
			t.Fatalf("old server starts = %d, want 1", e.old.starts)
		}
		if st := sagaState(t, e.db); st != sagaRolledBack {
			t.Fatalf("saga state = %s, want %s", st, sagaRolledBack)
		}
	})

	t.Run("forward decision resumes deterministically", func(t *testing.T) {
		e := newSagaEnv(t)
		err := e.saga(faultOnce(StepCaptureOld, "before")).Run(context.Background(), e.opts(true))
		var nd *NeedsDecisionError
		if !errors.As(err, &nd) {
			t.Fatalf("run error = %v, want a pending decision", err)
		}
		if err := e.saga(nil).Decide(context.Background(), Decision{ResumeForward: true, Reason: "continue"}); err != nil {
			t.Fatal(err)
		}
		if err := e.saga(nil).Resume(context.Background()); err != nil {
			t.Fatalf("resume forward: %v", err)
		}
		if e.old.starts != 0 || e.old.running {
			t.Fatalf("forward resume touched the old server: starts=%d running=%t", e.old.starts, e.old.running)
		}
		if st := sagaState(t, e.db); st != sagaDone {
			t.Fatalf("saga state = %s, want %s", st, sagaDone)
		}
	})
}

func TestRecoveryAfterSnapshot(t *testing.T) {
	t.Run("baseline reused idempotently", func(t *testing.T) {
		e := newSagaEnv(t)
		err := e.saga(faultOnce(StepCaptureOld, "after_capture")).Run(context.Background(), e.opts(true))
		var nd *NeedsDecisionError
		if !errors.As(err, &nd) {
			t.Fatalf("run error = %v, want a pending decision", err)
		}
		if e.bl.captures != 1 {
			t.Fatalf("captures = %d, want 1", e.bl.captures)
		}
		if err := e.saga(nil).Decide(context.Background(), Decision{ResumeForward: true}); err != nil {
			t.Fatal(err)
		}
		if err := e.saga(nil).Resume(context.Background()); err != nil {
			t.Fatalf("resume: %v", err)
		}
		if e.bl.captures != 1 {
			t.Fatalf("baseline captured %d times, want exactly 1 (reused)", e.bl.captures)
		}
	})

	t.Run("baseline discarded on rollback", func(t *testing.T) {
		e := newSagaEnv(t)
		err := e.saga(faultOnce(StepCaptureOld, "after_capture")).Run(context.Background(), e.opts(true))
		var nd *NeedsDecisionError
		if !errors.As(err, &nd) {
			t.Fatalf("run error = %v, want a pending decision", err)
		}
		if err := e.saga(nil).Decide(context.Background(), Decision{ResumeForward: false}); err != nil {
			t.Fatal(err)
		}
		if err := e.saga(nil).Resume(context.Background()); err != nil {
			t.Fatalf("resume rollback: %v", err)
		}
		if e.bl.captures != 1 {
			t.Fatalf("captures = %d, want 1", e.bl.captures)
		}
		if len(e.bl.discarded) != 1 || e.bl.discarded[0] != "bl-1" {
			t.Fatalf("discarded = %v, want [bl-1]", e.bl.discarded)
		}
		if !e.old.running {
			t.Fatal("rollback did not restart the old server")
		}
	})
}

func TestRecoveryAfterSlotReassignment(t *testing.T) {
	e := newSagaEnv(t)
	err := e.saga(faultOnce(StepReassignSlot, "after_reassign")).Run(context.Background(), e.opts(true))
	var nd *NeedsDecisionError
	if !errors.As(err, &nd) {
		t.Fatalf("run error = %v, want a pending decision", err)
	}
	// Simulate a daemon that died before rewriting the file: the DB already
	// says slot 0 while server.properties still names the migration port.
	propsPath := filepath.Join(e.inst.Dir, "server", "server.properties")
	if err := os.WriteFile(propsPath, []byte("server-port="+itoa(e.newSlot.Game)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := e.saga(nil).Decide(context.Background(), Decision{ResumeForward: true, Reason: "reconcile"}); err != nil {
		t.Fatal(err)
	}
	if err := e.saga(nil).Resume(context.Background()); err != nil {
		t.Fatalf("resume: %v", err)
	}

	if got := parseProperties(t, propsPath)["server-port"]; got != "25566" {
		t.Fatalf("server-port = %q, want 25566", got)
	}
	if len(e.configs.verified) == 0 || e.configs.verified[len(e.configs.verified)-1].Slot.Index != 0 {
		t.Fatalf("bridge configs not verified at slot 0: %+v", e.configs.verified)
	}
	var slot int
	if err := e.db.QueryRow(`SELECT slot FROM instances WHERE id = 'i-new'`).Scan(&slot); err != nil {
		t.Fatal(err)
	}
	if slot != 0 {
		t.Fatalf("instances.slot = %d, want 0", slot)
	}
	if n := portCount(t, e.db, MigrationLockID); n != 0 {
		t.Fatalf("migration slot rows = %d, want 0", n)
	}
}

func TestRecoveryAfterNewStart(t *testing.T) {
	t.Run("forward completes without starting twice", func(t *testing.T) {
		e := newSagaEnv(t)
		err := e.saga(faultOnce(StepStartNew, "after_start")).Run(context.Background(), e.opts(true))
		var nd *NeedsDecisionError
		if !errors.As(err, &nd) {
			t.Fatalf("run error = %v, want a pending decision", err)
		}
		if !e.lc.running["i-new"] {
			t.Fatal("the new global should be running at this point")
		}
		if err := e.saga(nil).Decide(context.Background(), Decision{ResumeForward: true}); err != nil {
			t.Fatal(err)
		}
		if err := e.saga(nil).Resume(context.Background()); err != nil {
			t.Fatalf("resume: %v", err)
		}
		if len(e.lc.starts) != 1 {
			t.Fatalf("starts = %d, want 1 (the running process is reused)", len(e.lc.starts))
		}
	})

	t.Run("rollback restores the old service", func(t *testing.T) {
		e := newSagaEnv(t)
		err := e.saga(faultOnce(StepStartNew, "after_start")).Run(context.Background(), e.opts(true))
		var nd *NeedsDecisionError
		if !errors.As(err, &nd) {
			t.Fatalf("run error = %v, want a pending decision", err)
		}
		if err := e.saga(nil).Decide(context.Background(), Decision{ResumeForward: false, Reason: "operator abort"}); err != nil {
			t.Fatal(err)
		}
		if err := e.saga(nil).Resume(context.Background()); err != nil {
			t.Fatalf("resume rollback: %v", err)
		}
		if e.lc.running["i-new"] {
			t.Fatal("the new global is still running after rollback")
		}
		if !e.old.running {
			t.Fatal("the old server was not restored")
		}
		var slot int
		if err := e.db.QueryRow(`SELECT slot FROM instances WHERE id = 'i-new'`).Scan(&slot); err != nil {
			t.Fatal(err)
		}
		if slot == 0 {
			t.Fatal("the new global kept slot 0; rollback must reallocate an ephemeral slot")
		}
		if s := slotOf(t, e.db, "i-new"); s.Index != slot || s.Index == 0 {
			t.Fatalf("ports row %+v disagrees with instances.slot %d", s, slot)
		}
		if d := sagaDecisionJSON(t, e.db); !strings.Contains(d, `"resume_forward":false`) {
			t.Fatalf("decision not persisted: %s", d)
		}
		if st := sagaState(t, e.db); st != sagaRolledBack {
			t.Fatalf("saga state = %s, want %s", st, sagaRolledBack)
		}
	})
}

func TestRollbackRefusedAfterDeletion(t *testing.T) {
	e := newSagaEnv(t)
	if err := e.saga(nil).Run(context.Background(), e.opts(true)); err != nil {
		t.Fatalf("run: %v", err)
	}
	if _, err := os.Stat(e.oldRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old folder still present: %v", err)
	}
	if err := e.saga(nil).Rollback(context.Background()); !errors.Is(err, ErrIrreversible) {
		t.Fatalf("rollback error = %v, want ErrIrreversible", err)
	}
}

// ---------------------------------------------------------------------------
// T2: the full dry run.
// ---------------------------------------------------------------------------

func TestCutoverDryRun(t *testing.T) {
	e := newSagaEnv(t)
	if err := e.saga(nil).Run(context.Background(), e.opts(true)); err != nil {
		t.Fatalf("run: %v", err)
	}

	g := slotOf(t, e.db, "i-new")
	if g.Index != 0 || g.Game != 25566 || g.DevMCP != 25374 || g.PaperWS != 25575 {
		t.Fatalf("i-new ports = %+v, want slot 0", g)
	}
	if n := portCount(t, e.db, MigrationLockID); n != 0 {
		t.Fatalf("migration slot rows = %d, want 0", n)
	}
	var slot int
	if err := e.db.QueryRow(`SELECT slot FROM instances WHERE id = 'i-new'`).Scan(&slot); err != nil {
		t.Fatal(err)
	}
	if slot != 0 {
		t.Fatalf("instances.slot = %d, want 0", slot)
	}
	if got := parseProperties(t, filepath.Join(e.inst.Dir, "server", "server.properties"))["server-port"]; got != "25566" {
		t.Fatalf("server-port = %q, want 25566", got)
	}
	if !e.lc.running["i-new"] {
		t.Fatal("the new global is not running")
	}
	if len(e.deleter.roots) != 1 || e.deleter.roots[0] != e.oldRoot {
		t.Fatalf("deleted roots = %v, want [%s]", e.deleter.roots, e.oldRoot)
	}
	smoke, bridge, del := callIndex(e.calls, "smoke"), callIndex(e.calls, "bridge-switch"), callIndex(e.calls, "delete-old")
	if smoke < 0 || bridge < 0 || del < 0 || !(smoke < bridge && bridge < del) {
		t.Fatalf("wrong order: smoke=%d bridge=%d delete=%d in %v", smoke, bridge, del, e.calls)
	}
	if st := sagaState(t, e.db); st != sagaDone {
		t.Fatalf("saga state = %s, want %s", st, sagaDone)
	}
	var committed sql.NullString
	if err := e.db.QueryRow(`SELECT delete_committed_at FROM migration_saga ORDER BY rowid DESC LIMIT 1`).Scan(&committed); err != nil {
		t.Fatal(err)
	}
	if !committed.Valid || committed.String == "" {
		t.Fatal("delete_committed_at not persisted")
	}

	t.Run("without confirm the saga stops at the gate", func(t *testing.T) {
		e := newSagaEnv(t)
		err := e.saga(nil).Run(context.Background(), e.opts(false))
		if !errors.Is(err, ErrConfirmRequired) {
			t.Fatalf("run error = %v, want ErrConfirmRequired", err)
		}
		if len(e.deleter.roots) != 0 {
			t.Fatal("deleted without confirmation")
		}
		// The operator abort at the gate is an explicit persisted rollback decision.
		if err := e.saga(nil).Decide(context.Background(), Decision{ResumeForward: false, Reason: "abort at the delete gate"}); err != nil {
			t.Fatal(err)
		}
		if err := e.saga(nil).Resume(context.Background()); err != nil {
			t.Fatalf("resume rollback: %v", err)
		}
		if !e.old.running {
			t.Fatal("the old server was not restored")
		}
		if e.bridge.rollbacks != 1 {
			t.Fatalf("bridge rollbacks = %d, want 1", e.bridge.rollbacks)
		}
		if st := sagaState(t, e.db); st != sagaRolledBack {
			t.Fatalf("saga state = %s, want %s", st, sagaRolledBack)
		}
	})
}

// ---------------------------------------------------------------------------
// Fix round 1: idempotent re-drive and NOT_FOUND-tolerant resume.
// ---------------------------------------------------------------------------

// A crash between the bridge Switch call and recording its result must not
// switch twice: Switch is idempotent, so the resume re-drives safely.
func TestBridgeSwitchCrashDoesNotDoubleSwitch(t *testing.T) {
	e := newSagaEnv(t)
	err := e.saga(faultOnce(StepChatBridge, "after_switch_call")).Run(context.Background(), e.opts(true))
	var nd *NeedsDecisionError
	if !errors.As(err, &nd) || nd.Step != StepChatBridge {
		t.Fatalf("run error = %v, want a pending decision at %s", err, StepChatBridge)
	}
	if e.bridge.calls != 1 || e.bridge.effective != 1 {
		t.Fatalf("after the crash: calls=%d effective=%d, want 1/1", e.bridge.calls, e.bridge.effective)
	}
	if err := e.saga(nil).Decide(context.Background(), Decision{ResumeForward: true}); err != nil {
		t.Fatal(err)
	}
	if err := e.saga(nil).Resume(context.Background()); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if e.bridge.effective != 1 {
		t.Fatalf("the bridge switched %d times, want exactly 1", e.bridge.effective)
	}
	if e.bridge.calls != 2 {
		t.Fatalf("Switch calls = %d, want 2 (one safe re-drive)", e.bridge.calls)
	}
}

// An S9 switch that errored mid-way is still reversed on rollback: the
// persisted intent, not only a recorded result, drives the bridge rollback.
func TestRollbackAfterErroredBridgeSwitch(t *testing.T) {
	e := newSagaEnv(t)
	e.bridge.switchErr = errors.New("inbox append not observed")
	e.bridge.partialOnError = true
	err := e.saga(nil).Run(context.Background(), e.opts(true))
	var nd *NeedsDecisionError
	if !errors.As(err, &nd) || nd.Step != StepChatBridge {
		t.Fatalf("run error = %v, want a pending decision at %s", err, StepChatBridge)
	}
	if !e.bridge.switched {
		t.Fatal("the fake should model a partially switched bridge")
	}
	if err := e.saga(nil).Decide(context.Background(), Decision{ResumeForward: false, Reason: "operator abort"}); err != nil {
		t.Fatal(err)
	}
	if err := e.saga(nil).Resume(context.Background()); err != nil {
		t.Fatalf("resume rollback: %v", err)
	}
	if e.bridge.rollbacks != 1 {
		t.Fatalf("bridge rollbacks = %d, want 1", e.bridge.rollbacks)
	}
	if e.bridge.switched {
		t.Fatal("the bridge is still switched after rollback")
	}
	if !e.old.running {
		t.Fatal("the old server was not restored")
	}
}

// A crash between the capture and persisting its id must reuse the capture
// (found by the saga-scoped owner recorded as intent), never capture again.
func TestBaselineCaptureCrashNeverDuplicates(t *testing.T) {
	t.Run("forward reuses the capture", func(t *testing.T) {
		e := newSagaEnv(t)
		err := e.saga(faultOnce(StepCaptureOld, "captured")).Run(context.Background(), e.opts(true))
		var nd *NeedsDecisionError
		if !errors.As(err, &nd) {
			t.Fatalf("run error = %v, want a pending decision", err)
		}
		if e.bl.captures != 1 {
			t.Fatalf("captures = %d, want 1", e.bl.captures)
		}
		var id string
		if err := e.db.QueryRow(`SELECT baseline_id FROM migration_saga ORDER BY rowid DESC LIMIT 1`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if id != "" {
			t.Fatalf("baseline_id = %q, want empty (the crash was before it was persisted)", id)
		}
		if err := e.saga(nil).Decide(context.Background(), Decision{ResumeForward: true}); err != nil {
			t.Fatal(err)
		}
		if err := e.saga(nil).Resume(context.Background()); err != nil {
			t.Fatalf("resume: %v", err)
		}
		if e.bl.captures != 1 {
			t.Fatalf("captures after resume = %d, want 1 (reused, never duplicated)", e.bl.captures)
		}
	})

	t.Run("rollback discards the capture", func(t *testing.T) {
		e := newSagaEnv(t)
		err := e.saga(faultOnce(StepCaptureOld, "captured")).Run(context.Background(), e.opts(true))
		var nd *NeedsDecisionError
		if !errors.As(err, &nd) {
			t.Fatalf("run error = %v, want a pending decision", err)
		}
		if err := e.saga(nil).Decide(context.Background(), Decision{ResumeForward: false}); err != nil {
			t.Fatal(err)
		}
		if err := e.saga(nil).Resume(context.Background()); err != nil {
			t.Fatalf("resume rollback: %v", err)
		}
		if e.bl.captures != 1 {
			t.Fatalf("captures = %d, want 1", e.bl.captures)
		}
		if len(e.bl.discarded) != 1 {
			t.Fatalf("discarded = %v, want exactly one unrecorded capture", e.bl.discarded)
		}
		if !e.old.running {
			t.Fatal("the old server was not restored")
		}
	})
}

// A crash between discarding the baseline and clearing its id must not wedge
// rollback: the resumed Discard tolerates NOT_FOUND and the old server restarts.
func TestRollbackResumesAfterDiscardCrash(t *testing.T) {
	e := newSagaEnv(t)
	hook := faultSeq(
		faultPoint{StepRestoreNew, "before"},
		faultPoint{rollbackBaseline, "after_discard"},
	)
	err := e.saga(hook).Run(context.Background(), e.opts(true))
	var nd *NeedsDecisionError
	if !errors.As(err, &nd) {
		t.Fatalf("run error = %v, want a pending decision", err)
	}
	if err := e.saga(nil).Decide(context.Background(), Decision{ResumeForward: false}); err != nil {
		t.Fatal(err)
	}
	if err := e.saga(hook).Resume(context.Background()); err == nil {
		t.Fatal("want the injected crash after the baseline discard")
	}
	if len(e.bl.discarded) != 1 {
		t.Fatalf("discarded = %v, want 1", e.bl.discarded)
	}
	// The second resume sees a gone baseline: it clears the id and continues.
	if err := e.saga(nil).Resume(context.Background()); err != nil {
		t.Fatalf("resume after the discard crash: %v", err)
	}
	if len(e.bl.discarded) != 1 {
		t.Fatalf("discarded = %v, want no second discard", e.bl.discarded)
	}
	if !e.old.running {
		t.Fatal("the old server was not restarted (rollback wedged)")
	}
	if st := sagaState(t, e.db); st != sagaRolledBack {
		t.Fatalf("saga state = %s, want %s", st, sagaRolledBack)
	}
}
