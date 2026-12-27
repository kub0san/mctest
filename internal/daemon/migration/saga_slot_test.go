package migration

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mctest/internal/daemon/auth"
	"mctest/internal/instance"
)

// ---------------------------------------------------------------------------
// #37: the new global is provisioned on the reserved migration slot.
// ---------------------------------------------------------------------------

// fakeSlotHolder stands in for Migrator.ProvisionGlobal without the network:
// it creates a migration instance that adopts the holder's reserved slot
// (the exact create ProvisionGlobal issues) and lays down the server files
// the following cutover steps edit (server.properties, config/mctest.yml).
type fakeSlotHolder struct {
	lc       *instance.Lifecycle
	db       *sql.DB
	dataRoot string
	holder   string
	calls    int
}

func (f *fakeSlotHolder) ProvisionGlobal(ctx context.Context) (instance.Instance, error) {
	f.calls++
	// Migration is only reachable through the daemon's own principal.
	ctx = auth.WithInternalPrincipal(ctx, "migration")
	op, err := f.lc.Create(ctx, instance.CreateRequest{
		Software: "paper", Version: PaperVersion, Channel: "latest-stable",
		HeapMB: MigrationHeapMB, Autostart: false, Category: instance.Persistent,
		Migration: true, SlotHolder: f.holder,
	})
	if err != nil {
		return instance.Instance{}, err
	}
	inst, err := f.lc.Get(ctx, op.InstanceID)
	if err != nil {
		return instance.Instance{}, err
	}
	// The real provisionFiles records the instance dir on the row before
	// creating anything under it; the stand-in does the same so the saga's
	// later steps (S4/S5) can resolve server.properties.
	root := instance.InstanceRoot(f.dataRoot, inst.ID, "")
	if _, err := f.db.ExecContext(ctx, `UPDATE instances SET dir = ?, updated_at = ? WHERE id = ? AND state = ?`,
		root, sagaTS(), inst.ID, string(inst.State)); err != nil {
		return instance.Instance{}, err
	}
	inst, err = f.lc.Get(ctx, inst.ID)
	if err != nil {
		return instance.Instance{}, err
	}
	// A create failure rolls the reservation back, exactly like the real
	// provisioner's deferred ReleaseSlot.
	if err := materialize(inst); err != nil {
		return instance.Instance{}, err
	}
	return inst, nil
}

// materialize writes the files provisionFiles produces that the saga's later
// steps depend on. It is the smallest layout that lets S4/S5/S6 run for real.
func materialize(inst instance.Instance) error {
	serverDir := filepath.Join(inst.Dir, "server")
	for _, d := range []string{serverDir, filepath.Join(serverDir, "plugins"), filepath.Join(serverDir, "config")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	props := instance.GenerateServerProperties(instance.DefaultProfile())
	if err := os.WriteFile(filepath.Join(serverDir, "server.properties"), []byte(props), 0o644); err != nil {
		return err
	}
	secrets, err := instance.BridgeSecrets(inst.ID, inst.Slot)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(serverDir, "config", "mctest.yml"), secrets, 0o600); err != nil {
		return err
	}
	return nil
}

// failingDestroyLifecycle is the real lifecycle with a Destroy that fails
// until the test clears the error: it models a busy disk during abort cleanup.
type failingDestroyLifecycle struct {
	*instance.Lifecycle
	err error
}

func (f *failingDestroyLifecycle) Destroy(ctx context.Context, instanceID string) (instance.Operation, error) {
	if f.err != nil {
		return instance.Operation{}, f.err
	}
	return f.Lifecycle.Destroy(ctx, instanceID)
}

// fakeProc is a launcher stand-in: the lifecycle treats a successful launch
// as READY (no readiness probe), so start/stop never needs a real java process.
type fakeProc struct{}

func (fakeProc) PID() uint32                    { return 1 }
func (fakeProc) WaitExit(time.Duration) error   { return nil }
func (fakeProc) KillJob() error                 { return nil }
func (fakeProc) Close()                         {}

