package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mctest/internal/baseline"
	"mctest/internal/config"
	"mctest/internal/daemon/migration"
	"mctest/internal/instance"
	"mctest/internal/store"
)

// The fakes below stand in for the process/world side: the tests never boot a
// server, touch the legacy process or delete a folder.

type cutoverFakeLifecycle struct {
	inst    instance.Instance
	running bool
}

func (f *cutoverFakeLifecycle) Get(ctx context.Context, id string) (instance.Instance, error) {
	if id != f.inst.ID {
		return instance.Instance{}, errors.New("NOT_FOUND")
	}
	got := f.inst
	if f.running {
		got.State = instance.READY
	} else {
		got.State = instance.STOPPED
	}
	return got, nil
}

func (f *cutoverFakeLifecycle) Start(ctx context.Context, id string) (instance.Operation, error) {
	f.running = true
	return instance.Operation{ID: "op-start", State: instance.OpSucceeded}, nil
}

func (f *cutoverFakeLifecycle) Stop(ctx context.Context, id string) (instance.Operation, error) {
	f.running = false
	return instance.Operation{ID: "op-stop", State: instance.OpSucceeded}, nil
}

func (f *cutoverFakeLifecycle) Destroy(ctx context.Context, id string) (instance.Operation, error) {
	f.running = false
	return instance.Operation{ID: "op-destroy", State: instance.OpSucceeded}, nil
}

type cutoverFakeOldServer struct {
	running bool
	stops   int
	starts  int
}

func (f *cutoverFakeOldServer) Running(ctx context.Context) (bool, error)  { return f.running, nil }
func (f *cutoverFakeOldServer) PortFree(ctx context.Context) (bool, error) { return !f.running, nil }
func (f *cutoverFakeOldServer) Stop(ctx context.Context) error {
	f.stops++
	f.running = false
	return nil
}
func (f *cutoverFakeOldServer) Start(ctx context.Context) error {
	f.starts++
	f.running = true
	return nil
}

type cutoverFakeBaselines struct {
	captured map[string]baseline.Baseline
	profiles []baseline.CaptureProfile
}

func (f *cutoverFakeBaselines) CaptureExternalStopped(ctx context.Context, root string, p baseline.CaptureProfile) (baseline.BaselineID, error) {
	f.profiles = append(f.profiles, p)
	if f.captured == nil {
		f.captured = map[string]baseline.Baseline{}
	}
	id := fmt.Sprintf("bl-%d", len(f.captured)+1)
	f.captured[id] = baseline.Baseline{ID: id, State: baseline.BaselineReady, Owner: p.Owner, CreatedAt: time.Now()}
	return id, nil
}

func (f *cutoverFakeBaselines) Get(ctx context.Context, id string) (baseline.Baseline, error) {
	b, ok := f.captured[id]
	if !ok {
		return baseline.Baseline{}, errors.New("NOT_FOUND")
	}
	return b, nil
}

func (f *cutoverFakeBaselines) List(ctx context.Context, owner string) ([]baseline.Baseline, error) {
	var out []baseline.Baseline
	for _, b := range f.captured {
		if owner == "" || b.Owner == owner {
			out = append(out, b)
		}
	}
	return out, nil
}

func (f *cutoverFakeBaselines) RestoreTo(ctx context.Context, id, instanceID string) error {
	return nil
}

func (f *cutoverFakeBaselines) Discard(ctx context.Context, id string) error {
	delete(f.captured, id)
	return nil
}

type cutoverFakeConfigs struct {
	applied, verified int
}

func (f *cutoverFakeConfigs) Apply(ctx context.Context, c migration.CutoverConfig) error {
	f.applied++
	return nil
}

func (f *cutoverFakeConfigs) Verify(ctx context.Context, c migration.CutoverConfig) error {
	f.verified++
	return nil
}

type cutoverFakeSmoke struct {
	calls int
	err   error
}

func (f *cutoverFakeSmoke) Smoke(ctx context.Context, inst instance.Instance) error {
	f.calls++
	return f.err
}

type cutoverFakeBridge struct {
	switches  int
	rollbacks int
}

func (f *cutoverFakeBridge) Switch(ctx context.Context) (migration.BridgeSwitchResult, error) {
	f.switches++
	return migration.BridgeSwitchResult{InboxPath: `C:\inbox\qcart-inbox.jsonl`, Verified: true}, nil
}

