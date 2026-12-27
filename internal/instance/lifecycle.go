// Package instance owns managed Minecraft server instances: ports, process
// supervision, lifecycle and configuration generation.
package instance

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"time"

	"mctest/internal/daemon/auth"
)

const (
	// NonHeapPerInstanceMB is the fixed per-instance non-heap allowance (§10.4).
	NonHeapPerInstanceMB = 512
	// DaemonReserveMB is RAM kept for the daemon itself (§10.4).
	DaemonReserveMB = 256
	// DiskEstimatePerInstanceBytes is the conservative per-instance disk
	// estimate used by the create quota until provisioning reports real sizes.
	DiskEstimatePerInstanceBytes int64 = 1 << 30

	tsLayout = "2006-01-02T15:04:05.000Z07:00"
)

// Process is the subset of a supervised server process the lifecycle drives.
// *winproc.Proc satisfies it; tests use fakes.
type Process interface {
	PID() uint32
	WaitExit(timeout time.Duration) error
	KillJob() error
	Close()
}

// LifecycleConfig is the lifecycle's settings and its process/filesystem seams.
type LifecycleConfig struct {
	MaxConcurrentInstances int
	RAMBudgetMB            int
	DiskBudgetBytes        int64
	PortPoolSize           int // used by constructors that build the PortManager
	DefaultHeapMB          int
	MinHeapMB              int
	StopTimeout            time.Duration // default 30s
	// TempTTLHours is the TTL of an agent temporary instance that requests
	// none (config temp_ttl_hours, default 8).
	TempTTLHours int
	// NonHeapAllowanceMB is the per-instance non-heap RAM allowance and
	// DaemonReserveMB is RAM kept for the daemon (config
	// non_heap_allowance_mb / daemon_reserve_mb, §10.4).
	NonHeapAllowanceMB int
	DaemonReserveMB    int

	// StartProcess launches a server process. Nil means this build cannot
	// launch one yet: the operation stays running in STARTING for the
	// provisioning/readiness integration (P2.5) to finish.
	StartProcess func(ctx context.Context, inst Instance) (Process, error)
	// StopProcess stops a launched process. Nil falls back to KillJob.
	StopProcess func(ctx context.Context, p Process, timeout time.Duration) error
	// RemoveInstanceDir deletes an instance directory during cleanup. Nil
	// means os.RemoveAll; the migration/baseline tasks install the safe deleter.
	RemoveInstanceDir func(path string) error

	// DataRoot is where instance directories and their instance.json mirrors
	// live. Empty disables mirror writes (unit tests that do not care).
	DataRoot string
	// StartGate runs before every start attempt. Startup recovery installs it
	// to block starts after a RECOVERED restore until an admin confirms.
	StartGate func(instanceID string) error
	// EulaGate runs before every create. It returns EULA_NOT_ACCEPTED until
	// the admin has accepted the Minecraft EULA (see daemon/eula).
	EulaGate func() error
}

// Lifecycle drives instance state, operations and reservations.
type Lifecycle struct {
	db    *sql.DB
	ports *PortManager
	cfg   LifecycleConfig
	gate  func(instanceID string) error

	mu    sync.Mutex // serializes state-driving calls inside this daemon
	procs map[string]Process
	// stopping marks instances whose blocking process stop is running outside
	// mu. While it is set the stop owns the process handle and Destroy must not
	// drive the same handle (it applies the destroy intent when the stop ends).
	stopping map[string]bool
	// resetting marks instances whose world reset is running outside mu. While
	// it is set Start, Restart and Destroy refuse the instance: the reset is
	// deleting its world and must stay the only owner of that tree.
	resetting map[string]bool
}

// NewLifecycle builds a lifecycle over the store, the port manager and cfg.
func NewLifecycle(db *sql.DB, ports *PortManager, cfg LifecycleConfig) *Lifecycle {
	if cfg.StopTimeout == 0 {
		cfg.StopTimeout = 30 * time.Second
	}
	if cfg.DefaultHeapMB == 0 {
		cfg.DefaultHeapMB = 1024
	}
	if cfg.MinHeapMB == 0 {
		cfg.MinHeapMB = 512
	}
	if cfg.MaxConcurrentInstances == 0 {
		cfg.MaxConcurrentInstances = 3
	}
	if cfg.TempTTLHours == 0 {
		cfg.TempTTLHours = 8
	}
	return &Lifecycle{db: db, ports: ports, cfg: cfg, procs: map[string]Process{},
		stopping: map[string]bool{}, resetting: map[string]bool{}}
}

// SetStartGate installs the pre-start gate (startup recovery). It must be set
// before the daemon serves requests.
func (l *Lifecycle) SetStartGate(gate func(instanceID string) error) { l.gate = gate }

// checkStartGate runs before a start operation is even created, so a refused
// start leaves no running operation behind.
func (l *Lifecycle) checkStartGate(instanceID string) error {
	if l.gate == nil {
		return nil
	}
	return l.gate(instanceID)
}

// queryer is satisfied by *sql.DB and *sql.Tx.
type queryer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func nowTS() string { return time.Now().UTC().Format(tsLayout) }