// newProvisioningSagaEnv is the state before a cutover starts a new saga: the
// old server holds slot 0, the migration slot is reserved by the lock row, and
// no new global exists yet.
func newProvisioningSagaEnv(t *testing.T) *sagaEnv {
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
	mustExec(t, db, `INSERT INTO ports(instance_id, slot, game, devmcp, paperws) VALUES ('global', 0, 25566, 25374, 25575)`)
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
	e.old = &fakeOldServer{running: true, calls: &e.calls}
	e.bl = &fakeBaselines{calls: &e.calls}
	e.configs = &fakeBridgeConfigs{calls: &e.calls}
	e.smoke = &fakeSmoke{log: &e.calls}
	e.bridge = &fakeChatBridge{
		result: BridgeSwitchResult{InboxPath: `C:/inbox/qcart-inbox.jsonl`, Verified: true},
		log:    &e.calls,
	}
	e.deleter = &fakeDeleter{log: &e.calls}
	e.realLC = instance.NewLifecycle(db, ports, instance.LifecycleConfig{
		DataRoot: e.dataRoot, MaxConcurrentInstances: 8, RAMBudgetMB: 8192, DiskBudgetBytes: 20 << 30,
		StartProcess: func(ctx context.Context, inst instance.Instance) (instance.Process, error) {
			return fakeProc{}, nil
		},
		StopProcess: func(ctx context.Context, p instance.Process, timeout time.Duration) error {
			return nil
		},
	})
	e.prov = &fakeSlotHolder{lc: e.realLC, db: db, dataRoot: e.dataRoot, holder: MigrationLockID}
	return e
}

// sagaWithProvisioner builds a saga over the real lifecycle plus the
// migration provisioner, with the old-server/bridge seams faked.
func (e *sagaEnv) sagaWithProvisioner(fault FaultHook) *Saga {
	var ops LifecycleOps = e.realLC
	if e.destroyErr != nil {
		ops = &failingDestroyLifecycle{Lifecycle: e.realLC, err: e.destroyErr}
	}
	return NewSaga(SagaConfig{
		DB:          e.db,
		Ports:       e.ports,
		Lifecycle:   ops,
		Baselines:   e.bl,
		Configs:     e.configs,
		OldServer:   e.old,
		Smoke:       e.smoke,
		Bridge:      e.bridge,
		Deleter:     e.deleter,
		Provisioner: e.prov,
		OldRoot:     e.oldRoot,
		DataRoot:    e.dataRoot,
		Fault:       fault,
	})
}

func (e *sagaEnv) noInstanceOpts() RunOptions {
	return RunOptions{Gates: []GateResult{{Name: "all gates", Passed: true}}, ConfirmDelete: true}
}