func (f *cutoverFakeBridge) Rollback(ctx context.Context) error { f.rollbacks++; return nil }

type cutoverFakeDeleter struct{ roots []string }

func (f *cutoverFakeDeleter) DeleteOld(ctx context.Context, root string) error {
	f.roots = append(f.roots, root)
	return nil
}

// cutoverTestEnv is the real cutover command over a temp data root with the
// process/world side faked.
type cutoverTestEnv struct {
	env       cutoverEnv
	db        *sql.DB
	out       *strings.Builder
	lc        *cutoverFakeLifecycle
	old       *cutoverFakeOldServer
	configs   *cutoverFakeConfigs
	smoke     *cutoverFakeSmoke
	bridge    *cutoverFakeBridge
	deleter   *cutoverFakeDeleter
	baselines *cutoverFakeBaselines
	inst      instance.Instance
}

func newCutoverTestEnv(t *testing.T) *cutoverTestEnv {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	db := st.DB()
	dataRoot := filepath.Join(dir, "data")
	oldRoot := filepath.Join(dir, "old-server")
	if err := os.MkdirAll(oldRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	ports, err := instance.NewPorts(8)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO ports(instance_id, slot, game, devmcp, paperws) VALUES ('global', 0, 25566, 25374, 25575)`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ports.AllocateTx(ctx, tx, migration.MigrationLockID); err != nil {
		t.Fatal(err)
	}
	newSlot, err := ports.AllocateTx(ctx, tx, "i-new")
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	instDir := filepath.Join(dataRoot, "instances", "i-new")
	serverDir := filepath.Join(instDir, "server")
	if err := os.MkdirAll(serverDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(serverDir, "server.properties"),
		[]byte(fmt.Sprintf("motd=test\nserver-port=%d\n", newSlot.Game)), 0o644); err != nil {
		t.Fatal(err)
	}
	inst := instance.Instance{ID: "i-new", State: instance.STOPPED, Category: instance.Temporary,
		Owner: "migration", Dir: instDir, Slot: newSlot}
	if _, err := db.Exec(`INSERT INTO instances(id, state, category, owner, slot) VALUES ('i-new','STOPPED','temporary','migration',?)`,
		newSlot.Index); err != nil {
		t.Fatal(err)
	}

	e := &cutoverTestEnv{
		db:        db,
		out:       &strings.Builder{},
		lc:        &cutoverFakeLifecycle{inst: inst},
		old:       &cutoverFakeOldServer{running: true},
		configs:   &cutoverFakeConfigs{},
		smoke:     &cutoverFakeSmoke{},
		bridge:    &cutoverFakeBridge{},
		deleter:   &cutoverFakeDeleter{},
		baselines: &cutoverFakeBaselines{},
		inst:      inst,
	}
	e.env = cutoverEnv{
		root: dataRoot, cfg: config.Default(), st: st, ports: ports, oldDir: oldRoot, stdout: e.out,
		wiring: &cutoverWiring{
			lifecycle: e.lc,
			oldServer: e.old,
			bridge:    e.bridge,
			configs:   e.configs,
			smoke:     e.smoke,
			deleter:   e.deleter,
			baselines: e.baselines,
		},
	}
	return e
}

func (e *cutoverTestEnv) run(t *testing.T, opts cutoverOptions) error {
	t.Helper()
	return runCutover(context.Background(), e.env, opts)
}

func (e *cutoverTestEnv) sagaState(t *testing.T) string {
	t.Helper()
	var state string
	if err := e.db.QueryRow(`SELECT state FROM migration_saga ORDER BY rowid DESC LIMIT 1`).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

// setPersistedGates records a green (or not) §18 gate result for the instance,
// replacing the removed --gates-ok self-attestation.
func (e *cutoverTestEnv) setPersistedGates(t *testing.T, instanceID string, green bool) {
	t.Helper()
	ok := 0
	if green {
		ok = 1
	}
	if _, err := e.db.Exec(`INSERT INTO migration_gates(instance_id, gates_ok, ran_at, evidence) VALUES (?,?,?,?)
		ON CONFLICT(instance_id) DO UPDATE SET gates_ok=excluded.gates_ok, ran_at=excluded.ran_at, evidence=excluded.evidence`,
		instanceID, ok, "2026-01-01T00:00:00.000Z", `[]`); err != nil {
		t.Fatal(err)
	}
}

// TestCutoverDryRunCLI drives the real cutover command wiring with the
// process/world side faked and the dry old-server wrapper in the saga path: the
// plan lists S0..S10, the saga reaches the S10 gate, deletion never runs, and
// the rehearsal rollback completes (its simulated restart satisfies reverseOld).
func TestCutoverDryRunCLI(t *testing.T) {
	e := newCutoverTestEnv(t)
	// A dry run never stops the legacy server, so it must already be stopped.
	e.old.running = false
	e.env.wiring.oldServer = &dryOldServer{inner: e.old, out: e.out}
	e.setPersistedGates(t, "i-new", true)
	if err := e.run(t, cutoverOptions{dryRun: true, instanceID: "i-new"}); err != nil {
		t.Fatalf("cutover dry run: %v\noutput:\n%s", err, e.out.String())
	}
	if e.old.starts != 0 || e.old.stops != 0 {
		t.Fatalf("the dry run touched the real legacy server: starts=%d stops=%d", e.old.starts, e.old.stops)
	}

	for _, step := range []string{"S0", "S1", "S2", "S3", "S4", "S5", "S6", "S7", "S8", "S9", "S10"} {
		if !strings.Contains(e.out.String(), fmt.Sprintf("%-3s", step)) {
			t.Errorf("the printed plan does not list %s:\n%s", step, e.out.String())
		}
	}
	if len(e.deleter.roots) != 0 {
		t.Fatalf("dry run deleted %v", e.deleter.roots)
	}
	if e.smoke.calls != 1 || e.configs.applied == 0 || e.configs.verified == 0 || e.bridge.switches != 1 {
		t.Fatalf("dry run did not reach S9: smoke=%d applied=%d verified=%d bridge=%d",
			e.smoke.calls, e.configs.applied, e.configs.verified, e.bridge.switches)
	}
	if !strings.Contains(e.out.String(), "deletion skipped") {
		t.Fatalf("output does not report the skipped deletion:\n%s", e.out.String())
	}
	if !strings.Contains(e.out.String(), "rehearsal") {
		t.Fatalf("output does not describe itself as a rehearsal:\n%s", e.out.String())
	}
	if !strings.Contains(e.out.String(), "S2-S9 run for real") {
		t.Fatalf("output does not say which steps run for real:\n%s", e.out.String())
	}
	if state := e.sagaState(t); state != "rolled_back" {
		t.Fatalf("saga state = %s, want rolled_back after the rehearsal", state)
	}
}

// TestDryRunFailureParksForManualRollback: a failed rehearsal step after the
// commit point is not rolled back automatically, so the output must say the
// rollback is manual instead of implying the rehearsal was already reversed.
func TestDryRunFailureParksForManualRollback(t *testing.T) {
	e := newCutoverTestEnv(t)
	e.old.running = false
	e.env.wiring.oldServer = &dryOldServer{inner: e.old, out: e.out}
	e.setPersistedGates(t, "i-new", true)
	e.smoke.err = errors.New("smoke failed")
	if err := e.run(t, cutoverOptions{dryRun: true, instanceID: "i-new"}); err == nil {
		t.Fatal("want the failed rehearsal step to surface an error")
	}
	out := e.out.String()
	if !strings.Contains(out, "did not reach its rollback") || !strings.Contains(out, "--rollback") {
		t.Fatalf("output does not say the rollback is manual:\n%s", out)
	}
	if strings.Contains(out, "dry run rolled back") {
		t.Fatalf("output claims the rehearsal was rolled back:\n%s", out)
	}
	if state := e.sagaState(t); state != "awaiting_decision" {
		t.Fatalf("saga state = %s, want awaiting_decision", state)
	}
}

// TestCutoverRefusesStoppedOldServer: a new cutover needs the legacy server
// running; only a resume may continue without it.
func TestCutoverRefusesStoppedOldServer(t *testing.T) {
	e := newCutoverTestEnv(t)
	e.old.running = false
	err := e.run(t, cutoverOptions{})
	if err == nil || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("error = %v, want a refusal for the stopped old server", err)
	}
}

// TestCutoverRefusesWithoutPersistedGates: a new cutover requires a persisted
// green gate result for the instance; --gates-ok no longer fabricates one.
func TestCutoverRefusesWithoutPersistedGates(t *testing.T) {
	e := newCutoverTestEnv(t)
	// Old server is running by default, so preflight reaches the gates check.
	// No persisted gates: cutover refuses before touching the old server.
	err := e.run(t, cutoverOptions{instanceID: "i-new"})
	if err == nil || !strings.Contains(err.Error(), "gates not green for instance i-new") {
		t.Fatalf("error = %v, want a gates-not-green refusal", err)
	}
	// Persisted green gates, old server stopped (a dry run never stops it):
	// cutover proceeds past preflight to the S10 gate and rolls back.
	e.old.running = false
	e.setPersistedGates(t, "i-new", true)
	if err := e.run(t, cutoverOptions{dryRun: true, instanceID: "i-new"}); err != nil {
		t.Fatalf("cutover with persisted green gates: %v", err)
	}
}

// TestDryRunAbortReleasesSlot: a pre-S1 failure in a dry run must still abort
// the saga and free the migration slot. abortPreCommit restarts the old server
// and verifies it; the dry wrapper's simulated restart must satisfy that check.
func TestDryRunAbortReleasesSlot(t *testing.T) {
	e := newCutoverTestEnv(t)
	e.old.running = false
	e.env.oldDir = filepath.Join(t.TempDir(), "missing-old-server")
	e.env.wiring.oldServer = &dryOldServer{inner: e.old, out: e.out}
	e.setPersistedGates(t, "i-new", true)
	if err := e.run(t, cutoverOptions{dryRun: true, instanceID: "i-new"}); err == nil {
		t.Fatal("want the S0 preflight failure")
	}
	if state := e.sagaState(t); state != "aborted" {
		t.Fatalf("saga state = %s, want aborted", state)
	}
	var n int
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM ports WHERE instance_id = ?`, migration.MigrationLockID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("migration slot rows = %d, want 0 (released)", n)
	}
}