// parseTS reads a stored timestamp; empty means the zero time.
func parseTS(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, _ := time.Parse(tsLayout, s)
	return t
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (l *Lifecycle) nonHeapMB() int {
	if l.cfg.NonHeapAllowanceMB > 0 {
		return l.cfg.NonHeapAllowanceMB
	}
	return NonHeapPerInstanceMB
}

func (l *Lifecycle) daemonReserveMB() int {
	if l.cfg.DaemonReserveMB > 0 {
		return l.cfg.DaemonReserveMB
	}
	return DaemonReserveMB
}

// ---------------------------------------------------------------------------
// Persistence helpers

func loadInstance(ctx context.Context, q queryer, id string) (Instance, error) {
	var inst Instance
	var state, category, policy string
	var expires, last sql.NullString
	var credential, session sql.NullString
	var slot sql.NullInt64
	var protected int
	err := q.QueryRowContext(ctx, `SELECT id, state, category, owner, cleanup_policy, ttl_hours,
			expires_at, last_activity_at, dir, heap_mb, credential_id, session_id,
			protected_persistent, slot, terminal_intent
		FROM instances WHERE id = ?`, id).Scan(&inst.ID, &state, &category, &inst.Owner, &policy,
		&inst.TTLHours, &expires, &last, &inst.Dir, &inst.HeapMB, &credential, &session,
		&protected, &slot, &inst.TerminalIntent)
	if err != nil {
		return Instance{}, err
	}
	inst.State = State(state)
	inst.Category = Category(category)
	inst.CleanupPolicy = Policy(policy)
	inst.ExpiresAt = parseTS(expires.String)
	inst.LastActivity = parseTS(last.String)
	inst.CredentialID = credential.String
	inst.SessionID = session.String
	inst.ProtectedPersistent = protected != 0
	if slot.Valid {
		s := Slot{Index: int(slot.Int64), InstanceID: id}
		err := q.QueryRowContext(ctx, `SELECT game, devmcp, paperws FROM ports WHERE instance_id = ?`, id).
			Scan(&s.Game, &s.DevMCP, &s.PaperWS)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return Instance{}, err
		}
		inst.Slot = s
	}
	return inst, nil
}

func loadOperation(ctx context.Context, q queryer, id string) (Operation, error) {
	var op Operation
	var errJSON sql.NullString
	err := q.QueryRowContext(ctx, `SELECT id, kind, instance_id, state, progress, error_json,
			desired_terminal_action
		FROM operations WHERE id = ?`, id).
		Scan(&op.ID, &op.Kind, &op.InstanceID, &op.State, &op.Progress, &errJSON, &op.TerminalIntent)
	if err != nil {
		return Operation{}, err
	}
	if errJSON.Valid {
		var oe OpError
		if err := json.Unmarshal([]byte(errJSON.String), &oe); err == nil {
			op.Error = &oe
		}
	}
	return op, nil
}

func marshalOpError(oe *OpError) any {
	if oe == nil {
		return nil
	}
	b, err := json.Marshal(oe)
	if err != nil {
		return nil
	}
	return string(b)
}

func insertOperation(ctx context.Context, q queryer, op Operation) error {
	_, err := q.ExecContext(ctx, `INSERT INTO operations(id, kind, instance_id, state, progress,
			error_json, desired_terminal_action) VALUES (?,?,?,?,?,?,?)`,
		op.ID, op.Kind, op.InstanceID, op.State, op.Progress, marshalOpError(op.Error), op.TerminalIntent)
	if err != nil {
		if isUniqueViolation(err) {
			return auth.Coded("INVALID_STATE", "another operation is already in progress for instance %s", op.InstanceID)
		}
		return err
	}
	return nil
}

func isUniqueViolation(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "UNIQUE constraint failed") ||
		strings.Contains(err.Error(), "constraint failed: UNIQUE"))
}

// setStateFrom is the ONLY state writer: a compare-and-swap that never moves a
// row that already left "from". A stale writer (a provisioning goroutine racing
// destroy) must never resurrect a DELETED row or overwrite another transition.
func setStateFrom(ctx context.Context, q queryer, id string, from, st State) error {
	res, err := q.ExecContext(ctx,
		`UPDATE instances SET state = ?, updated_at = ? WHERE id = ? AND state = ?`,
		string(st), nowTS(), id, string(from))
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrStateChanged
	}
	return nil
}

// ErrStateChanged reports a state write that lost a race: the row moved on.
var ErrStateChanged = errors.New("state changed under the writer")

// setLastActivity is the ONLY writer of the idle clock: console execution and
// player presence. Log reads and session leases never call it.
func setLastActivity(ctx context.Context, q queryer, id string, at time.Time) error {
	_, err := q.ExecContext(ctx, `UPDATE instances SET last_activity_at = ?, updated_at = ? WHERE id = ?`,
		at.UTC().Format(tsLayout), nowTS(), id)
	return err
}

func setTerminalIntent(ctx context.Context, q queryer, id, intent string) error {
	_, err := q.ExecContext(ctx, `UPDATE instances SET terminal_intent = ?, cleanup_requested_at = COALESCE(cleanup_requested_at, ?),
			updated_at = ? WHERE id = ?`, intent, nowTS(), nowTS(), id)
	return err
}

func setOpState(ctx context.Context, q queryer, id, st string, opErr *OpError) error {
	_, err := q.ExecContext(ctx, `UPDATE operations SET state = ?, error_json = ?, updated_at = ? WHERE id = ?`,
		st, marshalOpError(opErr), nowTS(), id)
	return err
}

func setOpIntent(ctx context.Context, q queryer, id, intent string) error {
	_, err := q.ExecContext(ctx, `UPDATE operations SET desired_terminal_action = ?, updated_at = ? WHERE id = ?`, intent, nowTS(), id)
	return err
}

func opError(code string, err error) *OpError {
	return &OpError{Code: code, Message: err.Error()}
}

// ---------------------------------------------------------------------------
// Authorization

func ownerOf(p auth.Principal) string {
	if p.Class == "agent" && !p.Internal {
		return "agent:" + p.CredentialID + ":" + p.SessionID
	}
	return "user"
}

// OwnerOf is the canonical owner string a principal's instances carry. It is
// exported so sibling services (baselines) scope rows with the same rule.
func OwnerOf(p auth.Principal) string { return ownerOf(p) }

// checkPrincipal resolves the authenticated identity and rejects revoked
// credentials (a principal whose credential row no longer exists).
func (l *Lifecycle) checkPrincipal(ctx context.Context, q queryer) (auth.Principal, error) {
	p, ok := auth.PrincipalFrom(ctx)
	if !ok {
		return auth.Principal{}, auth.Coded("FORBIDDEN", "authentication required")
	}
	if p.Internal {
		return p, nil
	}
	if p.CredentialID != "" {
		var one int
		err := q.QueryRowContext(ctx, `SELECT 1 FROM credentials WHERE id = ?`, p.CredentialID).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return auth.Principal{}, auth.Coded("UNAUTHORIZED", "credential revoked")
		}
		if err != nil {
			return auth.Principal{}, err
		}
	}
	return p, nil
}

