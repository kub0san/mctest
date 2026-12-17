package migration

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"mctest/internal/baseline"
	"mctest/internal/daemon/auth"
	"mctest/internal/instance"
)

// ---------------------------------------------------------------------------
// Collaborators. Everything the saga touches outside SQLite is a seam so the
// state machine is testable without a real server, bridge or old folder.

// GlobalProvisioner provisions the new global on the migration slot (P6.1).
type GlobalProvisioner interface {
	ProvisionGlobal(ctx context.Context) (instance.Instance, error)
}

// LifecycleOps is the instance lifecycle subset the saga drives. The real
// implementation is *instance.Lifecycle.
type LifecycleOps interface {
	Get(ctx context.Context, instanceID string) (instance.Instance, error)
	Start(ctx context.Context, instanceID string) (instance.Operation, error)
	Stop(ctx context.Context, instanceID string) (instance.Operation, error)
}

// BaselineService is the baseline subset the saga uses. The real
// implementation is *baseline.Baselines.
type BaselineService interface {
	CaptureExternalStopped(root string, profile baseline.CaptureProfile) (baseline.BaselineID, error)
	RestoreTo(ctx context.Context, baselineID, instanceID string) error
	Get(ctx context.Context, id string) (baseline.Baseline, error)
	List(ctx context.Context, owner string) ([]baseline.Baseline, error)
	// Discard deletes a baseline. It is IDEMPOTENT-or-NOT_FOUND-tolerant: a
	// resumed rollback may repeat it after a crash and must not wedge.
	Discard(ctx context.Context, id string) error
}

// OldServer controls the legacy, non-mctest server that owns 25566 before the
// cutover. Running and PortFree read actual state, never a remembered flag.
type OldServer interface {
	Running(ctx context.Context) (bool, error)
	PortFree(ctx context.Context) (bool, error)
	Stop(ctx context.Context) error
	Start(ctx context.Context) error
}

// BridgeSwitchResult is the verified chat-bridge switch: InboxPath is the
// inbox that was appended to, and Verified is true only when the append was
// observed. The saga records a result only when Verified.
type BridgeSwitchResult struct {
	InboxPath string `json:"inbox_path"`
	Verified  bool   `json:"verified"`
}

// BridgeSwitcher moves the chat bridge from the legacy copy to the canonical
// one (P6.5). Switch is IDEMPOTENT: the saga may re-drive it after a crash
// between the call and recording its result, and it must never switch twice.
// Rollback reverses a completed or partial Switch and tolerates there being
// nothing left to reverse.
type BridgeSwitcher interface {
	Switch(ctx context.Context) (BridgeSwitchResult, error)
	Rollback(ctx context.Context) error
}

// OldFolderDeleter deletes the legacy server folder (P6.6).
type OldFolderDeleter interface {
	DeleteOld(ctx context.Context, root string) error
}

// CutoverConfig is the slot-0 truth every bridge config must agree with.
type CutoverConfig struct {
	Instance         instance.Instance
	Slot             instance.Slot
	OldCraftwireName string
}

// BridgeConfigs rewrites and verifies the new global's bridge configuration
// (server.properties is edited by the saga itself; DeveloperMCP, Paper WS and
// the Craftwire instance name are here). P6.5 provides the real wiring.
type BridgeConfigs interface {
	Apply(ctx context.Context, c CutoverConfig) error
	Verify(ctx context.Context, c CutoverConfig) error
}

// SmokeTester is the final boot+join smoke on 25566.
type SmokeTester interface {
	Smoke(ctx context.Context, inst instance.Instance) error
}

// FaultHook injects a failure at a named step boundary in tests. It is nil in
// production.
type FaultHook func(step Step, phase string) error

// Actions recorded as durable intent before an external call. A resumed saga
// re-drives from them instead of guessing whether the call happened.
const (
	actionBaselineCapture       = "baseline_capture"
	actionBridgeSwitch          = "bridge_switch"
	actionBridgeRollbackUnknown = "bridge_rollback_unknown"
)