// TestDryRunRefusesRunningOldServer (I4): a dry run cannot stop the real
// server, so it refuses instead of pretending the capture is safe.
func TestDryRunRefusesRunningOldServer(t *testing.T) {
	e := newCutoverTestEnv(t)
	err := e.run(t, cutoverOptions{dryRun: true})
	if err == nil || !strings.Contains(err.Error(), "stop it first") {
		t.Fatalf("error = %v, want a dry-run refusal while the old server runs", err)
	}
}

// TestDryRunWithConfirmNeverDeletes (I6): --confirm cannot make a dry run
// delete or commit the deletion.
func TestDryRunWithConfirmNeverDeletes(t *testing.T) {
	e := newCutoverTestEnv(t)
	e.old.running = false
	e.setPersistedGates(t, "i-new", true)
	if err := e.run(t, cutoverOptions{dryRun: true, confirm: true, instanceID: "i-new"}); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if len(e.deleter.roots) != 0 {
		t.Fatalf("dry run with --confirm deleted %v", e.deleter.roots)
	}
	var committed sql.NullString
	if err := e.db.QueryRow(`SELECT delete_committed_at FROM migration_saga ORDER BY rowid DESC LIMIT 1`).Scan(&committed); err != nil {
		t.Fatal(err)
	}
	if committed.Valid && committed.String != "" {
		t.Fatal("dry run recorded the irreversible deletion boundary")
	}
}

