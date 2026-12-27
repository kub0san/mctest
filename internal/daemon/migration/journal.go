package migration

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"mctest/internal/daemon/auth"
	"mctest/internal/instance"
)

// Step is one durable cutover step (§18 step 3). The R-prefixed markers are
// the reverse of a completed forward step; they share the journal so an
// interrupted rollback resumes exactly like an interrupted forward run.
type Step string

const (
	StepPreflight    Step = "S0"
	StepStopOld      Step = "S1"
	StepCaptureOld   Step = "S2"
	StepRestoreNew   Step = "S3"
	StepReassignSlot Step = "S4"
	StepServerProps  Step = "S5"
	StepBridgeConfig Step = "S6"
	StepStartNew     Step = "S7"
	StepFinalSmoke   Step = "S8"
	StepChatBridge   Step = "S9"
	StepDeleteOld    Step = "S10"

	rollbackBridge   Step = "R9"
	rollbackNew      Step = "R7"
	rollbackSlot     Step = "R4"
	rollbackBaseline Step = "R2"
	rollbackOld      Step = "R1"
)

var forwardSteps = []Step{
	StepPreflight, StepStopOld, StepCaptureOld, StepRestoreNew, StepReassignSlot,
	StepServerProps, StepBridgeConfig, StepStartNew, StepFinalSmoke, StepChatBridge,
	StepDeleteOld,
}

func stepIndex(step Step) int {
	for i, s := range forwardSteps {
		if s == step {
			return i
		}
	}
	return -1
}

// nextForward returns the step after the last completed one ("" when done).
func nextForward(after Step) Step {
	if after == "" {
		return StepPreflight
	}
	i := stepIndex(after)
	if i < 0 || i+1 >= len(forwardSteps) {
		return ""
	}
	return forwardSteps[i+1]
}

// ForwardSteps returns the forward cutover steps in order. It is the printed
// plan of `migrate cutover --dry-run`, so the CLI never keeps a second copy.
func ForwardSteps() []Step { return append([]Step(nil), forwardSteps...) }

// Saga states persisted in migration_saga.state.
const (
	sagaRunning    = "running"
	sagaAwaiting   = "awaiting_decision"
	sagaDone       = "done"
	sagaRolledBack = "rolled_back"
	sagaAborted    = "aborted"
)

const (
	dirForward  = "forward"
	dirRollback = "rollback"
)

// Decision is one persisted operator choice at a failed post-commit step.
// Rollback refuses a decision to go back once the deletion boundary passed.
type Decision struct {
	ResumeForward bool   `json:"resume_forward"`
	Reason        string `json:"reason"`
}

// sagaRow is the durable saga record plus the in-memory instance it drives.
// The instance is never trusted from memory alone: every resume reloads it.
type sagaRow struct {
	ID                string
	State             string
	Step              Step
	PendingStep       Step
	Direction         string
	GatesOK           bool
	ConfirmDelete     bool
	OldRoot           string
	NewInstanceID     string
	OldCraftwireName  string
	BaselineID        string
	BridgeResultJSON  string
	Decisions         map[Step]Decision
	OldStoppedAt      string
	DeleteStartedAt   string
	DeleteCommittedAt string
	// Provisioned is true when NewInstanceID was provisioned by this saga
	// (not supplied by the operator via --instance), so an abort may clean it
	// up together with its slot and disk (#35).
	Provisioned bool

	inst instance.Instance
}

// execer is satisfied by *sql.DB and *sql.Tx.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func sagaTS() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000Z") }