// SagaConfig wires one cutover saga.
type SagaConfig struct {
	DB        *sql.DB
	Ports     *instance.PortManager
	Lifecycle LifecycleOps
	Baselines BaselineService
	Configs   BridgeConfigs
	OldServer OldServer
	Smoke     SmokeTester
	Bridge    BridgeSwitcher
	Deleter   OldFolderDeleter
	// Provisioner is only needed when Run starts without a provisioned
	// instance.
	Provisioner GlobalProvisioner

	OldRoot  string
	DataRoot string
	Profile  baseline.CaptureProfile
	Fault    FaultHook
}

// RunOptions is the operator input of one cutover.
type RunOptions struct {
	// Gates are the §18 step-2 verification results. The cutover refuses to
	// proceed past preflight unless every one is green.
	Gates []GateResult
	// ConfirmDelete is --confirm, consumed up front and re-checked at S10.
	ConfirmDelete bool
	// NewInstance is the global already provisioned on the migration slot.
	NewInstance instance.Instance
}

// Saga is the durable cutover state machine. Its only memory is the row in
// SQLite: every entry point reloads it, so a fresh process resumes exactly.
type Saga struct {
	cfg SagaConfig
}

// NewSaga builds a saga.
func NewSaga(cfg SagaConfig) *Saga { return &Saga{cfg: cfg} }

func sagaID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// Run starts (or continues) the cutover.
func (s *Saga) Run(ctx context.Context, opts RunOptions) error {
	ctx = auth.WithInternalPrincipal(ctx, "migration")
	r, err := s.activeRow(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		r, err = s.createRow(ctx, opts)
	}
	if err != nil {
		return err
	}
	return s.drive(ctx, r)
}

// Resume continues the persisted saga after a daemon restart.
func (s *Saga) Resume(ctx context.Context) error {
	ctx = auth.WithInternalPrincipal(ctx, "migration")
	r, err := s.activeRow(ctx)
	if err != nil {
		return err
	}
	return s.drive(ctx, r)
}

// Decide persists one operator choice for the pending step.
func (s *Saga) Decide(ctx context.Context, d Decision) error {
	ctx = auth.WithInternalPrincipal(ctx, "migration")
	r, err := s.activeRow(ctx)
	if err != nil {
		return err
	}
	if r.PendingStep == "" {
		return errors.New("migration: no decision is pending")
	}
	// The decision is refused BEFORE it is persisted: a rollback choice after
	// the deletion boundary would only loop the operator back to this error.
	if (r.DeleteStartedAt != "" || r.DeleteCommittedAt != "") && !d.ResumeForward {
		return ErrIrreversible
	}
	r.Decisions[r.PendingStep] = d
	b, err := json.Marshal(r.Decisions)
	if err != nil {
		return err
	}
	_, err = s.cfg.DB.ExecContext(ctx, `UPDATE migration_saga SET decisions_json = ?, updated_at = ? WHERE id = ?`,
		string(b), sagaTS(), r.ID)
	return err
}

// Rollback reverses a cutover that has not reached the deletion boundary.
// It reads the latest record even when finished, so a rollback after deletion
// is answered with ErrIrreversible instead of "nothing in progress".
func (s *Saga) Rollback(ctx context.Context) error {
	ctx = auth.WithInternalPrincipal(ctx, "migration")
	r, err := s.latestRow(ctx)
	if err != nil {
		return err
	}
	if r.DeleteStartedAt != "" || r.DeleteCommittedAt != "" {
		return ErrIrreversible
	}
	if err := s.setDirection(ctx, r, dirRollback); err != nil {
		return err
	}
	return s.driveRollback(ctx, r)
}

// ---------------------------------------------------------------------------
// Driving

func (s *Saga) drive(ctx context.Context, r *sagaRow) error {
	for {
		switch r.State {
		case sagaDone, sagaRolledBack, sagaAborted:
			return nil
		}
		if r.Direction == dirRollback {
			return s.driveRollback(ctx, r)
		}
		step := nextForward(r.Step)
		if step == "" {
			return s.markState(ctx, r, sagaDone)
		}
		if r.State == sagaAwaiting && r.PendingStep == step {
			d, ok := r.Decisions[step]
			if !ok {
				return &NeedsDecisionError{Step: step, Cause: errors.New("waiting for an operator decision")}
			}
			if !d.ResumeForward {
				if err := s.setDirection(ctx, r, dirRollback); err != nil {
					return err
				}
				continue
			}
		}
		if err := s.execForward(ctx, r, step); err != nil {
			return err
		}
	}
}