func notFound() error { return auth.Coded("NOT_FOUND", "instance not found") }

// forbiddenOwner is deliberately shaped exactly like notFound: an agent must
// not learn whether someone else's instance exists.
func forbiddenOwner() error { return auth.Coded("FORBIDDEN_OWNER", "instance not found") }

func (l *Lifecycle) authorizeInstance(ctx context.Context, id string) (Instance, auth.Principal, error) {
	p, err := l.checkPrincipal(ctx, l.db)
	if err != nil {
		return Instance{}, p, err
	}
	inst, err := loadInstance(ctx, l.db, id)
	if errors.Is(err, sql.ErrNoRows) {
		return Instance{}, p, notFound()
	}
	if err != nil {
		return Instance{}, p, err
	}
	if p.Internal || p.Class == "admin" {
		return inst, p, nil
	}
	if p.Class != "agent" {
		return Instance{}, p, auth.Coded("FORBIDDEN_SCOPE", "agent credential required")
	}
	if inst.Category != Temporary {
		return Instance{}, p, auth.Coded("FORBIDDEN_SCOPE", "persistent instances are admin-managed")
	}
	if inst.Owner != ownerOf(p) {
		return Instance{}, p, forbiddenOwner()
	}
	return inst, p, nil
}

// normalizeCreate applies the server-side identity rules: agents can only
// create temporary instances owned by their own credential/session, and
// Migration is reserved for the internal migration principal.
func normalizeCreate(req CreateRequest, p auth.Principal) (CreateRequest, error) {
	if !p.Internal && p.Class != "admin" && p.Class != "agent" {
		return req, auth.Coded("FORBIDDEN_SCOPE", "agent credential required")
	}
	if !p.Internal && p.Class == "agent" {
		own := ownerOf(p)
		// Idempotent: Create normalizes first and ReserveCreateTx may run the
		// same request again; only values that conflict with the principal are
		// escalation.
		if req.Category == Persistent || req.Migration ||
			(req.Owner != "" && req.Owner != own) ||
			(req.CredentialID != "" && req.CredentialID != p.CredentialID) ||
			(req.SessionID != "" && req.SessionID != p.SessionID) {
			return req, auth.Coded("FORBIDDEN_SCOPE",
				"agents may only create temporary instances owned by their own credential and session")
		}
		req.Category = Temporary
		req.Owner = own
		req.CredentialID = p.CredentialID
		req.SessionID = p.SessionID
		return req, nil
	}
	if req.Migration && !p.Internal {
		return req, auth.Coded("FORBIDDEN_SCOPE", "migration requires the internal migration principal")
	}
	if req.SlotHolder != "" && !p.Internal {
		return req, auth.Coded("FORBIDDEN_SCOPE", "adopting a reserved slot requires the internal migration principal")
	}
	if req.SlotHolder != "" && !req.Migration {
		return req, auth.Coded("INVALID_REQUEST", "slot_holder is only valid on a migration create")
	}
	if req.Category == "" {
		req.Category = Temporary
	}
	if req.Owner == "" {
		req.Owner = "user"
	}
	return req, nil
}

// ---------------------------------------------------------------------------
// Public service API

// Create validates identity, reserves quota+slot+operation atomically and
// starts the create operation. With autostart=false the instance lands in
// STOPPED; with autostart=true the operation stays running in PROVISIONING for
// the provisioning flow (P2.5) to continue.
func (l *Lifecycle) Create(ctx context.Context, req CreateRequest) (Operation, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	p, err := l.checkPrincipal(ctx, l.db)
	if err != nil {
		return Operation{}, err
	}
	req, err = normalizeCreate(req, p)
	if err != nil {
		return Operation{}, err
	}
	if l.cfg.EulaGate != nil {
		if err := l.cfg.EulaGate(); err != nil {
			return Operation{}, err
		}
	}
	// The RECOVERED gate is not only a start gate: a create that autostarts
	// launches directly, so it must be refused here too. There is no instance
	// id yet, so only the recovery-wide checks apply.
	if err := l.checkStartGate(""); err != nil {
		return Operation{}, err
	}

	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return Operation{}, err
	}
	defer tx.Rollback()

	res, err := l.ReserveCreateTx(ctx, tx, req, p)
	if err != nil {
		return Operation{}, err
	}
	if err := setStateFrom(ctx, tx, res.InstanceID, CREATED, PROVISIONING); err != nil {
		return Operation{}, err
	}
	if err := setOpState(ctx, tx, res.OperationID, OpRunning, nil); err != nil {
		return Operation{}, err
	}
	if !req.Autostart {
		if err := setStateFrom(ctx, tx, res.InstanceID, PROVISIONING, STOPPED); err != nil {
			return Operation{}, err
		}
		if err := setOpState(ctx, tx, res.OperationID, OpSucceeded, nil); err != nil {
			return Operation{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Operation{}, err
	}
	l.writeMirrorLocked(ctx, res.InstanceID)
	return loadOperation(ctx, l.db, res.OperationID)
}

// Start starts a stopped (or failed) instance and returns its operation.
func (l *Lifecycle) Start(ctx context.Context, instanceID string) (Operation, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	inst, _, err := l.authorizeInstance(ctx, instanceID)
	if err != nil {
		return Operation{}, err
	}
	if err := l.checkStartGate(instanceID); err != nil {
		return Operation{}, err
	}
	op, err := l.startLocked(ctx, inst, "start")
	l.writeMirrorLocked(ctx, instanceID)
	return op, err
}

// Stop gracefully stops a running instance. It never deletes anything.
// The lifecycle lock is released for the blocking process stop so other
// operations (including stop retries on other instances) are not stalled
// behind StopGraceful (#2).
func (l *Lifecycle) Stop(ctx context.Context, instanceID string) (Operation, error) {
	l.mu.Lock()
	inst, _, err := l.authorizeInstance(ctx, instanceID)
	if err != nil {
		l.mu.Unlock()
		return Operation{}, err
	}
	switch inst.State {
	case READY, STARTING:
	default:
		l.mu.Unlock()
		return Operation{}, auth.Coded("INVALID_STATE", "cannot stop instance in state %s", inst.State)
	}
	op, err := l.beginOperation(ctx, inst.ID, "stop", "none")
	if err != nil {
		l.mu.Unlock()
		return Operation{}, err
	}
	to, err := Next(inst.State, EvStopReq)
	if err != nil {
		l.mu.Unlock()
		return Operation{}, err
	}
	if err := setStateFrom(ctx, l.db, inst.ID, inst.State, to); err != nil {
		l.mu.Unlock()
		return Operation{}, err
	}
	// Claim the instance before releasing the lock: the stop below runs outside
	// mu, and Destroy must see that this stop owns the process handle.
	l.stopping[inst.ID] = true
	l.mu.Unlock()

	_ = l.stopProcessLocked(ctx, inst, op)
	l.mu.Lock()
	l.writeMirrorLocked(ctx, instanceID)
	l.mu.Unlock()
	return l.loadOp(ctx, op.ID)
}

// Shutdown stops every running instance for daemon exit: each server gets the
// same graceful console stop as a manual stop (and the same per-server
// timeout). It never deletes files. The sweep is bounded by ctx: when it
// expires the remaining instances are left for the process exit to reap. It
// returns the first error but still attempts every instance that fits the
// budget.
func (l *Lifecycle) Shutdown(ctx context.Context) error {
	rows, err := l.db.QueryContext(ctx, `SELECT id FROM instances WHERE state IN ('READY','STARTING')`)
	if err != nil {
		return err
	}
	ids := make([]string, 0, 8)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	var first error
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		if _, err := l.Stop(ctx, id); err != nil {
			if auth.CodeOf(err) == "INVALID_STATE" {
				continue // moved on (stopped or crashed) while sweeping
			}
			if first == nil {
				first = err
			}
		}
	}
	return first
}