// TestDryRunRefusesRealRollback (I7): a dry run cannot reverse a real cutover.
func TestDryRunRefusesRealRollback(t *testing.T) {
	e := newCutoverTestEnv(t)
	for _, opts := range []cutoverOptions{
		{dryRun: true, rollback: true},
		{dryRun: true, decide: "rollback"},
	} {
		err := e.run(t, opts)
		if err == nil || !strings.Contains(err.Error(), "cannot roll back") {
			t.Fatalf("opts %+v: error = %v, want a refusal", opts, err)
		}
	}
}

// TestResumeConfirmAfterS10GateDeletes (I1/I2): the gate persists an
// awaiting_decision row; --resume --confirm resolves it and deletes, and the
// printed recovery names that working command.
func TestResumeConfirmAfterS10GateDeletes(t *testing.T) {
	ctx := context.Background()
	e := newCutoverTestEnv(t)
	e.setPersistedGates(t, "i-new", true)
	err := e.run(t, cutoverOptions{instanceID: "i-new"})
	if !errors.Is(err, migration.ErrConfirmRequired) {
		t.Fatalf("run error = %v, want ErrConfirmRequired", err)
	}
	if len(e.deleter.roots) != 0 {
		t.Fatal("deleted before confirmation")
	}
	if !strings.Contains(e.out.String(), "--decide forward --confirm") {
		t.Fatalf("recovery output does not name the working command:\n%s", e.out.String())
	}
	if err := e.run(t, cutoverOptions{resume: true, confirm: true}); err != nil {
		t.Fatalf("resume --confirm: %v\noutput:\n%s", err, e.out.String())
	}
	if len(e.deleter.roots) != 1 {
		t.Fatalf("deleted roots = %v, want exactly one after --resume --confirm", e.deleter.roots)
	}

	// I2: a finished saga has nothing to resume; the message must say so.
	s, err := e.env.buildSaga(false)
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	reportCutoverFailure(ctx, s, &out, migration.ErrIrreversible)
	if strings.Contains(out.String(), "--resume") {
		t.Fatalf("a done saga must not be told to --resume:\n%s", out.String())
	}

	// I2: an awaiting row after the boundary is resumed forward, not rolled back.
	if _, err := e.db.Exec(`UPDATE migration_saga SET state='awaiting_decision', pending_step='S10', delete_started_at='2026-01-01T00:00:00.000Z'`); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	reportCutoverFailure(ctx, s, &out, migration.ErrIrreversible)
	if !strings.Contains(out.String(), "--decide forward") {
		t.Fatalf("an awaiting saga must be told to resume forward:\n%s", out.String())
	}
}