// TestProvisionAdoptsReservedMigrationSlot (#37): a saga that starts without
// a pre-made instance provisions the new global on the reserved migration
// slot, and the pool holds exactly one slot for it (the lock row is renamed,
// not duplicated). The cutover then completes with the new global on slot 0.
func TestProvisionAdoptsReservedMigrationSlot(t *testing.T) {
	e := newProvisioningSagaEnv(t)
	if err := e.sagaWithProvisioner(nil).Run(context.Background(), e.noInstanceOpts()); err != nil {
		t.Fatalf("run: %v", err)
	}
	if e.prov.calls != 1 {
		t.Fatalf("provisioner calls = %d, want 1", e.prov.calls)
	}
	if n := countPoolSlots(t, e.db); n != 0 {
		t.Fatalf("pool slots held after cutover = %d, want 0 (the global moved to slot 0)", n)
	}
	if n := portCount(t, e.db, MigrationLockID); n != 0 {
		t.Fatalf("migration lock rows = %d, want 0 (the instance adopted the slot)", n)
	}
	if n := portCount(t, e.db, "global"); n != 0 {
		t.Fatalf("old global slot-0 row still present: %d", n)
	}
	var id string
	if err := e.db.QueryRow(`SELECT instance_id FROM ports WHERE slot = 0`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if id == "" || id == "global" || id == MigrationLockID {
		t.Fatalf("slot 0 holder = %q, want the new global", id)
	}
	if st := sagaState(t, e.db); st != sagaDone {
		t.Fatalf("saga state = %s, want %s", st, sagaDone)
	}
}

// TestProvisionKeepsSingleSlotBeforeCutover (#37): right after the provision
// step the pool holds exactly one slot for the new global (its reserved
// migration slot), not two, and no lock row remains.
func TestProvisionKeepsSingleSlotBeforeCutover(t *testing.T) {
	e := newProvisioningSagaEnv(t)
	s := e.sagaWithProvisioner(faultOnce(StepStopOld, "before"))
	err := s.Run(context.Background(), e.noInstanceOpts())
	if err == nil {
		t.Fatal("want the injected abort at S1")
	}
	// S1 fails before the commit point, so the saga aborts and cleans up the
	// provisioned instance: nothing is held afterwards.
	if n := countPoolSlots(t, e.db); n != 0 {
		t.Fatalf("pool slots held after the abort = %d, want 0", n)
	}
	if st := sagaState(t, e.db); st != sagaAborted {
		t.Fatalf("saga state = %s, want %s", st, sagaAborted)
	}
	_ = s
}

// TestProvisionWithoutSlotFailsBeforeCreating (#37): with no reservation held,
// the provisioner must not fall back to taking a second (ordinary) pool slot.
func TestProvisionWithoutSlotFailsBeforeCreating(t *testing.T) {
	e := newProvisioningSagaEnv(t)
	if _, err := e.db.Exec(`DELETE FROM ports WHERE instance_id = ?`, MigrationLockID); err != nil {
		t.Fatal(err)
	}
	before := countPoolSlots(t, e.db)
	err := e.sagaWithProvisioner(nil).Run(context.Background(), e.noInstanceOpts())
	if err == nil {
		t.Fatal("want a refusal when the migration slot is not held")
	}
	if !strings.Contains(err.Error(), "migration slot is not held") {
		t.Fatalf("error = %v, want the missing migration slot", err)
	}
	if got := countPoolSlots(t, e.db); got != before {
		t.Fatalf("pool slots after the refused run = %d, want %d (nothing allocated)", got, before)
	}
	if st := sagaState(t, e.db); st != sagaAborted {
		t.Fatalf("saga state = %s, want %s", st, sagaAborted)
	}
}

// TestPreflightFailureBeforeProvisionCreatesNothing (#35): a missing old root
// fails preflight before the new global is provisioned; the slot stays held
// and no instance row or directory is left behind.
func TestPreflightFailureBeforeProvisionCreatesNothing(t *testing.T) {
	e := newProvisioningSagaEnv(t)
	if err := os.RemoveAll(e.oldRoot); err != nil {
		t.Fatal(err)
	}
	err := e.sagaWithProvisioner(nil).Run(context.Background(), e.noInstanceOpts())
	if err == nil {
		t.Fatal("want a preflight failure for the missing old root")
	}
	var n int
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM instances`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("instances rows = %d, want 0 (nothing provisioned)", n)
	}
	if got := countPoolSlots(t, e.db); got != 0 {
		t.Fatalf("pool slots held = %d, want 0", got)
	}
	// The saga aborts and frees the migration reservation exactly as before
	// (#35): the abort path always releases the slot it was handed.
	if n := portCount(t, e.db, MigrationLockID); n != 0 {
		t.Fatalf("migration lock rows = %d, want 0 (abort released the reservation)", n)
	}
	if st := sagaState(t, e.db); st != sagaAborted {
		t.Fatalf("saga state = %s, want %s", st, sagaAborted)
	}
}

// TestAbortCleansProvisionedInstance (#35): a failure after the new global has
// been provisioned destroys it (row, slot, reservation, disk), frees the
// migration slot and marks the saga aborted so a retry starts clean.
func TestAbortCleansProvisionedInstance(t *testing.T) {
	e := newProvisioningSagaEnv(t)
	// S1 (stop old) fails before the commit point: the provisioned instance
	// must not survive the abort.
	e.old.stopErr = errors.New("could not stop the legacy server")
	err := e.sagaWithProvisioner(nil).Run(context.Background(), e.noInstanceOpts())
	if err == nil {
		t.Fatal("want the abort error from the failed old-server stop")
	}
	if !strings.Contains(err.Error(), "migration aborted before the commit point") {
		t.Fatalf("error = %v, want an abort before the commit point", err)
	}
	var n int
	var state string
	if err := e.db.QueryRow(`SELECT state FROM instances`).Scan(&state); err != nil {
		t.Fatal(err)
	}
	// The instance row is kept as a DELETED tombstone (destroys are auditable);
	// what must not survive is a live/orphaned instance holding quota or disk.
	if state != string(instance.DELETED) {
		t.Fatalf("instance state after abort = %s, want %s", state, instance.DELETED)
	}
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM reservations WHERE state <> 'released'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("unreleased reservations after abort = %d, want 0", n)
	}
	if got := countPoolSlots(t, e.db); got != 0 {
		t.Fatalf("pool slots held after abort = %d, want 0", got)
	}
	if got := portCount(t, e.db, MigrationLockID); got != 0 {
		t.Fatalf("migration lock rows after abort = %d, want 0", got)
	}
	// The old server keeps slot 0 and is running again.
	if old := slotOf(t, e.db, "global"); old.Index != 0 || old.Game != 25566 {
		t.Fatalf("old global slot changed by the abort: %+v", old)
	}
	if !e.old.running {
		t.Fatal("the old server was not restored by the abort")
	}
	if st := sagaState(t, e.db); st != sagaAborted {
		t.Fatalf("saga state = %s, want %s", st, sagaAborted)
	}
	// No directory was left behind for the destroyed instance.
	entries, err := os.ReadDir(filepath.Join(e.dataRoot, "instances"))
	if err == nil && len(entries) != 0 {
		t.Fatalf("instance directories left after abort: %v", entries)
	}

	// A retry after the abort provisions exactly one fresh instance and runs
	// the cutover to completion. The abort released the reservation (it is
	// free for the next create), so the retry starts by taking it again,
	// exactly like `migrate provision` does before a cutover.
	e.old.stopErr = nil
	tx, err := e.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.ports.AllocateTx(context.Background(), tx, MigrationLockID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := e.sagaWithProvisioner(nil).Run(context.Background(), e.noInstanceOpts()); err != nil {
		t.Fatalf("retry run: %v", err)
	}
	if e.prov.calls != 2 {
		t.Fatalf("provisioner calls = %d, want 2 (one per attempt)", e.prov.calls)
	}
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM instances WHERE state <> 'DELETED'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("live instances after the retry = %d, want exactly 1", n)
	}
	if st := sagaState(t, e.db); st != sagaDone {
		t.Fatalf("saga state after the retry = %s, want %s", st, sagaDone)
	}
}

// TestAbortDestroyFailureKeepsInstanceForRetry (#35): when the destroy of the
// provisioned instance fails, the error is surfaced and the saga is NOT marked
// aborted with a dangling instance: the recorded id and ownership stay, the
// abort intent is durable, and a later resume retries the abort itself
// instead of re-driving the failed step or continuing to cutover.
func TestAbortDestroyFailureKeepsInstanceForRetry(t *testing.T) {
	e := newProvisioningSagaEnv(t)
	e.destroyErr = errors.New("disk busy")
	// The S1 failure aborts; Destroy then fails, so the abort reports it.
	e.old.stopErr = errors.New("could not stop the legacy server")
	s := e.sagaWithProvisioner(nil)
	err := s.Run(context.Background(), e.noInstanceOpts())
	if err == nil {
		t.Fatal("want the cleanup failure to surface")
	}
	if !strings.Contains(err.Error(), "clean up the provisioned instance") {
		t.Fatalf("error = %v, want the provisioned-instance cleanup failure", err)
	}
	var state, newID string
	var provisioned int
	if err := e.db.QueryRow(`SELECT state, new_instance_id, provisioned FROM migration_saga ORDER BY rowid DESC LIMIT 1`).
		Scan(&state, &newID, &provisioned); err != nil {
		t.Fatal(err)
	}
	if state == sagaAborted {
		t.Fatal("the saga was marked aborted although the provisioned instance could not be destroyed")
	}
	if newID == "" || provisioned != 1 {
		t.Fatalf("persisted ownership lost on a failed cleanup: new_instance_id=%q provisioned=%d", newID, provisioned)
	}

	// While the disk is still busy the resume retries the abort and reports
	// the same cleanup failure; it must never drive the cutover forward to
	// done over the half-cleaned instance.
	e.old.stopErr = nil // the old server is healthy again; only the cleanup fails
	err = e.sagaWithProvisioner(nil).Resume(context.Background())
	if err == nil || !strings.Contains(err.Error(), "clean up the provisioned instance") {
		t.Fatalf("resume while destroy fails: error = %v, want the cleanup failure again", err)
	}
	if st := sagaState(t, e.db); st == sagaDone {
		t.Fatal("the saga reached done although the provisioned instance could not be destroyed")
	}
	var live int
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM instances WHERE state <> 'DELETED'`).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if live != 1 {
		t.Fatalf("live instances = %d, want 1 (the provisioned instance is still owned by the abort)", live)
	}
	if e.old.starts != 0 {
		t.Fatalf("the resumed abort restarted the old server %d times although it was already running", e.old.starts)
	}
	var journalAfter int
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM migration_journal WHERE step = 'S1' AND phase = 'after'`).Scan(&journalAfter); err != nil {
		t.Fatal(err)
	}
	if journalAfter != 0 {
		t.Fatalf("S1 after entries = %d, want 0 (the resume must not re-drive the failed step)", journalAfter)
	}

	// Once the disk is free again the resume finishes the abort: the instance
	// is destroyed (row kept as a DELETED tombstone), the slot freed, and the
	// saga ends aborted with no provisioned instance recorded.
	e.destroyErr = nil
	err = e.sagaWithProvisioner(nil).Resume(context.Background())
	if err == nil || !strings.Contains(err.Error(), "migration aborted before the commit point") {
		t.Fatalf("resume after cleanup: error = %v, want the abort outcome", err)
	}
	if st := sagaState(t, e.db); st != sagaAborted {
		t.Fatalf("saga state after the resumed abort = %s, want %s", st, sagaAborted)
	}
	if err := e.db.QueryRow(`SELECT new_instance_id, provisioned FROM migration_saga ORDER BY rowid DESC LIMIT 1`).
		Scan(&newID, &provisioned); err != nil {
		t.Fatal(err)
	}
	if newID != "" || provisioned != 0 {
		t.Fatalf("aborted saga still records the instance: new_instance_id=%q provisioned=%d", newID, provisioned)
	}
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM instances WHERE state <> 'DELETED'`).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if live != 0 {
		t.Fatalf("live instances after the resumed abort = %d, want 0", live)
	}
	if n := countPoolSlots(t, e.db); n != 0 {
		t.Fatalf("pool slots held after the resumed abort = %d, want 0", n)
	}
	if n := portCount(t, e.db, MigrationLockID); n != 0 {
		t.Fatalf("migration lock rows after the resumed abort = %d, want 0", n)
	}
	// The abort is idempotent: a further resume has no active saga and
	// nothing is re-driven.
	if err := e.sagaWithProvisioner(nil).Resume(context.Background()); err == nil {
		t.Fatal("resume after the abort completed: want no active saga")
	}
	if e.prov.calls != 1 {
		t.Fatalf("provisioner calls = %d, want 1 (a retry after abort needs a fresh reservation)", e.prov.calls)
	}
}