// Restart stops and starts within ONE operation. It never runs cleanup, so a
// temporary instance's world files survive a restart.
func (l *Lifecycle) Restart(ctx context.Context, instanceID string) (Operation, error) {
	l.mu.Lock()
	inst, _, err := l.authorizeInstance(ctx, instanceID)
	if err != nil {
		l.mu.Unlock()
		return Operation{}, err
	}
	switch inst.State {
	case READY, STARTING, STOPPED:
	default:
		l.mu.Unlock()
		return Operation{}, auth.Coded("INVALID_STATE", "cannot restart instance in state %s", inst.State)
	}
	if err := l.checkStartGate(instanceID); err != nil {
		l.mu.Unlock()
		return Operation{}, err
	}
	op, err := l.beginOperation(ctx, inst.ID, "restart", "none")
	if err != nil {
		l.mu.Unlock()
		return Operation{}, err
	}

	if inst.State == READY || inst.State == STARTING {
		to, err := Next(inst.State, EvStopReq)
		if err != nil {
			l.mu.Unlock()
			return Operation{}, err
		}
		if err := setStateFrom(ctx, l.db, inst.ID, inst.State, to); err != nil {
			l.mu.Unlock()
			return Operation{}, err
		}
		l.stopping[inst.ID] = true
		l.mu.Unlock()
		if stopErr := l.stopProcessLocked(ctx, inst, op); stopErr != nil {
			l.mu.Lock()
			out, lerr := l.loadOp(ctx, op.ID)
			l.mu.Unlock()
			return out, lerr
		}
		l.mu.Lock()
		// The stop may have applied a concurrent destroy intent and deleted the
		// instance: never start from a stale STOPPED assumption.
		inst, err = loadInstance(ctx, l.db, inst.ID)
		if err != nil {
			l.mu.Unlock()
			return Operation{}, err
		}
		if inst.State != STOPPED {
			out, lerr := l.loadOp(ctx, op.ID)
			l.mu.Unlock()
			return out, lerr
		}
	}
	if err := l.clearTrackedProcessLocked(ctx, inst.ID); err != nil {
		l.mu.Unlock()
		return Operation{}, err
	}

	started, err := l.startForOperation(ctx, inst, op)
	l.writeMirrorLocked(ctx, instanceID)
	l.mu.Unlock()
	return started, err
}

// Destroy requests destruction. A running instance is stopped first; the
// durable intent (instance.terminal_intent + operation.desired_terminal_action)
// makes the sequence resumable after a crash. Cleanup errors are reported on a
// failed operation and leave CLEANUP_FAILED, never a silent STOPPED orphan.
func (l *Lifecycle) Destroy(ctx context.Context, instanceID string) (Operation, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	inst, _, err := l.authorizeInstance(ctx, instanceID)
	if err != nil {
		return Operation{}, err
	}
	if err := l.checkNotResettingLocked(inst.ID); err != nil {
		return Operation{}, err
	}
	if inst.State == DELETED {
		return l.latestDestroyOp(ctx, instanceID)
	}
	if err := setTerminalIntent(ctx, l.db, instanceID, "destroy"); err != nil {
		return Operation{}, err
	}
	op, err := l.ensureDestroyOp(ctx, inst.ID)
	if err != nil {
		return Operation{}, err
	}
	inst, err = loadInstance(ctx, l.db, instanceID)
	if err != nil {
		return Operation{}, err
	}
	op, err = l.driveDestroyLocked(ctx, inst, op)
	l.writeMirrorLocked(ctx, instanceID)
	return op, err
}

// ResumeDestroy continues a persisted destroy intent after a daemon restart.
func (l *Lifecycle) ResumeDestroy(ctx context.Context, instanceID string) (Operation, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	inst, _, err := l.authorizeInstance(ctx, instanceID)
	if err != nil {
		return Operation{}, err
	}
	if err := l.checkNotResettingLocked(inst.ID); err != nil {
		return Operation{}, err
	}
	if inst.State == DELETED {
		return l.latestDestroyOp(ctx, instanceID)
	}
	op, err := l.ensureDestroyOp(ctx, inst.ID)
	if err != nil {
		return Operation{}, err
	}
	inst, err = loadInstance(ctx, l.db, instanceID)
	if err != nil {
		return Operation{}, err
	}
	op, err = l.driveDestroyLocked(ctx, inst, op)
	l.writeMirrorLocked(ctx, instanceID)
	return op, err
}