func (s *Saga) loadRow(ctx context.Context, id string) (*sagaRow, error) {
	var r sagaRow
	var decisions string
	var gates, confirm int
	var provisions int
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT id, state, step, pending_step, direction, gates_ok,
			confirm_delete, old_root, new_instance_id, old_craftwire_name, baseline_id,
			bridge_result_json, decisions_json, COALESCE(old_stopped_at,''),
			COALESCE(delete_started_at,''), COALESCE(delete_committed_at,''), provisioned
		FROM migration_saga WHERE id = ?`, id).
		Scan(&r.ID, &r.State, &r.Step, &r.PendingStep, &r.Direction, &gates, &confirm,
			&r.OldRoot, &r.NewInstanceID, &r.OldCraftwireName, &r.BaselineID,
			&r.BridgeResultJSON, &decisions, &r.OldStoppedAt, &r.DeleteStartedAt, &r.DeleteCommittedAt, &provisions)
	if err != nil {
		return nil, err
	}
	r.GatesOK = gates != 0
	r.ConfirmDelete = confirm != 0
	r.Provisioned = provisions != 0
	r.Decisions = map[Step]Decision{}
	if decisions != "" && decisions != "{}" {
		if err := json.Unmarshal([]byte(decisions), &r.Decisions); err != nil {
			return nil, fmt.Errorf("migration: decisions: %w", err)
		}
	}
	if r.NewInstanceID != "" && s.cfg.Lifecycle != nil {
		if inst, err := s.cfg.Lifecycle.Get(ctx, r.NewInstanceID); err == nil {
			r.inst = inst
		}
	}
	return &r, nil
}

// activeRow is the running/awaiting saga, newest first.
func (s *Saga) activeRow(ctx context.Context) (*sagaRow, error) {
	var id string
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT id FROM migration_saga
		WHERE state IN ('running','awaiting_decision') ORDER BY created_at DESC, rowid DESC LIMIT 1`).Scan(&id)
	if err != nil {
		return nil, err
	}
	return s.loadRow(ctx, id)
}

// HasActive reports whether a running or awaiting saga exists, so the CLI can
// tell a resume from a new cutover (a new one refuses a stopped old server).
func (s *Saga) HasActive(ctx context.Context) (bool, error) {
	var n int
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM migration_saga
		WHERE state IN ('running','awaiting_decision')`).Scan(&n)
	return n > 0, err
}

// PendingDecision reports the step waiting for an operator decision, if any.
func (s *Saga) PendingDecision(ctx context.Context) (Step, bool, error) {
	r, err := s.activeRow(ctx)
	if err != nil {
		return "", false, err
	}
	if r.State != sagaAwaiting || r.PendingStep == "" {
		return "", false, nil
	}
	return r.PendingStep, true, nil
}

// LatestStatus describes the newest saga (any state) for operator messages.
// An empty state means there is no saga at all.
func (s *Saga) LatestStatus(ctx context.Context) (state string, pending Step, err error) {
	r, err := s.latestRow(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	return r.State, r.PendingStep, nil
}

// SetConfirmDelete records or clears --confirm on the active saga (A3:
// consumed up front, re-checked at S10). The flag only ever comes from the
// operator's CLI; a dry run clears it so S10 can never run for real.
func (s *Saga) SetConfirmDelete(ctx context.Context, confirm bool) error {
	r, err := s.activeRow(ctx)
	if err != nil {
		return err
	}
	_, err = s.cfg.DB.ExecContext(ctx, `UPDATE migration_saga SET confirm_delete = ?, updated_at = ? WHERE id = ?`,
		boolInt(confirm), sagaTS(), r.ID)
	return err
}

// latestRow is the newest saga in any state (the rollback guard needs a
// finished record too).
func (s *Saga) latestRow(ctx context.Context) (*sagaRow, error) {
	var id string
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT id FROM migration_saga
		ORDER BY created_at DESC, rowid DESC LIMIT 1`).Scan(&id)
	if err != nil {
		return nil, err
	}
	return s.loadRow(ctx, id)
}