func (s *Saga) fault(step Step, phase string) error {
	if s.cfg.Fault == nil {
		return nil
	}
	return s.cfg.Fault(step, phase)
}

func (s *Saga) execForward(ctx context.Context, r *sagaRow, step Step) error {
	if err := s.record(ctx, s.cfg.DB, r, step, "before", journalDetail(r, "step starting")); err != nil {
		return err
	}
	if err := s.fault(step, "before"); err != nil {
		return s.failForward(ctx, r, step, err)
	}
	if err := s.runForward(ctx, r, step); err != nil {
		return s.failForward(ctx, r, step, err)
	}
	if err := s.fault(step, "after"); err != nil {
		// A crash between the side effect and the journal-after: leave the row
		// as-is; Resume re-runs the idempotent step and inspects real state.
		return err
	}
	return s.completeStep(ctx, r, step)
}

// failForward applies the step's failure branch. Before the commit point the
// migration aborts (old restored, slot freed). After it, nothing is guessed:
// the persisted decision drives rollback or a retry.
func (s *Saga) failForward(ctx context.Context, r *sagaRow, step Step, cause error) error {
	if r.OldStoppedAt == "" {
		return s.abortPreCommit(ctx, r, cause)
	}
	if err := s.setPending(ctx, r, step); err != nil {
		return err
	}
	d, ok := r.Decisions[step]
	switch {
	case ok && !d.ResumeForward:
		if err := s.setDirection(ctx, r, dirRollback); err != nil {
			return err
		}
		return s.driveRollback(ctx, r)
	case ok && d.ResumeForward:
		// One retry of the same idempotent step; a repeated failure asks again.
		if err := s.runForward(ctx, r, step); err != nil {
			return &NeedsDecisionError{Step: step, Cause: err}
		}
		return s.completeStep(ctx, r, step)
	default:
		return &NeedsDecisionError{Step: step, Cause: cause}
	}
}

// abortPreCommit is T18: the old server ends up running and untouched and the
// migration slot is freed.
func (s *Saga) abortPreCommit(ctx context.Context, r *sagaRow, cause error) error {
	if s.cfg.OldServer != nil {
		running, err := s.cfg.OldServer.Running(ctx)
		if err != nil {
			return fmt.Errorf("migration abort: inspect the old server: %w", err)
		}
		if !running {
			if err := s.cfg.OldServer.Start(ctx); err != nil {
				return fmt.Errorf("migration abort: restart the old server: %w", err)
			}
			running, err = s.cfg.OldServer.Running(ctx)
			if err != nil || !running {
				return fmt.Errorf("migration abort: the old server did not come back: %w", cause)
			}
		}
	}
	if err := s.releaseMigrationSlot(ctx); err != nil {
		return fmt.Errorf("migration abort: release the migration slot: %w", err)
	}
	if err := s.markState(ctx, r, sagaAborted); err != nil {
		return err
	}
	return fmt.Errorf("migration aborted before the commit point: %w", cause)
}

// ---------------------------------------------------------------------------
// Forward steps

func (s *Saga) runForward(ctx context.Context, r *sagaRow, step Step) error {
	switch step {
	case StepPreflight:
		return s.preflight(ctx, r)
	case StepStopOld:
		return s.stopOld(ctx, r)
	case StepCaptureOld:
		return s.captureOld(ctx, r)
	case StepRestoreNew:
		return s.restoreNew(ctx, r)
	case StepReassignSlot:
		return s.reassignSlot(ctx, r)
	case StepServerProps:
		return s.serverProperties(ctx, r)
	case StepBridgeConfig:
		return s.bridgeConfigs(ctx, r)
	case StepStartNew:
		return s.startNew(ctx, r)
	case StepFinalSmoke:
		return s.finalSmoke(ctx, r)
	case StepChatBridge:
		return s.chatBridge(ctx, r)
	case StepDeleteOld:
		return s.deleteOld(ctx, r)
	default:
		return fmt.Errorf("migration: unknown step %s", step)
	}
}