// Poll returns one operation to a principal that may see it.
func (l *Lifecycle) Poll(ctx context.Context, opID string) (Operation, error) {
	p, err := l.checkPrincipal(ctx, l.db)
	if err != nil {
		return Operation{}, err
	}
	op, err := loadOperation(ctx, l.db, opID)
	if errors.Is(err, sql.ErrNoRows) {
		return Operation{}, notFound()
	}
	if err != nil {
		return Operation{}, err
	}
	inst, err := loadInstance(ctx, l.db, op.InstanceID)
	if errors.Is(err, sql.ErrNoRows) {
		return Operation{}, notFound()
	}
	if err != nil {
		return Operation{}, err
	}
	if p.Internal || p.Class == "admin" {
		return op, nil
	}
	if p.Class != "agent" {
		return Operation{}, auth.Coded("FORBIDDEN_SCOPE", "agent credential required")
	}
	if inst.Owner != ownerOf(p) {
		return Operation{}, forbiddenOwner()
	}
	return op, nil
}

// RunDetached persists an operation for instanceID and runs fn in the
// background. fn's context keeps the caller's values (the principal) but not
// its cancellation or deadline, so a client timeout or disconnect never kills
// the work; the operation row records the outcome for Poll. The instance is
// authorized before the operation is created, and the one-mutating-operation
// index keeps a lifecycle action from running beside it.
func (l *Lifecycle) RunDetached(ctx context.Context, instanceID, kind string, fn func(context.Context) error) (Operation, error) {
	return l.runDetached(ctx, instanceID, kind, false, fn)
}

// RunDetachedLocked is RunDetached with the instance lifecycle mutex held for
// the entire duration of fn. Baseline capture and restore use it so a Start,
// Destroy or Reset cannot race a long copy/swap while the instance is only
// momentarily STOPPED (#55).
func (l *Lifecycle) RunDetachedLocked(ctx context.Context, instanceID, kind string, fn func(context.Context) error) (Operation, error) {
	return l.runDetached(ctx, instanceID, kind, true, fn)
}

func (l *Lifecycle) runDetached(ctx context.Context, instanceID, kind string, holdLock bool, fn func(context.Context) error) (Operation, error) {
	l.mu.Lock()
	inst, _, err := l.authorizeInstance(ctx, instanceID)
	if err != nil {
		l.mu.Unlock()
		return Operation{}, err
	}
	op, err := l.beginOperation(ctx, inst.ID, kind, "none")
	l.mu.Unlock()
	if err != nil {
		return Operation{}, err
	}
	bg := context.WithoutCancel(ctx)
	go func() {
		if holdLock {
			l.mu.Lock()
			defer l.mu.Unlock()
		}
		if err := fn(bg); err != nil {
			code := auth.CodeOf(err)
			if code == "" {
				code = "INTERNAL"
			}
			_ = setOpState(bg, l.db, op.ID, OpFailed, opError(code, err))
			return
		}
		_ = setOpState(bg, l.db, op.ID, OpSucceeded, nil)
	}()
	return op, nil
}

// Get returns one instance the principal may see.
func (l *Lifecycle) Get(ctx context.Context, id string) (Instance, error) {
	inst, _, err := l.authorizeInstance(ctx, id)
	return inst, err
}

// List returns instances: all for admins, only the agent's own temporary ones
// otherwise.
func (l *Lifecycle) List(ctx context.Context) ([]Instance, error) {
	p, err := l.checkPrincipal(ctx, l.db)
	if err != nil {
		return nil, err
	}
	query := `SELECT id FROM instances WHERE state <> 'DELETED'`
	var args []any
	if !p.Internal && p.Class != "admin" {
		if p.Class != "agent" {
			return nil, auth.Coded("FORBIDDEN_SCOPE", "agent credential required")
		}
		query += ` AND owner = ? AND category = 'temporary'`
		args = append(args, ownerOf(p))
	}
	query += ` ORDER BY created_at, id`
	rows, err := l.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	out := make([]Instance, 0, len(ids))
	for _, id := range ids {
		inst, err := loadInstance(ctx, l.db, id)
		if err != nil {
			return nil, err
		}
		out = append(out, inst)
	}
	return out, nil
}

// HasProcess reports whether a supervised process handle is still tracked.
// A tracked handle means the process may still be running even when the state
// says otherwise (a failed stop keeps the handle and marks the instance FAILED).
func (l *Lifecycle) HasProcess(instanceID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ok := l.procs[instanceID]
	return ok
}

// Process returns the tracked process handle for an instance, if any. The
// console API uses it to write commands to a running server.
func (l *Lifecycle) Process(instanceID string) (Process, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	p, ok := l.procs[instanceID]
	return p, ok
}

// RecordActivity resets the instance's idle clock. Console command execution
// calls it; player presence calls it from the cleanup sweeper. Log reads and
// session-lease activity never do.
func (l *Lifecycle) RecordActivity(ctx context.Context, instanceID string) error {
	inst, _, err := l.authorizeInstance(ctx, instanceID)
	if err != nil {
		return err
	}
	if inst.State == DELETED {
		return auth.Coded("INVALID_STATE", "instance %s is deleted", instanceID)
	}
	return setLastActivity(ctx, l.db, instanceID, time.Now())
}

// ---------------------------------------------------------------------------
// Driving operations

func (l *Lifecycle) loadOp(ctx context.Context, id string) (Operation, error) {
	return loadOperation(ctx, l.db, id)
}

func (l *Lifecycle) beginOperation(ctx context.Context, instanceID, kind, intent string) (Operation, error) {
	id, err := newID()
	if err != nil {
		return Operation{}, err
	}
	op := Operation{ID: id, Kind: kind, InstanceID: instanceID, State: OpRunning, TerminalIntent: intent}
	if err := insertOperation(ctx, l.db, op); err != nil {
		return Operation{}, err
	}
	return op, nil
}