func (s *Saga) createRow(ctx context.Context, opts RunOptions) (*sagaRow, error) {
	id, err := sagaID()
	if err != nil {
		return nil, err
	}
	r := &sagaRow{
		ID:            id,
		State:         sagaRunning,
		Direction:     dirForward,
		GatesOK:       opts.Gates != nil && AllGreen(opts.Gates),
		ConfirmDelete: opts.ConfirmDelete,
		OldRoot:       s.cfg.OldRoot,
		NewInstanceID: opts.NewInstance.ID,
		Decisions:     map[Step]Decision{},
		inst:          opts.NewInstance,
	}
	// INSERT is a single atomic statement: the partial unique index on the
	// active states makes a concurrent second driver fail here instead of
	// creating a parallel saga (#44).
	_, err = s.cfg.DB.ExecContext(ctx, `INSERT INTO migration_saga(id, state, direction, gates_ok,
			confirm_delete, old_root, new_instance_id, decisions_json)
		VALUES (?,?,?,?,?,?,?, '{}')`,
		r.ID, r.State, r.Direction, boolInt(r.GatesOK), boolInt(r.ConfirmDelete), r.OldRoot, r.NewInstanceID)
	if err != nil {
		if isSingleActiveViolation(err) {
			return nil, fmt.Errorf("migration: another cutover driver already has an active saga: %w", err)
		}
		return nil, err
	}
	return r, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// record journals one side effect boundary and is the only writer of
// migration_journal entries.
func (s *Saga) record(ctx context.Context, q execer, r *sagaRow, step Step, phase, detail string) error {
	_, err := q.ExecContext(ctx, `INSERT INTO migration_journal(saga_id, step, phase, detail) VALUES (?,?,?,?)`,
		r.ID, string(step), phase, detail)
	return err
}

// intentDetail is the durable marker of a planned external action.
func intentDetail(action string) string { return `{"action":"` + action + `"}` }

// abortIntent is the marker written before a pre-commit failure is turned into
// an abort. A failure to stop, capture or provision is not a crash mid-step:
// the saga has chosen its outcome, and a resume must finish the abort
// (restore the old server, destroy the provisioned instance, free the slot)
// instead of re-driving the failed forward step and continuing to cutover
// over a half-cleaned state (#35).
const abortIntent = `{"action":"abort"}`

// recordAbortIntent persists the abort outcome. The step is the one that
// failed (r.Step, the last completed step) or, when the failure happened
// inside that step, the step being executed.
func (s *Saga) recordAbortIntent(ctx context.Context, r *sagaRow) error {
	step := r.Step
	if step == "" {
		step = StepPreflight
	}
	return s.record(ctx, s.cfg.DB, r, step, "before", abortIntent)
}

// abortIntentRecorded reports whether the saga already chose to abort.
func (s *Saga) abortIntentRecorded(ctx context.Context, r *sagaRow) (bool, error) {
	var n int
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM migration_journal
		WHERE saga_id = ? AND phase = 'before' AND detail = ?`, r.ID, abortIntent).Scan(&n)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// recordIntent persists that an external action is about to be attempted, so a
// crash can never leave "maybe it happened" untracked.
func (s *Saga) recordIntent(ctx context.Context, r *sagaRow, step Step, action string) error {
	return s.record(ctx, s.cfg.DB, r, step, "before", intentDetail(action))
}

// intentRecorded reports whether the action was ever planned for this saga.
func (s *Saga) intentRecorded(ctx context.Context, r *sagaRow, step Step, action string) (bool, error) {
	var n int
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM migration_journal
		WHERE saga_id = ? AND step = ? AND phase = 'before' AND detail = ?`,
		r.ID, string(step), intentDetail(action)).Scan(&n)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// notFoundErr reports an absent record (a coded NOT_FOUND or sql.ErrNoRows).
func notFoundErr(err error) bool {
	return auth.CodeOf(err) == "NOT_FOUND" || errors.Is(err, sql.ErrNoRows)
}

// journalDetail renders the state a reader needs to interpret an entry.
func journalDetail(r *sagaRow, note string) string {
	d := map[string]any{"note": note}
	if r.OldStoppedAt != "" {
		d["old_stopped_at"] = r.OldStoppedAt
	}
	if r.DeleteCommittedAt != "" {
		d["delete_committed_at"] = r.DeleteCommittedAt
	}
	if r.BaselineID != "" {
		d["baseline_id"] = r.BaselineID
	}
	if r.inst.Slot.InstanceID != "" {
		d["slot"] = r.inst.Slot.Index
	}
	if r.BridgeResultJSON != "" {
		d["bridge_result"] = json.RawMessage(r.BridgeResultJSON)
	}
	b, err := json.Marshal(d)
	if err != nil {
		return note
	}
	return string(b)
}

// completeStep durably closes a forward step: the after entry and the step
// cursor commit together. S1's completion is the commit point (old_stopped_at).
func (s *Saga) completeStep(ctx context.Context, r *sagaRow, step Step) error {
	tx, err := s.cfg.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.record(ctx, tx, r, step, "after", journalDetail(r, "step verified")); err != nil {
		return err
	}
	now := sagaTS()
	if step == StepStopOld {
		if _, err := tx.ExecContext(ctx, `UPDATE migration_saga SET step = ?, pending_step = '',
				state = ?, old_stopped_at = COALESCE(old_stopped_at, ?), updated_at = ? WHERE id = ?`,
			string(step), sagaRunning, now, now, r.ID); err != nil {
			return err
		}
		r.OldStoppedAt = now
	} else {
		if _, err := tx.ExecContext(ctx, `UPDATE migration_saga SET step = ?, pending_step = '',
				state = ?, updated_at = ? WHERE id = ?`,
			string(step), sagaRunning, now, r.ID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	r.Step = step
	r.PendingStep = ""
	r.State = sagaRunning
	return nil
}

// completeRollback journals the after entry of one reverse action.
func (s *Saga) completeRollback(ctx context.Context, r *sagaRow, step Step) error {
	return s.record(ctx, s.cfg.DB, r, step, "after", journalDetail(r, "reverse action verified"))
}

func (s *Saga) markState(ctx context.Context, r *sagaRow, state string) error {
	if _, err := s.cfg.DB.ExecContext(ctx, `UPDATE migration_saga SET state = ?, updated_at = ? WHERE id = ?`,
		state, sagaTS(), r.ID); err != nil {
		return err
	}
	r.State = state
	return nil
}

func (s *Saga) setPending(ctx context.Context, r *sagaRow, step Step) error {
	if _, err := s.cfg.DB.ExecContext(ctx, `UPDATE migration_saga SET pending_step = ?, state = ?,
			updated_at = ? WHERE id = ?`, string(step), sagaAwaiting, sagaTS(), r.ID); err != nil {
		return err
	}
	r.PendingStep = step
	r.State = sagaAwaiting
	return nil
}

func (s *Saga) setDirection(ctx context.Context, r *sagaRow, dir string) error {
	if _, err := s.cfg.DB.ExecContext(ctx, `UPDATE migration_saga SET direction = ?, updated_at = ? WHERE id = ?`,
		dir, sagaTS(), r.ID); err != nil {
		return err
	}
	r.Direction = dir
	return nil
}

func (s *Saga) setBaseline(ctx context.Context, r *sagaRow, id string) error {
	if _, err := s.cfg.DB.ExecContext(ctx, `UPDATE migration_saga SET baseline_id = ?, updated_at = ? WHERE id = ?`,
		id, sagaTS(), r.ID); err != nil {
		return err
	}
	r.BaselineID = id
	return nil
}

func (s *Saga) clearBaseline(ctx context.Context, r *sagaRow) error {
	return s.setBaseline(ctx, r, "")
}

func (s *Saga) setBridgeResult(ctx context.Context, r *sagaRow, result string) error {
	if _, err := s.cfg.DB.ExecContext(ctx, `UPDATE migration_saga SET bridge_result_json = ?, updated_at = ? WHERE id = ?`,
		result, sagaTS(), r.ID); err != nil {
		return err
	}
	r.BridgeResultJSON = result
	return nil
}

func (s *Saga) clearBridgeResult(ctx context.Context, r *sagaRow) error {
	return s.setBridgeResult(ctx, r, "")
}

func (s *Saga) setDeleteStarted(ctx context.Context, r *sagaRow) error {
	now := sagaTS()
	if _, err := s.cfg.DB.ExecContext(ctx, `UPDATE migration_saga SET delete_started_at = ?, updated_at = ? WHERE id = ?`,
		now, now, r.ID); err != nil {
		return err
	}
	r.DeleteStartedAt = now
	return nil
}

func (s *Saga) setDeleteCommitted(ctx context.Context, r *sagaRow) error {
	now := sagaTS()
	if _, err := s.cfg.DB.ExecContext(ctx, `UPDATE migration_saga SET delete_committed_at = ?, updated_at = ? WHERE id = ?`,
		now, now, r.ID); err != nil {
		return err
	}
	r.DeleteCommittedAt = now
	return nil
}

func (s *Saga) setOldCraftwireName(ctx context.Context, r *sagaRow, name string) error {
	if _, err := s.cfg.DB.ExecContext(ctx, `UPDATE migration_saga SET old_craftwire_name = ?, updated_at = ? WHERE id = ?`,
		name, sagaTS(), r.ID); err != nil {
		return err
	}
	r.OldCraftwireName = name
	return nil
}

func (s *Saga) setNewInstance(ctx context.Context, r *sagaRow, id string) error {
	_, err := s.cfg.DB.ExecContext(ctx, `UPDATE migration_saga SET new_instance_id = ?, updated_at = ? WHERE id = ?`,
		id, sagaTS(), r.ID)
	if err != nil {
		return err
	}
	r.NewInstanceID = id
	return nil
}

// setProvisioned records that the saga provisioned the new global itself, so
// an abort may clean up the instance, its slot and disk (#35). The instance
// id and the ownership flag are written in one statement so a crash can never
// observe an id without knowing the saga owns it.
func (s *Saga) setProvisioned(ctx context.Context, r *sagaRow, id string) error {
	_, err := s.cfg.DB.ExecContext(ctx, `UPDATE migration_saga SET new_instance_id = ?, provisioned = 1, updated_at = ? WHERE id = ?`,
		id, sagaTS(), r.ID)
	if err != nil {
		return err
	}
	r.NewInstanceID = id
	r.Provisioned = true
	return nil
}

// clearNewInstance forgets an instance that was cleaned up by an abort.
func (s *Saga) clearNewInstance(ctx context.Context, r *sagaRow) error {
	_, err := s.cfg.DB.ExecContext(ctx, `UPDATE migration_saga SET new_instance_id = '', provisioned = 0, updated_at = ? WHERE id = ?`,
		sagaTS(), r.ID)
	if err != nil {
		return err
	}
	r.NewInstanceID = ""
	r.Provisioned = false
	r.inst = instance.Instance{}
	return nil
}

// destroyInstance is the saga-local name for destroying a provisioned
// instance that never reached cutover.
func (s *Saga) destroyInstance(ctx context.Context, id string) error {
	return s.destroyMigrationInstance(ctx, id)
}

// deleteStarted is the durable marker written just before the old folder is
// deleted; a partial delete is irreversible even before the boundary marker.

// ErrIrreversible is returned by any rollback or rollback decision after the
// old folder deletion started: there is nothing left to roll back to (A3).
var ErrIrreversible = errors.New("migration: the irreversible deletion boundary has passed; rollback is refused")

// ErrConfirmRequired is the S10 gate outcome when --confirm was not given.
// The saga does not park indefinitely: the operator decides forward (with
// confirmation) or an explicit persisted rollback.
var ErrConfirmRequired = errors.New("migration: deletion requires --confirm (or decide to roll back)")

// NeedsDecisionError reports a failed post-commit step with no persisted
// decision yet. Resume re-runs the step only after Decide.
type NeedsDecisionError struct {
	Step  Step
	Cause error
}

func (e *NeedsDecisionError) Error() string {
	return fmt.Sprintf("migration: step %s failed after the commit point: %v (call Decide, then Resume)", e.Step, e.Cause)
}

func (e *NeedsDecisionError) Unwrap() error { return e.Cause }