func (s *Saga) preflight(ctx context.Context, r *sagaRow) error {
	if !r.GatesOK {
		return errors.New("migration: the §18 verification gates are not green")
	}
	if err := s.ensureNewInstance(ctx, r); err != nil {
		return err
	}
	if fi, err := os.Stat(r.OldRoot); err != nil || !fi.IsDir() {
		return fmt.Errorf("migration: old server root %s is not a directory: %v", r.OldRoot, err)
	}
	held, err := s.migrationSlotHeld(ctx)
	if err != nil {
		return err
	}
	if !held {
		return errors.New("migration: the migration slot is not held")
	}
	if r.OldCraftwireName == "" {
		name := instance.NewCraftwire(r.inst, s.cfg.DataRoot, "").InstanceName()
		if err := s.setOldCraftwireName(ctx, r, name); err != nil {
			return err
		}
	}
	return nil
}

func (s *Saga) ensureNewInstance(ctx context.Context, r *sagaRow) error {
	if r.NewInstanceID != "" {
		inst, err := s.cfg.Lifecycle.Get(ctx, r.NewInstanceID)
		if err != nil {
			return fmt.Errorf("migration: load the new global %s: %w", r.NewInstanceID, err)
		}
		r.inst = inst
		return nil
	}
	if s.cfg.Provisioner == nil {
		return errors.New("migration: no provisioned global instance and no provisioner")
	}
	// shortcut: a crash between provisioning and persisting the id can leave
	// an orphan instance behind; the slot lock keeps it harmless, and P6.1's
	// provisioning is reached again only by an explicit retry.
	inst, err := s.cfg.Provisioner.ProvisionGlobal(ctx)
	if err != nil {
		return err
	}
	if err := s.setNewInstance(ctx, r, inst.ID); err != nil {
		return err
	}
	r.inst = inst
	return nil
}

func (s *Saga) stopOld(ctx context.Context, r *sagaRow) error {
	running, err := s.cfg.OldServer.Running(ctx)
	if err != nil {
		return err
	}
	if running {
		if err := s.cfg.OldServer.Stop(ctx); err != nil {
			return fmt.Errorf("stop the old server: %w", err)
		}
	}
	// Verify the real state, never the stop call's optimism.
	running, err = s.cfg.OldServer.Running(ctx)
	if err != nil {
		return err
	}
	if running {
		return errors.New("the old server is still running after stop")
	}
	free, err := s.cfg.OldServer.PortFree(ctx)
	if err != nil {
		return err
	}
	if !free {
		return errors.New("port 25566 is still held after the old server stopped")
	}
	return s.fault(StepStopOld, "after_stop")
}

func (s *Saga) captureOld(ctx context.Context, r *sagaRow) error {
	if r.BaselineID == "" {
		owner := baselineOwner(r)
		// Intent first: a crash after the capture is recovered by finding the
		// capture again under this saga's owner, never by capturing a second.
		if err := s.recordIntent(ctx, r, StepCaptureOld, actionBaselineCapture); err != nil {
			return err
		}
		found, err := s.findCapturedBaseline(ctx, owner)
		if err != nil {
			return err
		}
		if found != "" {
			if err := s.setBaseline(ctx, r, found); err != nil {
				return err
			}
		} else {
			profile := s.cfg.Profile
			profile.Owner = owner
			id, err := s.cfg.Baselines.CaptureExternalStopped(r.OldRoot, profile)
			if err != nil {
				return err
			}
			if err := s.fault(StepCaptureOld, "captured"); err != nil {
				return err
			}
			if err := s.setBaseline(ctx, r, id); err != nil {
				return err
			}
		}
	}
	bl, err := s.cfg.Baselines.Get(ctx, r.BaselineID)
	if err != nil {
		return err
	}
	if bl.State != baseline.BaselineReady {
		return fmt.Errorf("baseline %s is %s, want %s", r.BaselineID, bl.State, baseline.BaselineReady)
	}
	return s.fault(StepCaptureOld, "after_capture")
}

// baselineOwner scopes one saga's capture so a resumed run can find it.
func baselineOwner(r *sagaRow) string { return "migration:" + r.ID }

// findCapturedBaseline is the resume lookup for a capture whose id was never
// persisted. The owner is unique per saga, so at most one READY baseline can
// match; the newest wins if a retry somehow left more.
func (s *Saga) findCapturedBaseline(ctx context.Context, owner string) (baseline.BaselineID, error) {
	list, err := s.cfg.Baselines.List(ctx, owner)
	if err != nil {
		return "", err
	}
	var newest baseline.Baseline
	for _, b := range list {
		if b.State != baseline.BaselineReady {
			continue
		}
		if newest.ID == "" || b.CreatedAt.After(newest.CreatedAt) {
			newest = b
		}
	}
	return newest.ID, nil
}