// TestResumeConfirmOnlyResolvesS10Gate: --confirm is the deletion confirmation,
// so it must not silently retry a parked S2-S9 failure forward.
func TestResumeConfirmOnlyResolvesS10Gate(t *testing.T) {
	e := newCutoverTestEnv(t)
	if _, err := e.db.Exec(`INSERT INTO migration_saga(id, state, step, pending_step, direction, gates_ok, confirm_delete, old_root, new_instance_id, decisions_json, old_stopped_at)
		VALUES ('s1','awaiting_decision','S1','S2','forward',1,0,?,'i-new','{}','2026-01-01T00:00:00.000Z')`, e.env.oldDir); err != nil {
		t.Fatal(err)
	}
	if err := e.run(t, cutoverOptions{resume: true, confirm: true}); err == nil {
		t.Fatal("want the parked S2 failure to ask for a decision")
	}
	var decisions string
	if err := e.db.QueryRow(`SELECT decisions_json FROM migration_saga WHERE id='s1'`).Scan(&decisions); err != nil {
		t.Fatal(err)
	}
	if decisions != "{}" {
		t.Fatalf("decisions = %s, want --confirm to leave a pre-S10 decision untouched", decisions)
	}
}

// TestDecideRollbackRefusedAfterDeleteStarted (I2): the rollback decision is
// refused before it is persisted, so the operator cannot loop.
func TestDecideRollbackRefusedAfterDeleteStarted(t *testing.T) {
	e := newCutoverTestEnv(t)
	if _, err := e.db.Exec(`INSERT INTO migration_saga(id, state, pending_step, direction, gates_ok, confirm_delete, old_root, new_instance_id, decisions_json, delete_started_at)
		VALUES ('s1','awaiting_decision','S10','forward',1,1,?,'i-new','{}','2026-01-01T00:00:00.000Z')`, e.env.oldDir); err != nil {
		t.Fatal(err)
	}
	s, err := e.env.buildSaga(false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Decide(context.Background(), migration.Decision{ResumeForward: false}); !errors.Is(err, migration.ErrIrreversible) {
		t.Fatalf("decide error = %v, want ErrIrreversible", err)
	}
	var decisions string
	if err := e.db.QueryRow(`SELECT decisions_json FROM migration_saga WHERE id='s1'`).Scan(&decisions); err != nil {
		t.Fatal(err)
	}
	if decisions != "{}" {
		t.Fatalf("decisions = %s, want the rollback decision refused before persisting", decisions)
	}
}

// TestCutoverSagaCaptureProfile (I3): the migration capture carries the
// configured identity allowlist.
func TestCutoverSagaCaptureProfile(t *testing.T) {
	e := newCutoverTestEnv(t)
	e.old.running = false
	e.env.cfg.AllowedPlayerIdentities = []string{"qcart", "AgentView"}
	e.setPersistedGates(t, "i-new", true)
	if err := e.run(t, cutoverOptions{dryRun: true, instanceID: "i-new"}); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if len(e.baselines.profiles) == 0 {
		t.Fatal("no capture ran")
	}
	var names []string
	for _, id := range e.baselines.profiles[0].Allowed {
		names = append(names, id.Name)
	}
	if strings.Join(names, ",") != "qcart,AgentView" {
		t.Fatalf("capture allowlist = %v, want [qcart AgentView]", names)
	}
}

// TestDryOldServerNeverTouchesTheProcess (I5): the dry wrapper simulates the
// stop and never restarts the real server.
func TestDryOldServerNeverTouchesTheProcess(t *testing.T) {
	ctx := context.Background()
	inner := &cutoverFakeOldServer{running: true}
	var out strings.Builder
	d := &dryOldServer{inner: inner, out: &out}
	if err := d.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if inner.stops != 0 {
		t.Fatal("dry stop touched the real server")
	}
	if running, _ := d.Running(ctx); running {
		t.Fatal("the dry stop was not simulated")
	}
	if err := d.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if inner.starts != 0 {
		t.Fatal("dry start restarted the real server")
	}
	if running, _ := d.Running(ctx); !running {
		t.Fatal("the simulated restart is not reported by Running")
	}
}

// TestDryDeleterRemovesNothing (I6): the dry deleter only reports.
func TestDryDeleterRemovesNothing(t *testing.T) {
	target := filepath.Join(t.TempDir(), "old-server")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	d := &dryDeleter{out: &out}
	if err := d.DeleteOld(context.Background(), target); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatal("the dry deleter removed the folder")
	}
	if !strings.Contains(out.String(), target) {
		t.Fatalf("output does not report the target:\n%s", out.String())
	}
}