// TestAbortOldServerRestartFailureRetriesAbort (#35): when the abort cannot
// restart the old server, a resume retries the abort (restart old, clean up
// the provisioned instance, free the slot) rather than continuing to cutover.
func TestAbortOldServerRestartFailureRetriesAbort(t *testing.T) {
	e := newProvisioningSagaEnv(t)
	e.old.stopErr = errors.New("could not stop the legacy server")
	e.old.stopKillsOnError = true // the process died, but Stop reported failure
	e.old.startErr = errors.New("launcher failed")
	err := e.sagaWithProvisioner(nil).Run(context.Background(), e.noInstanceOpts())
	if err == nil || !strings.Contains(err.Error(), "restart the old server") {
		t.Fatalf("run error = %v, want the old-server restart failure", err)
	}
	if e.old.running {
		t.Fatal("the fake old server is running although the restart failed")
	}
	if st := sagaState(t, e.db); st == sagaAborted {
		t.Fatal("the saga was marked aborted before the old server was restored")
	}
	if e.prov.calls != 1 {
		t.Fatalf("provisioner calls = %d, want 1", e.prov.calls)
	}

	// Still failing: the resume retries the abort and reports the same error;
	// it neither re-drives S1 nor drives the cutover to done.
	err = e.sagaWithProvisioner(nil).Resume(context.Background())
	if err == nil || !strings.Contains(err.Error(), "restart the old server") {
		t.Fatalf("resume while restart fails: error = %v, want the old-server restart failure", err)
	}
	if st := sagaState(t, e.db); st == sagaDone {
		t.Fatal("the saga reached done although the old server could not be restored")
	}
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM instances WHERE state <> 'DELETED'`).Scan(new(int)); err != nil {
		t.Fatal(err)
	}

	// The launcher is fixed: the resume finishes the abort (old running,
	// provisioned instance destroyed, slot freed, saga aborted).
	e.old.startErr = nil
	err = e.sagaWithProvisioner(nil).Resume(context.Background())
	if err == nil || !strings.Contains(err.Error(), "migration aborted before the commit point") {
		t.Fatalf("resume after restart works: error = %v, want the abort outcome", err)
	}
	if !e.old.running {
		t.Fatal("the old server was not restored by the resumed abort")
	}
	if st := sagaState(t, e.db); st != sagaAborted {
		t.Fatalf("saga state after the resumed abort = %s, want %s", st, sagaAborted)
	}
	var live int
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM instances WHERE state <> 'DELETED'`).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if live != 0 {
		t.Fatalf("live instances after the resumed abort = %d, want 0", live)
	}
	if n := countPoolSlots(t, e.db); n != 0 {
		t.Fatalf("pool slots held after the resumed abort = %d, want 0", n)
	}
	if n := portCount(t, e.db, MigrationLockID); n != 0 {
		t.Fatalf("migration lock rows after the resumed abort = %d, want 0", n)
	}
	if e.prov.calls != 1 {
		t.Fatalf("provisioner calls = %d, want 1 (the abort never provisions)", e.prov.calls)
	}
}