func (s *Saga) restoreNew(ctx context.Context, r *sagaRow) error {
	if r.BaselineID == "" {
		return errors.New("migration: no baseline recorded to restore")
	}
	return s.cfg.Baselines.RestoreTo(ctx, r.BaselineID, r.NewInstanceID)
}

// reassignSlot is S4: one DB transaction moves the new global onto slot 0,
// frees the migration slot and keeps instances.slot consistent. A resumed run
// reconciles every dependent config before it may continue.
func (s *Saga) reassignSlot(ctx context.Context, r *sagaRow) error {
	slot, err := s.reassignTx(ctx, r)
	if err != nil {
		return err
	}
	r.inst.Slot = slot
	if err := s.fault(StepReassignSlot, "after_reassign"); err != nil {
		return err
	}
	return s.reconcileSlot0(ctx, r)
}

func (s *Saga) reassignTx(ctx context.Context, r *sagaRow) (instance.Slot, error) {
	tx, err := s.cfg.DB.BeginTx(ctx, nil)
	if err != nil {
		return instance.Slot{}, err
	}
	defer tx.Rollback()

	var newSlot sql.NullInt64
	newErr := tx.QueryRowContext(ctx, `SELECT slot FROM ports WHERE instance_id = ?`, r.NewInstanceID).Scan(&newSlot)
	if newErr != nil && !errors.Is(newErr, sql.ErrNoRows) {
		return instance.Slot{}, newErr
	}
	var lockRows int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM ports WHERE instance_id = ?`, MigrationLockID).Scan(&lockRows); err != nil {
		return instance.Slot{}, err
	}
	// Already done: the instance itself holds slot 0 and the migration lock is
	// released. No row under 'global' is required - the instance keeps its id.
	already := newErr == nil && newSlot.Int64 == 0 && lockRows == 0
	var global instance.Slot
	if !already {
		if newErr == nil {
			global, err = s.cfg.Ports.ReassignGlobalTx(ctx, tx, r.NewInstanceID)
			if err != nil {
				return instance.Slot{}, err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `DELETE FROM ports WHERE instance_id IN (?, 'global')`, r.NewInstanceID); err != nil {
				return instance.Slot{}, err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO ports(instance_id, slot, game, devmcp, paperws)
				VALUES (?, 0, 25566, 25374, 25575)`, r.NewInstanceID); err != nil {
				return instance.Slot{}, err
			}
			global = instance.Slot{Index: 0, InstanceID: r.NewInstanceID, Game: 25566, DevMCP: 25374, PaperWS: 25575}
		}
		// Exactly-once release: ReleaseTx only deletes the migration-lock row,
		// so a resume can never free a slot another create now holds.
		if err := s.cfg.Ports.ReleaseTx(ctx, tx, MigrationLockID); err != nil {
			return instance.Slot{}, err
		}
	} else {
		global = instance.Slot{Index: int(newSlot.Int64), InstanceID: r.NewInstanceID, Game: 25566, DevMCP: 25374, PaperWS: 25575}
	}
	// ReassignGlobalTx never updates instances.slot: do it here so the row
	// agrees with the ports table after the cutover.
	if _, err := tx.ExecContext(ctx, `UPDATE instances SET slot = ?, updated_at = ? WHERE id = ?`,
		global.Index, sagaTS(), r.NewInstanceID); err != nil {
		return instance.Slot{}, err
	}
	if err := tx.Commit(); err != nil {
		return instance.Slot{}, err
	}
	return global, nil
}

func (s *Saga) reconcileSlot0(ctx context.Context, r *sagaRow) error {
	if err := s.writeServerPort(ctx, r); err != nil {
		return err
	}
	c := CutoverConfig{Instance: r.inst, Slot: r.inst.Slot, OldCraftwireName: r.OldCraftwireName}
	if err := s.cfg.Configs.Apply(ctx, c); err != nil {
		return err
	}
	if err := s.cfg.Configs.Verify(ctx, c); err != nil {
		return err
	}
	return s.verifyServerPort(ctx, r)
}