// TestPatchYAML (I6): the key is patched in its own section only and every
// other line is preserved; a missing file is created with the value.
func TestPatchYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yml")
	body := "server:\n  host: 127.0.0.1\n  port: 1111\ntools:\n  port: 2222\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := patchYAML(path, "server", "port", "3333"); err != nil {
		t.Fatal(err)
	}
	if got, _ := readYAMLValue(path, "server", "port"); got != "3333" {
		t.Fatalf("server.port = %q, want 3333", got)
	}
	if got, _ := readYAMLValue(path, "tools", "port"); got != "2222" {
		t.Fatalf("tools.port = %q, want the untouched 2222", got)
	}
	if got, _ := readYAMLValue(path, "server", "host"); got != "127.0.0.1" {
		t.Fatalf("server.host = %q, want it preserved", got)
	}

	missing := filepath.Join(t.TempDir(), "sub", "config.yml")
	if err := patchYAML(missing, "websocket", "port", "25575"); err != nil {
		t.Fatal(err)
	}
	if got, err := readYAMLValue(missing, "websocket", "port"); err != nil || got != "25575" {
		t.Fatalf("created file value = %q, %v", got, err)
	}

	// #157: a same-named key in a nested subsection belongs to that subsection,
	// not to the section being patched or verified.
	nested := filepath.Join(t.TempDir(), "nested.yml")
	nestedBody := "server:\n  http:\n    port: 1\n  port: 25565\n"
	if err := os.WriteFile(nested, []byte(nestedBody), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := readYAMLValue(nested, "server", "port"); err != nil || got != "25565" {
		t.Fatalf("server.port = %q, %v; want the direct child 25565, not the nested http.port", got, err)
	}
	if err := patchYAML(nested, "server", "port", "25566"); err != nil {
		t.Fatal(err)
	}
	if got, err := readYAMLValue(nested, "server", "port"); err != nil || got != "25566" {
		t.Fatalf("server.port = %q, %v; want 25566", got, err)
	}
	raw, err := os.ReadFile(nested)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "    port: 1") {
		t.Fatalf("nested http.port was rewritten:\n%s", raw)
	}
}