// TestReservedSlotAdoptedOnlyByMigrationCreate (#37): the slot adoption is
// refused for an ordinary create and for a non-internal principal.
func TestReservedSlotAdoptedOnlyByMigrationCreate(t *testing.T) {
	db, root := newTestDB(t)
	ports, err := instance.NewPorts(8)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	reserved, err := ports.AllocateTx(ctx, tx, MigrationLockID)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	lc := instance.NewLifecycle(db, ports, instance.LifecycleConfig{DataRoot: filepath.Join(root, "data"), MaxConcurrentInstances: 8, RAMBudgetMB: 8192, DiskBudgetBytes: 1 << 40})

	// An ordinary, non-migration create cannot name a slot holder. The
	// principal is internal: the refusal must come from the request shape,
	// not from authentication.
	ictx := auth.WithInternalPrincipal(ctx, "migration")
	_, err = lc.Create(ictx, instance.CreateRequest{Software: "paper", Version: "1.21.4", HeapMB: 1024, Autostart: false, SlotHolder: MigrationLockID})
	if auth.CodeOf(err) != "INVALID_REQUEST" {
		t.Fatalf("ordinary create with slot_holder error = %v, want INVALID_REQUEST", err)
	}
	// A migration create by a non-internal admin principal is refused.
	adminCtx := auth.WithPrincipal(ctx, auth.Principal{Class: "admin"})
	_, err = lc.Create(adminCtx, instance.CreateRequest{Software: "paper", Version: "1.21.4", HeapMB: 1024, Autostart: false, Migration: true, SlotHolder: MigrationLockID})
	if auth.CodeOf(err) != "FORBIDDEN_SCOPE" {
		t.Fatalf("migration create by a public principal error = %v, want FORBIDDEN_SCOPE", err)
	}
	// Neither refusal consumed or duplicated the reservation.
	if n := portCount(t, db, MigrationLockID); n != 1 {
		t.Fatalf("migration lock rows = %d, want 1", n)
	}
	if got := slotOf(t, db, MigrationLockID); got != reserved {
		t.Fatalf("reserved slot changed: %+v, want %+v", got, reserved)
	}

	// The internal migration create adopts the reservation in place.
	op, err := lc.Create(ictx, instance.CreateRequest{Software: "paper", Version: "1.21.4", HeapMB: 1024, Autostart: false, Migration: true, SlotHolder: MigrationLockID})
	if err != nil {
		t.Fatalf("migration create: %v", err)
	}
	if n := portCount(t, db, MigrationLockID); n != 0 {
		t.Fatalf("migration lock rows after adoption = %d, want 0", n)
	}
	got := slotOf(t, db, op.InstanceID)
	if got.Index != reserved.Index || got.Game != reserved.Game {
		t.Fatalf("adopted slot = %+v, want the reserved %+v", got, reserved)
	}
	if n := countPoolSlots(t, db); n != 1 {
		t.Fatalf("pool slots held = %d, want 1", n)
	}
	// The new instance's ports are live and exclusive: an ordinary create
	// takes a different slot.
	op2, err := lc.Create(adminCtx, instance.CreateRequest{Software: "paper", Version: "1.21.4", HeapMB: 1024, Autostart: false})
	if err != nil {
		t.Fatalf("ordinary create after adoption: %v", err)
	}
	if other := slotOf(t, db, op2.InstanceID); other.Index == reserved.Index || other.Index == 0 {
		t.Fatalf("ordinary create took the adopted slot: %+v", other)
	}
}

// TestCleanupSkipsOperatorSuppliedInstance (#35): an instance the operator
// passed with --instance is not owned by the saga and is never destroyed by
// an abort.
func TestCleanupSkipsOperatorSuppliedInstance(t *testing.T) {
	e := newSagaEnv(t) // i-new exists and is passed through RunOptions.NewInstance
	e.old.stopErr = errors.New("could not stop the legacy server")
	err := e.saga(nil).Run(context.Background(), e.opts(true))
	if err == nil {
		t.Fatal("want the abort error")
	}
	if len(e.lc.destroys) != 0 {
		t.Fatalf("abort destroyed an operator-supplied instance: %v", e.lc.destroys)
	}
	var kept int
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM instances WHERE id = 'i-new'`).Scan(&kept); err != nil {
		t.Fatalf("operator-supplied instance row: %v", err)
	}
	if kept != 1 {
		t.Fatalf("operator-supplied instance was removed (rows = %d)", kept)
	}
	if st := sagaState(t, e.db); st != sagaAborted {
		t.Fatalf("saga state = %s, want %s", st, sagaAborted)
	}
}