func (s *Saga) serverProperties(ctx context.Context, r *sagaRow) error {
	if err := s.writeServerPort(ctx, r); err != nil {
		return err
	}
	return s.verifyServerPort(ctx, r)
}

func (s *Saga) bridgeConfigs(ctx context.Context, r *sagaRow) error {
	c := CutoverConfig{Instance: r.inst, Slot: r.inst.Slot, OldCraftwireName: r.OldCraftwireName}
	if err := s.cfg.Configs.Apply(ctx, c); err != nil {
		return err
	}
	return s.cfg.Configs.Verify(ctx, c)
}

func (s *Saga) startNew(ctx context.Context, r *sagaRow) error {
	inst, err := s.cfg.Lifecycle.Get(ctx, r.NewInstanceID)
	if err != nil {
		return err
	}
	if inst.State != instance.READY {
		op, err := s.cfg.Lifecycle.Start(ctx, r.NewInstanceID)
		if err != nil {
			return err
		}
		if op.State != instance.OpSucceeded {
			if op.Error != nil {
				return fmt.Errorf("%s: %s", op.Error.Code, op.Error.Message)
			}
			return fmt.Errorf("start operation ended %s", op.State)
		}
	}
	inst, err = s.cfg.Lifecycle.Get(ctx, r.NewInstanceID)
	if err != nil {
		return err
	}
	if inst.State != instance.READY {
		return fmt.Errorf("the new global is %s, want %s", inst.State, instance.READY)
	}
	return s.fault(StepStartNew, "after_start")
}

func (s *Saga) finalSmoke(ctx context.Context, r *sagaRow) error {
	if err := s.cfg.Smoke.Smoke(ctx, r.inst); err != nil {
		return err
	}
	return s.fault(StepFinalSmoke, "after_smoke")
}

func (s *Saga) chatBridge(ctx context.Context, r *sagaRow) error {
	if r.BridgeResultJSON != "" {
		var res BridgeSwitchResult
		if json.Unmarshal([]byte(r.BridgeResultJSON), &res) == nil && res.Verified {
			return nil
		}
	}
	// Intent before the call: if the daemon dies before the result is stored,
	// the resume re-drives the idempotent Switch instead of losing the fact.
	if err := s.recordIntent(ctx, r, StepChatBridge, actionBridgeSwitch); err != nil {
		return err
	}
	res, err := s.cfg.Bridge.Switch(ctx)
	if err != nil {
		return err
	}
	if !res.Verified {
		return errors.New("migration: the chat bridge switch is not verified (no inbox append)")
	}
	if err := s.fault(StepChatBridge, "after_switch_call"); err != nil {
		return err
	}
	b, err := json.Marshal(res)
	if err != nil {
		return err
	}
	if err := s.setBridgeResult(ctx, r, string(b)); err != nil {
		return err
	}
	return s.fault(StepChatBridge, "after_switch")
}

func (s *Saga) deleteOld(ctx context.Context, r *sagaRow) error {
	if !r.ConfirmDelete {
		return ErrConfirmRequired
	}
	if s.cfg.Deleter == nil {
		return errors.New("migration: no old-folder deleter is configured")
	}
	// Mark the attempt durably before touching the folder: once deletion may
	// have begun there is nothing to roll back to.
	if err := s.setDeleteStarted(ctx, r); err != nil {
		return err
	}
	if err := s.cfg.Deleter.DeleteOld(ctx, r.OldRoot); err != nil {
		return err
	}
	// The irreversible boundary is durable before anything can be reversed.
	return s.setDeleteCommitted(ctx, r)
}

// ---------------------------------------------------------------------------
// Rollback

type rollbackAction struct {
	step Step
	run  func(context.Context, *sagaRow) error
}

