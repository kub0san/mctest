package main

import (
	"context"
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

// The fakes below stand in for the process/world side: the test never boots a
// server, touches the legacy process or deletes a folder.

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

type cutoverFakeOldServer struct{ running bool }

func (f *cutoverFakeOldServer) Running(ctx context.Context) (bool, error)  { return f.running, nil }
func (f *cutoverFakeOldServer) PortFree(ctx context.Context) (bool, error) { return !f.running, nil }
func (f *cutoverFakeOldServer) Stop(ctx context.Context) error             { f.running = false; return nil }
func (f *cutoverFakeOldServer) Start(ctx context.Context) error            { f.running = true; return nil }

type cutoverFakeBaselines struct{ captured map[string]baseline.Baseline }

func (f *cutoverFakeBaselines) CaptureExternalStopped(root string, p baseline.CaptureProfile) (baseline.BaselineID, error) {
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

type cutoverFakeSmoke struct{ calls int }

func (f *cutoverFakeSmoke) Smoke(ctx context.Context, inst instance.Instance) error {
	f.calls++
	return nil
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

// TestCutoverDryRunCLI drives the real cutover command wiring with the
// process/world side faked: the plan lists S0..S10, the saga reaches the S10
// gate, deletion never runs, and the rehearsal is rolled back.
func TestCutoverDryRunCLI(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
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

	lifecycle := &cutoverFakeLifecycle{inst: inst}
	oldServer := &cutoverFakeOldServer{running: true}
	configs := &cutoverFakeConfigs{}
	smoke := &cutoverFakeSmoke{}
	bridge := &cutoverFakeBridge{}
	deleter := &cutoverFakeDeleter{}

	var out strings.Builder
	env := cutoverEnv{
		root: dataRoot, cfg: config.Default(), st: st, ports: ports, oldDir: oldRoot, stdout: &out,
		wiring: &cutoverWiring{
			lifecycle: lifecycle,
			oldServer: oldServer,
			bridge:    bridge,
			configs:   configs,
			smoke:     smoke,
			deleter:   deleter,
			baselines: &cutoverFakeBaselines{},
		},
	}
	if err := runCutover(ctx, env, cutoverOptions{dryRun: true, instanceID: "i-new", gatesOK: true}); err != nil {
		t.Fatalf("cutover dry run: %v\noutput:\n%s", err, out.String())
	}

	for _, step := range []string{"S0", "S1", "S2", "S3", "S4", "S5", "S6", "S7", "S8", "S9", "S10"} {
		if !strings.Contains(out.String(), fmt.Sprintf("%-3s", step)) {
			t.Errorf("the printed plan does not list %s:\n%s", step, out.String())
		}
	}
	if len(deleter.roots) != 0 {
		t.Fatalf("dry run deleted %v", deleter.roots)
	}
	if smoke.calls != 1 || configs.applied == 0 || configs.verified == 0 || bridge.switches != 1 {
		t.Fatalf("dry run did not reach S9: smoke=%d applied=%d verified=%d bridge=%d",
			smoke.calls, configs.applied, configs.verified, bridge.switches)
	}
	if !strings.Contains(out.String(), "deletion skipped") {
		t.Fatalf("output does not report the skipped deletion:\n%s", out.String())
	}
	var state string
	if err := db.QueryRow(`SELECT state FROM migration_saga ORDER BY rowid DESC LIMIT 1`).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "rolled_back" {
		t.Fatalf("saga state = %s, want rolled_back after the rehearsal", state)
	}
}

// TestCutoverRefusesStoppedOldServer: a new cutover needs the legacy server
// running; only a resume may continue without it.
func TestCutoverRefusesStoppedOldServer(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ports, err := instance.NewPorts(8)
	if err != nil {
		t.Fatal(err)
	}
	oldServer := &cutoverFakeOldServer{running: false}
	var out strings.Builder
	env := cutoverEnv{
		root: dir, cfg: config.Default(), st: st, ports: ports, oldDir: filepath.Join(dir, "old"), stdout: &out,
		wiring: &cutoverWiring{
			lifecycle: &cutoverFakeLifecycle{},
			oldServer: oldServer,
			bridge:    &cutoverFakeBridge{},
			configs:   &cutoverFakeConfigs{},
			smoke:     &cutoverFakeSmoke{},
			deleter:   &cutoverFakeDeleter{},
			baselines: &cutoverFakeBaselines{},
		},
	}
	err = runCutover(ctx, env, cutoverOptions{dryRun: true, gatesOK: true})
	if err == nil || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("error = %v, want a refusal for the stopped old server", err)
	}
}