func (l *Lifecycle) ensureDestroyOp(ctx context.Context, instanceID string) (Operation, error) {
	var id string
	err := l.db.QueryRowContext(ctx, `SELECT id FROM operations WHERE instance_id = ? AND state IN ('queued','running')`,
		instanceID).Scan(&id)
	if err == nil {
		if err := setOpIntent(ctx, l.db, id, "destroy"); err != nil {
			return Operation{}, err
		}
		return loadOperation(ctx, l.db, id)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Operation{}, err
	}
	return l.beginOperation(ctx, instanceID, "destroy", "destroy")
}

func (l *Lifecycle) latestDestroyOp(ctx context.Context, instanceID string) (Operation, error) {
	var id string
	err := l.db.QueryRowContext(ctx, `SELECT id FROM operations WHERE instance_id = ? AND kind = 'destroy'
		ORDER BY created_at DESC, rowid DESC LIMIT 1`, instanceID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return Operation{}, auth.Coded("INVALID_STATE", "instance %s is already deleted", instanceID)
	}
	if err != nil {
		return Operation{}, err
	}
	return loadOperation(ctx, l.db, id)
}

// driveDestroyLocked moves an instance toward DELETED according to its state.
func (l *Lifecycle) driveDestroyLocked(ctx context.Context, inst Instance, op Operation) (Operation, error) {
	if l.stopping[inst.ID] {
		// A stop is running outside mu and owns the process handle. Applying the
		// persisted destroy intent is that stop's job when it finishes; driving
		// the handle here would run a second stop/close on it.
		return op, nil
	}
	switch inst.State {
	case READY, STARTING, STOPPING:
		if err := l.stopForDestroyLocked(ctx, inst, op); err != nil {
			return l.loadOp(ctx, op.ID)
		}
		inst.State = STOPPED
		fallthrough
	case STOPPED:
		if err := l.transitionLocked(ctx, inst.ID, STOPPED, EvDestroyIntent); err != nil {
			return Operation{}, err
		}
		fallthrough
	case CLEANUP, CLEANUP_FAILED, CREATED, PROVISIONING, FAILED:
		// A failed stop leaves FAILED (or CLEANUP) with a live handle. Never
		// delete a running server's files: stop it first, and abort on failure.
		if _, ok := l.procs[inst.ID]; ok {
			if err := l.stopTrackedProcess(ctx, inst.ID); err != nil {
				_ = l.failStop(ctx, inst.ID, op, err)
				return l.loadOp(ctx, op.ID)
			}
		}
		return l.cleanupLocked(ctx, inst.ID, op)
	default:
		return Operation{}, auth.Coded("INVALID_STATE", "cannot destroy instance in state %s", inst.State)
	}
}

// stopForDestroyLocked stops the process (if any) and waits for exit, but does
// not clean up yet.
func (l *Lifecycle) stopForDestroyLocked(ctx context.Context, inst Instance, op Operation) error {
	if inst.State != STOPPING {
		to, err := Next(inst.State, EvDestroy)
		if err != nil {
			return err
		}
		if err := setStateFrom(ctx, l.db, inst.ID, inst.State, to); err != nil {
			return err
		}
	}
	if err := l.stopTrackedProcess(ctx, inst.ID); err != nil {
		return l.failStop(ctx, inst.ID, op, err)
	}
	to, err := Next(STOPPING, EvExited)
	if err != nil {
		return err
	}
	return setStateFrom(ctx, l.db, inst.ID, STOPPING, to)
}

// failStop records a failed stop: the instance is FAILED with diagnostics and
// the operation fails, never a false success. It returns an error so callers
// (Destroy, Restart) abort instead of continuing as if the process had exited.
func (l *Lifecycle) failStop(ctx context.Context, instanceID string, op Operation, cause error) error {
	_ = l.transitionLocked(ctx, instanceID, STOPPING, EvCrash)
	if err := setOpState(ctx, l.db, op.ID, OpFailed, opError("STOP_FAILED", cause)); err != nil {
		return err
	}
	return auth.Coded("STOP_FAILED", "%v", cause)
}

// stopProcessLocked handles a plain stop operation (no cleanup unless a
// persisted destroy intent says otherwise). It manages l.mu itself: the lock
// is released for the blocking process stop so other operations are not
// stalled behind StopGraceful (#2). Callers must NOT hold l.mu.
func (l *Lifecycle) stopProcessLocked(ctx context.Context, inst Instance, op Operation) error {
	// Take the handle out of the table under the lock, then release it for the
	// blocking stop: this stop is now the handle's only owner, so Destroy (or a
	// watcher) can never drive or close the same Win32 handle concurrently.
	l.mu.Lock()
	p, ok := l.procs[inst.ID]
	if ok {
		delete(l.procs, inst.ID)
	}
	l.stopping[inst.ID] = true
	l.mu.Unlock()

	if !ok {
		// No tracked process: nothing to stop, treat as already stopped.
		l.mu.Lock()
		defer l.mu.Unlock()
		delete(l.stopping, inst.ID)
		if err := l.transitionLocked(ctx, inst.ID, STOPPING, EvExited); err != nil {
			return err
		}
		return l.finishStopLocked(ctx, inst.ID, op)
	}

	// Blocking stop without holding l.mu.
	if err := l.cfg.StopProcess(ctx, p, l.cfg.StopTimeout); err != nil {
		l.mu.Lock()
		defer l.mu.Unlock()
		delete(l.stopping, inst.ID)
		if _, exists := l.procs[inst.ID]; !exists {
			l.procs[inst.ID] = p // keep the handle: a retry can still stop it
		}
		return l.failStop(ctx, inst.ID, op, err)
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.stopping, inst.ID)
	p.Close()
	if err := l.transitionLocked(ctx, inst.ID, STOPPING, EvExited); err != nil {
		return err
	}
	return l.finishStopLocked(ctx, inst.ID, op)
}