func (s *Saga) driveRollback(ctx context.Context, r *sagaRow) error {
	if r.DeleteStartedAt != "" || r.DeleteCommittedAt != "" {
		return ErrIrreversible
	}
	for _, a := range []rollbackAction{
		{rollbackBridge, s.reverseBridge},
		{rollbackNew, s.reverseNewStart},
		{rollbackSlot, s.reverseSlot},
		{rollbackBaseline, s.reverseBaseline},
		{rollbackOld, s.reverseOld},
	} {
		if err := s.record(ctx, s.cfg.DB, r, a.step, "before", journalDetail(r, "reverse action starting")); err != nil {
			return err
		}
		if err := a.run(ctx, r); err != nil {
			return fmt.Errorf("migration rollback %s: %w", a.step, err)
		}
		if err := s.completeRollback(ctx, r, a.step); err != nil {
			return err
		}
	}
	// The migration is abandoned: the reservation is freed exactly once.
	if err := s.releaseMigrationSlot(ctx); err != nil {
		return err
	}
	return s.markState(ctx, r, sagaRolledBack)
}

func (s *Saga) reverseBridge(ctx context.Context, r *sagaRow) error {
	attempted := r.BridgeResultJSON != ""
	if !attempted {
		var err error
		attempted, err = s.intentRecorded(ctx, r, StepChatBridge, actionBridgeSwitch)
		if err != nil {
			return err
		}
	}
	if !attempted {
		// Never a silent skip: no switch was attempted by this saga, and the
		// record says so explicitly for an operator to check.
		return s.recordIntent(ctx, r, rollbackBridge, actionBridgeRollbackUnknown)
	}
	// The intent covers an errored or unverified Switch too: Rollback is
	// idempotent and tolerant of a bridge that never fully switched.
	if err := s.cfg.Bridge.Rollback(ctx); err != nil {
		return err
	}
	if r.BridgeResultJSON != "" {
		return s.clearBridgeResult(ctx, r)
	}
	return nil
}

func (s *Saga) reverseNewStart(ctx context.Context, r *sagaRow) error {
	inst, err := s.cfg.Lifecycle.Get(ctx, r.NewInstanceID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	switch inst.State {
	case instance.READY, instance.STARTING, instance.STOPPING:
		op, err := s.cfg.Lifecycle.Stop(ctx, r.NewInstanceID)
		if err != nil {
			return err
		}
		if op.State != instance.OpSucceeded {
			if op.Error != nil {
				return fmt.Errorf("%s: %s", op.Error.Code, op.Error.Message)
			}
			return fmt.Errorf("stop operation ended %s", op.State)
		}
	}
	inst, err = s.cfg.Lifecycle.Get(ctx, r.NewInstanceID)
	if err != nil {
		return err
	}
	if inst.State == instance.READY || inst.State == instance.STARTING {
		return fmt.Errorf("the new global is still %s after stop", inst.State)
	}
	return nil
}

// reverseSlot reverses S4: the old server keeps slot 0 and the new global gets
// an ephemeral slot from the normal pool allocator (never a hardcoded number).
func (s *Saga) reverseSlot(ctx context.Context, r *sagaRow) error {
	tx, err := s.cfg.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var recorded sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT slot FROM instances WHERE id = ?`, r.NewInstanceID).Scan(&recorded); err != nil {
		return err
	}
	var portsRows int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM ports WHERE instance_id = ?`, r.NewInstanceID).Scan(&portsRows); err != nil {
		return err
	}
	if (!recorded.Valid || recorded.Int64 != 0) && portsRows > 0 {
		return tx.Commit() // already reversed
	}

	// The new instance holds slot 0 under its own id; free it before the old
	// server's 'global' row can take slot 0 again.
	if _, err := tx.ExecContext(ctx, `DELETE FROM ports WHERE instance_id = ?`, r.NewInstanceID); err != nil {
		return err
	}

	// The old server owns slot 0 again.
	var globalRows int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM ports WHERE instance_id = 'global' AND slot = 0`).Scan(&globalRows); err != nil {
		return err
	}
	if globalRows == 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM ports WHERE instance_id = 'global'`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO ports(instance_id, slot, game, devmcp, paperws)
			VALUES ('global', 0, 25566, 25374, 25575)`); err != nil {
			return err
		}
	}
	eph, err := s.cfg.Ports.AllocateTx(ctx, tx, r.NewInstanceID)
	if err != nil {
		return err
	}
	if eph.Index == 0 {
		return errors.New("the pool allocator returned slot 0 for an ephemeral instance")
	}
	if _, err := tx.ExecContext(ctx, `UPDATE instances SET slot = ?, updated_at = ? WHERE id = ?`,
		eph.Index, sagaTS(), r.NewInstanceID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	r.inst.Slot = eph
	return nil
}

func (s *Saga) reverseBaseline(ctx context.Context, r *sagaRow) error {
	id := r.BaselineID
	if id == "" {
		// A capture whose id was never persisted: find it by the saga-scoped
		// owner recorded as intent, or there is nothing to discard.
		intent, err := s.intentRecorded(ctx, r, StepCaptureOld, actionBaselineCapture)
		if err != nil {
			return err
		}
		if !intent {
			return nil
		}
		found, err := s.findCapturedBaseline(ctx, baselineOwner(r))
		if err != nil {
			return err
		}
		if found == "" {
			return nil
		}
		id = found
	}
	if _, err := s.cfg.Baselines.Get(ctx, id); err != nil {
		if !notFoundErr(err) {
			return err
		}
		// Already discarded (a crash before the id was cleared): finish.
		if r.BaselineID != "" {
			return s.clearBaseline(ctx, r)
		}
		return nil
	}
	if err := s.cfg.Baselines.Discard(ctx, id); err != nil && !notFoundErr(err) {
		return err
	}
	if err := s.fault(rollbackBaseline, "after_discard"); err != nil {
		return err
	}
	if r.BaselineID != "" {
		return s.clearBaseline(ctx, r)
	}
	return nil
}

func (s *Saga) reverseOld(ctx context.Context, r *sagaRow) error {
	running, err := s.cfg.OldServer.Running(ctx)
	if err != nil {
		return err
	}
	if running {
		return nil
	}
	if err := s.cfg.OldServer.Start(ctx); err != nil {
		return err
	}
	running, err = s.cfg.OldServer.Running(ctx)
	if err != nil {
		return err
	}
	if !running {
		return errors.New("the old server did not restart")
	}
	return nil
}

// ---------------------------------------------------------------------------
// Shared state helpers

func (s *Saga) migrationSlotHeld(ctx context.Context) (bool, error) {
	var n int
	if err := s.cfg.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM ports WHERE instance_id = ?`, MigrationLockID).Scan(&n); err != nil {
		return false, err
	}
	return n == 1, nil
}

// releaseMigrationSlot frees the migration reservation exactly once.
func (s *Saga) releaseMigrationSlot(ctx context.Context) error {
	tx, err := s.cfg.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.cfg.Ports.ReleaseTx(ctx, tx, MigrationLockID); err != nil {
		return err
	}
	return tx.Commit()
}

func serverPropertiesPath(inst instance.Instance, dataRoot string) string {
	return filepath.Join(inst.WorkingDir(dataRoot), "server.properties")
}

func (s *Saga) writeServerPort(ctx context.Context, r *sagaRow) error {
	path := serverPropertiesPath(r.inst, s.cfg.DataRoot)
	return setServerProperty(path, "server-port", strconv.Itoa(r.inst.Slot.Game))
}

func (s *Saga) verifyServerPort(ctx context.Context, r *sagaRow) error {
	path := serverPropertiesPath(r.inst, s.cfg.DataRoot)
	got, err := readServerPort(path)
	if err != nil {
		return err
	}
	if got != r.inst.Slot.Game {
		return fmt.Errorf("server.properties server-port = %d, want %d", got, r.inst.Slot.Game)
	}
	return nil
}

// setServerProperty sets key=value in a properties file, preserving every
// other line and the file's line endings. A missing file is an error: the
// instance was provisioned.
func setServerProperty(path, key, value string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	lines := strings.Split(string(b), "\n")
	found := false
	for i, line := range lines {
		cr := ""
		if strings.HasSuffix(line, "\r") {
			cr = "\r"
			line = strings.TrimSuffix(line, "\r")
		}
		if strings.HasPrefix(strings.TrimSpace(line), key+"=") {
			lines[i] = key + "=" + value + cr
			found = true
		}
	}
	if !found {
		if len(lines) > 0 && lines[len(lines)-1] == "" {
			lines[len(lines)-1] = key + "=" + value
			lines = append(lines, "")
		} else {
			lines = append(lines, key+"="+value, "")
		}
	}
	return os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o644)
}

func readServerPort(path string) (int, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == "server-port" {
			return strconv.Atoi(strings.TrimSpace(v))
		}
	}
	return 0, fmt.Errorf("server.properties has no server-port in %s", path)
}