// finishStopLocked completes a stop that already transitioned STOPPING->
// STOPPED: if a destroy intent was persisted meanwhile, it applies it and runs
// the cleanup, otherwise the operation succeeds. It must be called with l.mu
// held.
func (l *Lifecycle) finishStopLocked(ctx context.Context, instanceID string, op Operation) error {
	inst, err := loadInstance(ctx, l.db, instanceID)
	if err != nil {
		return err
	}
	if inst.State == STOPPED && inst.TerminalIntent == "destroy" {
		if err := l.transitionLocked(ctx, instanceID, STOPPED, EvDestroyIntent); err != nil {
			return err
		}
		_, err := l.cleanupLocked(ctx, instanceID, op)
		return err
	}
	return setOpState(ctx, l.db, op.ID, OpSucceeded, nil)
}

// watchProcess watches one tracked process from launch until exit. op is the
// start operation (used when a STARTING instance dies before readiness); pass
// an empty Operation for a READY instance's crash watcher. A STOPPING instance
// is left to the stop path, which owns the handle.
func (l *Lifecycle) watchProcess(instanceID string, proc Process, op Operation) {
	if err := proc.WaitExit(-1); err != nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if cur, ok := l.procs[instanceID]; !ok || cur != proc {
		return
	}
	ctx := context.Background()
	inst, err := loadInstance(ctx, l.db, instanceID)
	if err != nil {
		return
	}
	switch inst.State {
	case STARTING, READY:
	default:
		// STOPPING is left to the stop path: reaping it here would turn a
		// failed stop into a false success.
		return
	}
	delete(l.procs, instanceID)
	proc.Close()
	switch inst.State {
	case STARTING:
		if op.ID != "" {
			_ = setOpState(ctx, l.db, op.ID, OpFailed, opError("START_FAILED", errors.New("process exited before startup completed")))
		}
		_ = l.transitionLocked(ctx, instanceID, STARTING, EvExit)
	case READY:
		_ = l.transitionLocked(ctx, instanceID, READY, EvCrash)
	}
	// Keep instance.json in step with watcher-driven failures (#99).
	l.writeMirrorLocked(ctx, instanceID)
}

func (l *Lifecycle) stopTrackedProcess(ctx context.Context, instanceID string) error {
	p, ok := l.procs[instanceID]
	if !ok {
		return nil
	}
	var err error
	if l.cfg.StopProcess != nil {
		err = l.cfg.StopProcess(ctx, p, l.cfg.StopTimeout)
	} else {
		_ = p.WaitExit(l.cfg.StopTimeout)
		err = p.KillJob()
	}
	if err != nil {
		return err // keep the handle: the caller reports FAILED and a retry can still stop it
	}
	p.Close()
	delete(l.procs, instanceID)
	return nil
}

func (l *Lifecycle) transitionLocked(ctx context.Context, instanceID string, from State, ev Event) error {
	to, err := Next(from, ev)
	if err != nil {
		return err
	}
	return setStateFrom(ctx, l.db, instanceID, from, to)
}

// cleanupLocked releases ports and the reservation, deletes the instance
// directory, then marks the instance DELETED. Any failure becomes
// CLEANUP_FAILED with the error persisted on the operation.
func (l *Lifecycle) cleanupLocked(ctx context.Context, instanceID string, op Operation) (Operation, error) {
	inst, err := loadInstance(ctx, l.db, instanceID)
	if err != nil {
		return Operation{}, err
	}
	if inst.State != CLEANUP {
		to, err := Next(inst.State, EvDestroy)
		if err != nil {
			to, err = Next(inst.State, EvRetryCleanup)
		}
		if err != nil {
			return Operation{}, err
		}
		if err := setStateFrom(ctx, l.db, instanceID, inst.State, to); err != nil {
			return Operation{}, err
		}
	}

	// Release quota outside the transaction and delete the directory without
	// holding a write transaction across it: os.RemoveAll of a whole server
	// tree can take minutes (worlds are GBs), and holding the single SQLite
	// writer connection across it stalls every other daemon query and CLI
	// write (#33). Release is its own short idempotent transaction; a failed
	// delete still transitions to CLEANUP_FAILED with the error on the
	// operation so the destroy stays retryable.
	remove := l.cfg.RemoveInstanceDir
	if remove == nil {
		remove = os.RemoveAll
	}
	if err := l.releaseQuota(ctx, instanceID); err != nil {
		return Operation{}, err
	}
	if inst.Dir != "" {
		if err := remove(inst.Dir); err != nil {
			return l.failCleanup(ctx, instanceID, op, err)
		}
	}
	if err := setStateFrom(ctx, l.db, instanceID, CLEANUP, DELETED); err != nil {
		return Operation{}, err
	}
	if err := setOpState(ctx, l.db, op.ID, OpSucceeded, nil); err != nil {
		return Operation{}, err
	}
	return l.loadOp(ctx, op.ID)
}

func (l *Lifecycle) failCleanup(ctx context.Context, instanceID string, op Operation, cause error) (Operation, error) {
	to, err := Next(CLEANUP, EvCleanupErr)
	if err != nil {
		return Operation{}, err
	}
	if err := setStateFrom(ctx, l.db, instanceID, CLEANUP, to); err != nil {
		return Operation{}, err
	}
	oe := opError("CLEANUP_FAILED", cause)
	if err := setOpState(ctx, l.db, op.ID, OpFailed, oe); err != nil {
		return Operation{}, err
	}
	return l.loadOp(ctx, op.ID)
}

// ReleaseQuota frees the instance's port slot and marks its reservation
// released (#42). Exported for startup reconciliation, which must release
// quota for instances left PROVISIONING when the daemon died.
func (l *Lifecycle) ReleaseQuota(ctx context.Context, instanceID string) error {
	return l.releaseQuota(ctx, instanceID)
}

// releaseQuota frees the instance's port slot and marks its reservation
// released. It is idempotent: cleanup, failProvision and startup
// reconciliation all route through it, so a retried or failed release never
// double-frees (#42).
func (l *Lifecycle) releaseQuota(ctx context.Context, instanceID string) error {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := l.ports.ReleaseTx(ctx, tx, instanceID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE reservations SET state = 'released', released_at = ?
		WHERE instance_id = ? AND released_at IS NULL`, nowTS(), instanceID); err != nil {
		return err
	}
	return tx.Commit()
}

// checkNotResettingLocked refuses lifecycle operations on an instance whose
// world reset is running outside mu. Callers must hold l.mu.
func (l *Lifecycle) checkNotResettingLocked(instanceID string) error {
	if l.resetting[instanceID] {
		return auth.Coded("INVALID_STATE", "instance %s is resetting; retry when it finishes", instanceID)
	}
	return nil
}

// clearTrackedProcessLocked makes sure no earlier process handle survives into
// a start. A tracked handle means the previous process may still be alive (a
// failed stop leaves FAILED plus the handle), so its stop is retried before a
// second JVM is launched; overwriting the handle would leak the old tree's Job
// object. Callers must hold l.mu.
func (l *Lifecycle) clearTrackedProcessLocked(ctx context.Context, instanceID string) error {
	if err := l.checkNotResettingLocked(instanceID); err != nil {
		return err
	}
	if l.stopping[instanceID] {
		return auth.Coded("INVALID_STATE", "instance %s is stopping; retry when it finishes", instanceID)
	}
	if _, ok := l.procs[instanceID]; ok {
		if err := l.stopTrackedProcess(ctx, instanceID); err != nil {
			return auth.Coded("STOP_FAILED", "cannot start %s: previous process is still running: %v", instanceID, err)
		}
	}
	return nil
}

func (l *Lifecycle) startLocked(ctx context.Context, inst Instance, kind string) (Operation, error) {
	switch inst.State {
	case STOPPED, FAILED:
	default:
		return Operation{}, auth.Coded("INVALID_STATE", "cannot start instance in state %s", inst.State)
	}
	if err := l.clearTrackedProcessLocked(ctx, inst.ID); err != nil {
		return Operation{}, err
	}
	op, err := l.beginOperation(ctx, inst.ID, kind, "none")
	if err != nil {
		return Operation{}, err
	}
	return l.startForOperation(ctx, inst, op)
}

// startForOperation re-checks resources inside the operation, occupies ports,
// launches the process and waits for readiness.
func (l *Lifecycle) startForOperation(ctx context.Context, inst Instance, op Operation) (Operation, error) {
	startedAt := time.Now()
	var ev Event
	switch inst.State {
	case STOPPED:
		ev = EvStart
	case FAILED:
		ev = EvRetryStart
	default:
		return Operation{}, auth.Coded("INVALID_STATE", "cannot start instance in state %s", inst.State)
	}

	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return Operation{}, err
	}
	defer tx.Rollback()
	if err := l.RecheckStartTx(ctx, tx, inst.ID); err != nil {
		tx.Rollback() // free the single writer connection before touching the DB again
		_ = setOpState(ctx, l.db, op.ID, OpFailed, opError(auth.CodeOf(err), err))
		return l.loadOp(ctx, op.ID)
	}
	to, err := Next(inst.State, ev)
	if err != nil {
		return Operation{}, err
	}
	if err := setStateFrom(ctx, tx, inst.ID, inst.State, to); err != nil {
		return Operation{}, err
	}
	// Starting is activity: the idle clock begins at the launch attempt.
	if err := setLastActivity(ctx, tx, inst.ID, time.Now()); err != nil {
		return Operation{}, err
	}
	if err := tx.Commit(); err != nil {
		return Operation{}, err
	}

	if err := l.ports.OccupyStart(ctx, l.db, inst.ID); err != nil {
		return l.failStarting(ctx, inst.ID, op, auth.Coded("PORT_UNAVAILABLE", "%v", err), startedAt)
	}
	if l.cfg.StartProcess == nil {
		// No launcher in this build: the operation stays running in STARTING
		// until the readiness integration (P2.5) finishes it.
		return l.loadOp(ctx, op.ID)
	}
	proc, err := l.cfg.StartProcess(ctx, inst)
	if err != nil {
		return l.failStarting(ctx, inst.ID, op, err, startedAt)
	}
	l.procs[inst.ID] = proc
	if out, ok := proc.(processOutput); ok {
		drainProcess(out, consoleLogPathFor(inst))
	}

	// P1.5 has no readiness probe; a successful launch is treated as READY.
	if err := l.transitionLocked(ctx, inst.ID, STARTING, EvReadinessOK); err != nil {
		return Operation{}, err
	}
	// Watch the process from the moment it is tracked. An exit before the READY
	// transition must fail the operation and the instance instead of leaving
	// STARTING stale; a later exit is the normal READY->CRASHED path.
	go l.watchProcess(inst.ID, proc, op)
	l.recordStartupRun(ctx, inst.ID, startedAt, "ready")
	if err := setOpState(ctx, l.db, op.ID, OpSucceeded, nil); err != nil {
		return Operation{}, err
	}
	return l.loadOp(ctx, op.ID)
}

func (l *Lifecycle) failStarting(ctx context.Context, instanceID string, op Operation, cause error, startedAt time.Time) (Operation, error) {
	_ = l.transitionLocked(ctx, instanceID, STARTING, EvExit)
	l.recordStartupRun(ctx, instanceID, startedAt, "failed")
	oe := opError(auth.CodeOf(cause), cause)
	if oe.Code == "" {
		oe.Code = "START_FAILED"
	}
	if err := setOpState(ctx, l.db, op.ID, OpFailed, oe); err != nil {
		return Operation{}, err
	}
	return l.loadOp(ctx, op.ID)
}

// recordStartupRun persists one startup timing row (READY or FAILED). It is
// diagnostics only: a write failure never turns a finished start into a failure.
func (l *Lifecycle) recordStartupRun(ctx context.Context, instanceID string, started time.Time, outcome string) {
	ready := time.Now()
	millis := ready.Sub(started).Milliseconds()
	if millis < 0 {
		millis = 0
	}
	_, _ = l.db.ExecContext(ctx, `INSERT INTO startup_runs(instance_id, started_at, ready_at, millis, outcome)
		VALUES (?,?,?,?,?)`,
		instanceID, started.UTC().Format(tsLayout), ready.UTC().Format(tsLayout), millis, outcome)
}
