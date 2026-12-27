// Package daemon owns startup reconciliation: opening the database (with
// verified-backup recovery when it is missing or corrupt), salvaging instances
// from their instance.json mirrors, repairing interrupted lifecycle state and
// holding the RECOVERED gate until an admin confirms.
package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"mctest/internal/daemon/auth"
	"mctest/internal/daemon/sessions"
	"mctest/internal/instance"
	"mctest/internal/store"
)

// Mode is how the database was obtained at startup.
type Mode string

const (
	// ModeNormal means the database opened and passed integrity_check.
	ModeNormal Mode = "NORMAL"
	// ModeRecovered means a verified backup was restored.
	ModeRecovered Mode = "RECOVERED"
	// ModeRebuild means no verified backup existed and the state was rebuilt
	// from the instance.json mirrors + directory scan.
	ModeRebuild Mode = "RECOVERED_REBUILD"
)

// PortConflict is one instance port that another process already holds.
type PortConflict struct {
	InstanceID string `json:"instance_id"`
	Port       int    `json:"port"`
	Role       string `json:"role"`
}

// RecoveryResult is what Reconcile produced; GET /recovery serves it and it is
// persisted as recovery-report-<timestamp>.json plus a recovery_reports row.
type RecoveryResult struct {
	Mode              Mode           `json:"mode"`
	ReportPath        string         `json:"report_path,omitempty"`
	RestoredFrom      string         `json:"restored_from,omitempty"`
	Confirmed         bool           `json:"confirmed"`
	Conflicts         []PortConflict `json:"conflicts"`
	BlockedInstances  []string       `json:"blocked_instances"`
	SalvagedInstances []string       `json:"salvaged_instances"`
	MissingDirs       []string       `json:"missing_instance_dirs"`
	MissingReferences []string       `json:"missing_references"`
	OrphanDirs        []string       `json:"orphaned_provisioning_dirs"`
	FailedOperations  []string       `json:"failed_operations"`
	// LostMirrorData names mirrors that could not be read, so their
	// baseline/artifact references are explicitly lost rather than masked.
	LostMirrorData []string `json:"lost_mirror_data"`
	Errors         []string `json:"errors"`
}

// RecoveryConfig is the startup reconciler's wiring.
type RecoveryConfig struct {
	DataRoot string
	// DBPath overrides <DataRoot>/db.sqlite (tests).
	DBPath       string
	PortPoolSize int

	LifecycleConfig instance.LifecycleConfig
	CleanupConfig   instance.CleanupConfig
	// CleanupPlayers builds the production player-presence seam once the
	// lifecycle exists (it is created during reconcile).
	CleanupPlayers func(lc *instance.Lifecycle) func(instanceID string) (int, error)

	SessionLeaseMinutes int
	Clock               func() time.Time
	// BindTest checks whether a port is free (default instance.BindTest).
	// Tests inject it to model a foreign listener deterministically.
	BindTest func(port int) error
}

// Recovery opens/recoveres the database, then serves the reconciled services.
// Reconcile is safe to call again (it re-runs the idempotent repair passes).
type Recovery struct {
	cfg RecoveryConfig

	store   *store.Store
	ports   *instance.PortManager
	lc      *instance.Lifecycle
	cleanup *instance.Cleanup
	sm      *sessions.SessionManager

	mu        sync.Mutex
	mode      Mode
	pending   bool // a recovery happened but its effects were not applied yet
	reported  bool
	reportID  string
	confirmed bool
	conflicts map[string][]PortConflict
	result    RecoveryResult
}

// NewRecovery validates the wiring; nothing is opened until Reconcile.
func NewRecovery(cfg RecoveryConfig) (*Recovery, error) {
	if cfg.DataRoot == "" {
		return nil, errors.New("recovery: data root required")
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	if cfg.PortPoolSize == 0 {
		cfg.PortPoolSize = 8
	}
	if cfg.SessionLeaseMinutes == 0 {
		cfg.SessionLeaseMinutes = 10
	}
	if cfg.BindTest == nil {
		cfg.BindTest = instance.BindTest
	}
	cfg.LifecycleConfig.DataRoot = cfg.DataRoot
	return &Recovery{
		cfg:       cfg,
		mode:      ModeNormal,
		conflicts: map[string][]PortConflict{},
		result:    emptyResult(ModeNormal),
	}, nil
}

func emptyResult(m Mode) RecoveryResult {
	return RecoveryResult{
		Mode:              m,
		Conflicts:         []PortConflict{},
		BlockedInstances:  []string{},
		SalvagedInstances: []string{},
		MissingDirs:       []string{},
		MissingReferences: []string{},
		OrphanDirs:        []string{},
		FailedOperations:  []string{},
		LostMirrorData:    []string{},
		Errors:            []string{},
	}
}

func (r *Recovery) dbPath() string {
	if r.cfg.DBPath != "" {
		return r.cfg.DBPath
	}
	return filepath.Join(r.cfg.DataRoot, "db.sqlite")
}

func (r *Recovery) now() time.Time { return r.cfg.Clock().UTC() }

// looksCorrupt decides whether an Open error is database damage (recovery is
// attempted) or something else such as a lock or a permission problem (which
// must never trigger a rebuild that discards data).
func looksCorrupt(err error) bool {
	if errors.Is(err, store.ErrNeedsRecovery) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, s := range []string{"not a database", "malformed", "disk image", "corrupt"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// openOrRecover opens the database and, when it is missing or corrupt,
// restores the newest verified backup, else rebuilds. It never returns an
// unverified database.
func (r *Recovery) openOrRecover() (*store.Store, Mode, string, error) {
	path := r.dbPath()
	st, err := store.Open(path)
	if err == nil {
		if ierr := st.IntegrityCheck(); ierr == nil {
			return st, ModeNormal, "", nil
		}
	} else if !looksCorrupt(err) {
		return nil, ModeNormal, "", err
	} else {
		st = store.OpenForRecovery(path)
	}

	rep, rerr := st.Recover()
	if rerr == nil {
		if ierr := st.IntegrityCheck(); ierr != nil {
			st.Close()
			return nil, ModeNormal, "", fmt.Errorf("restored database fails integrity_check: %w", ierr)
		}
		return st, ModeRecovered, rep.RestoredFrom, nil
	}
	st.Close()
	fresh, oerr := store.OpenRebuild(path)
	if oerr != nil {
		return nil, ModeNormal, "", oerr
	}
	// No query is served before integrity_check passes on the fresh DB too.
	if ierr := fresh.IntegrityCheck(); ierr != nil {
		fresh.Close()
		return nil, ModeNormal, "", ierr
	}
	return fresh, ModeRebuild, "", nil
}

// ensureServices builds the lifecycle/cleanup/session stack on the live DB and
// installs the start gate.
func (r *Recovery) ensureServices() error {
	if r.lc != nil {
		return nil
	}
	ports, err := instance.NewPorts(r.cfg.PortPoolSize)
	if err != nil {
		return err
	}
	db := r.store.DB()
	r.ports = ports
	r.lc = instance.NewLifecycle(db, ports, r.cfg.LifecycleConfig)
	cleanupCfg := r.cfg.CleanupConfig
	if cleanupCfg.Clock == nil {
		cleanupCfg.Clock = r.cfg.Clock
	}
	if r.cfg.CleanupPlayers != nil {
		cleanupCfg.Players = r.cfg.CleanupPlayers(r.lc)
	}
	r.cleanup = instance.NewCleanup(db, r.lc, cleanupCfg)
	r.sm = sessions.NewSessionManager(db, r.cfg.SessionLeaseMinutes)
	r.lc.SetStartGate(r.Gate)
	return nil
}

// Reconcile opens (or recovers) the database and repairs startup state.
func (r *Recovery) Reconcile(ctx context.Context) (RecoveryResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.store == nil {
		st, mode, restoredFrom, err := r.openOrRecover()
		if err != nil {
			return emptyResult(ModeNormal), err
		}
		r.store = st
		r.mode = mode
		r.pending = mode != ModeNormal
		r.result = emptyResult(mode)
		r.result.RestoredFrom = restoredFrom
	}
	if err := r.ensureServices(); err != nil {
		return r.result, err
	}

	if r.pending {
		r.pending = false
		ended := r.invalidateSessions(ctx)
		r.reconcileMirrors(ctx)
		r.reconcileOperations(ctx)
		r.reconcileProcesses(ctx)
		for _, s := range ended {
			if err := r.cleanup.ApplyForSession(ctx, s); err != nil {
				r.errf("cleanup session %s: %v", s.ID, err)
			}
		}
		r.rehydratePorts(ctx)
		r.writeReport(ctx)
	} else {
		r.reconcileOperations(ctx)
		r.reconcileProcesses(ctx)
		r.rehydratePorts(ctx)
	}
	return r.result, nil
}

func (r *Recovery) errf(format string, args ...any) {
	r.result.Errors = append(r.result.Errors, fmt.Sprintf(format, args...))
}

func (r *Recovery) addMissingDir(path string) {
	for _, p := range r.result.MissingDirs {
		if p == path {
			return
		}
	}
	r.result.MissingDirs = append(r.result.MissingDirs, path)
}

func (r *Recovery) addLostMirror(id, root string) {
	msg := fmt.Sprintf("instance %s: mirror unreadable at %s (baseline/artifact references lost)", id, root)
	for _, s := range r.result.LostMirrorData {
		if s == msg {
			return
		}
	}
	r.result.LostMirrorData = append(r.result.LostMirrorData, msg)
}

// ---------------------------------------------------------------------------
// Accessors

// Store is the opened (or recovered) database.
func (r *Recovery) Store() *store.Store { r.mu.Lock(); defer r.mu.Unlock(); return r.store }

// Lifecycle is the reconciled lifecycle (after Reconcile).
func (r *Recovery) Lifecycle() *instance.Lifecycle { r.mu.Lock(); defer r.mu.Unlock(); return r.lc }

// Cleanup is the cleanup applier (after Reconcile).
func (r *Recovery) Cleanup() *instance.Cleanup { r.mu.Lock(); defer r.mu.Unlock(); return r.cleanup }

// Sessions is the session manager (after Reconcile).
func (r *Recovery) Sessions() *sessions.SessionManager { r.mu.Lock(); defer r.mu.Unlock(); return r.sm }

// Ports is the port manager (after Reconcile).
func (r *Recovery) Ports() *instance.PortManager { r.mu.Lock(); defer r.mu.Unlock(); return r.ports }

// Mode is the current recovery mode.
func (r *Recovery) Mode() Mode { r.mu.Lock(); defer r.mu.Unlock(); return r.mode }

// Status is GET /recovery's body.
func (r *Recovery) Status() RecoveryResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.result
	out.Confirmed = r.confirmed
	out.Conflicts = append([]PortConflict{}, r.result.Conflicts...)
	out.BlockedInstances = append([]string{}, r.result.BlockedInstances...)
	return out
}

// Gate runs before every start: an unresolved port conflict is reported with
// its exact port, and an unconfirmed recovery blocks start entirely.
func (r *Recovery) Gate(instanceID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if cs := r.conflicts[instanceID]; len(cs) > 0 {
		return auth.Coded("PORT_UNAVAILABLE", "%s port %d for instance %s is held by another process",
			cs[0].Role, cs[0].Port, instanceID)
	}
	if r.mode != ModeNormal && !r.confirmed {
		return auth.Coded("RECOVERY_UNCONFIRMED",
			"state was recovered (%s): an admin must confirm before starting instances", r.mode)
	}
	return nil
}

// Confirm clears the RECOVERED gate. It refuses while any port conflict is
// still unresolved (a conflict that has since disappeared is cleared first).
func (r *Recovery) Confirm(ctx context.Context, cred auth.Credential) error {
	if cred.Class != "admin" {
		return auth.Coded("FORBIDDEN_SCOPE", "admin credential required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	for id, cs := range r.conflicts {
		var still []PortConflict
		for _, c := range cs {
			if r.cfg.BindTest(c.Port) != nil {
				still = append(still, c)
			}
		}
		if len(still) == 0 {
			delete(r.conflicts, id)
		} else {
			r.conflicts[id] = still
		}
	}
	if len(r.conflicts) > 0 {
		return auth.Coded("CONFLICT", "unresolved port conflicts block confirmation: %s",
			strings.Join(r.conflictInstances(), ", "))
	}
	r.refreshConflicts()
	r.confirmed = true
	if r.reportID != "" {
		if _, err := r.store.DB().ExecContext(ctx,
			`UPDATE recovery_reports SET confirmed_at = ? WHERE id = ?`,
			r.now().Format(tsLayout), r.reportID); err != nil {
			return err
		}
	}
	return nil
}

const tsLayout = "2006-01-02T15:04:05.000Z07:00"

func (r *Recovery) conflictInstances() []string {
	ids := make([]string, 0, len(r.conflicts))
	for id := range r.conflicts {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// refreshConflicts recomputes the flattened conflict list and blocked ids.
func (r *Recovery) refreshConflicts() {
	var all []PortConflict
	for _, id := range r.conflictInstances() {
		all = append(all, r.conflicts[id]...)
	}
	if all == nil {
		all = []PortConflict{}
	}
	r.result.Conflicts = all
	r.result.BlockedInstances = r.conflictInstances()
}

// ---------------------------------------------------------------------------
// Recovery passes

// invalidateSessions closes every open session (expired ones via ExpireSweep)
// and returns them so each one's cleanup policy can be applied.
func (r *Recovery) invalidateSessions(ctx context.Context) []sessions.Session {
	expired, err := r.sm.ExpireSweep()
	if err != nil {
		r.errf("expire sessions: %v", err)
	}
	rows, err := r.store.DB().QueryContext(ctx, `SELECT id, credential_id, COALESCE(external_id,''), owner, lease_expires_at
		FROM sessions WHERE closed_at IS NULL`)
	if err != nil {
		r.errf("list sessions: %v", err)
		return expired
	}
	var open []sessions.Session
	for rows.Next() {
		var s sessions.Session
		var lease string
		if err := rows.Scan(&s.ID, &s.CredentialID, &s.ExternalID, &s.Owner, &lease); err != nil {
			r.errf("scan session: %v", err)
			continue
		}
		s.LeaseExpiresAt, _ = time.Parse(tsLayout, lease)
		open = append(open, s)
	}
	rows.Close()
	for _, s := range open {
		if err := r.sm.Close(s.ID); err != nil {
			r.errf("close session %s: %v", s.ID, err)
		}
	}
	return append(expired, open...)
}

// reconcileMirrors makes instance.json agree with the DB and re-adds
// mirror-only instances after recovery (the DB wins for agreeing rows).
func (r *Recovery) reconcileMirrors(ctx context.Context) {
	root := filepath.Join(r.cfg.DataRoot, "instances")
	entries, _ := os.ReadDir(root)
	seen := map[string]bool{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(root, e.Name())
		m, err := instance.ReadMirror(dir)
		if err != nil {
			continue // a bare directory cannot be trusted into an instance row
		}
		if m.ID == "" {
			m.ID = e.Name()
		}
		if r.instanceExists(ctx, m.ID) {
			seen[m.ID] = true
			r.rewriteMirror(ctx, m.ID)
			continue
		}
		if m.State == instance.DELETED {
			continue
		}
		r.salvage(ctx, m, dir)
		seen[m.ID] = true
	}

	rows, err := r.store.DB().QueryContext(ctx, `SELECT id FROM instances WHERE state <> 'DELETED'`)
	if err != nil {
		r.errf("list instances for mirror rewrite: %v", err)
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		if !seen[id] {
			r.rewriteMirror(ctx, id)
		}
	}
}

func (r *Recovery) instanceExists(ctx context.Context, id string) bool {
	var one int
	err := r.store.DB().QueryRowContext(ctx, `SELECT 1 FROM instances WHERE id = ?`, id).Scan(&one)
	return err == nil
}

// salvage re-adds one mirror-only instance: the row, its ports (re-derived when
// the mirrored ones are taken) and its mirror-mark RECOVERED_REBUILD. Missing
// directories and baseline/artifact references are reported, never invented.
func (r *Recovery) salvage(ctx context.Context, m instance.Mirror, dir string) {
	id := m.ID
	state := m.State
	if state == "" {
		state = instance.STOPPED
	}
	category := m.Category
	if category == "" {
		category = instance.Temporary
	}
	owner := m.Owner
	if owner == "" {
		owner = "user"
	}
	instDir := m.Dir
	if instDir == "" {
		instDir = dir
	}
	if _, err := os.Stat(instDir); err != nil {
		r.addMissingDir(instDir)
	}
	r.checkReferences(m, instDir)

	tx, err := r.store.DB().BeginTx(ctx, nil)
	if err != nil {
		r.errf("salvage %s: %v", id, err)
		return
	}
	defer tx.Rollback()

	var expires, last any
	if !m.ExpiresAt.IsZero() {
		expires = m.ExpiresAt.UTC().Format(tsLayout)
	}
	if !m.LastActivity.IsZero() {
		last = m.LastActivity.UTC().Format(tsLayout)
	}
	terminal := m.TerminalIntent
	if terminal == "" {
		terminal = "none"
	}
	// Keep the mirror's ownership links when the referenced rows survived,
	// so the ended-session cleanup can still reach the re-added instance.
	var credID, sessID any
	if m.CredentialID != "" {
		var one int
		if tx.QueryRowContext(ctx, `SELECT 1 FROM credentials WHERE id = ?`, m.CredentialID).Scan(&one) == nil {
			credID = m.CredentialID
		}
	}
	if m.SessionID != "" {
		var one int
		if tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, m.SessionID).Scan(&one) == nil {
			sessID = m.SessionID
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO instances(id, state, category, owner, cleanup_policy,
			ttl_hours, expires_at, last_activity_at, heap_mb, dir, protected_persistent, terminal_intent,
			credential_id, session_id, recovered_mode)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		id, string(state), string(category), owner, string(m.CleanupPolicy), m.TTLHours, expires, last,
		m.HeapMB, instDir, m.ProtectedPersistent, terminal, credID, sessID, string(ModeRebuild)); err != nil {
		r.errf("salvage %s: insert instance: %v", id, err)
		return
	}
	if m.GamePort > 0 {
		var taken int
		err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM ports
			WHERE slot = ? OR game = ? OR devmcp = ? OR paperws = ?`,
			m.Slot, m.GamePort, m.DevMCPPort, m.PaperWSPort).Scan(&taken)
		if err == nil && taken == 0 {
			_, err = tx.ExecContext(ctx, `INSERT INTO ports(instance_id, slot, game, devmcp, paperws) VALUES (?,?,?,?,?)`,
				id, m.Slot, m.GamePort, m.DevMCPPort, m.PaperWSPort)
		} else {
			_, err = r.ports.AllocateTx(ctx, tx, id)
		}
	} else {
		_, err = r.ports.AllocateTx(ctx, tx, id)
	}
	if err != nil {
		// An instance without ports can never start cleanly: roll the row back
		// and report it as not salvaged instead of committing a half-fix.
		r.errf("salvage %s: not salvaged: ports: %v", id, err)
		return
	}
	if err := tx.Commit(); err != nil {
		r.errf("salvage %s: commit: %v", id, err)
		return
	}
	r.result.SalvagedInstances = append(r.result.SalvagedInstances, id)
	r.rewriteMirror(ctx, id)
}

func (r *Recovery) checkReferences(m instance.Mirror, instDir string) {
	if m.BaselineID != "" {
		if _, err := os.Stat(filepath.Join(r.cfg.DataRoot, "baselines", m.BaselineID)); err != nil {
			r.result.MissingReferences = append(r.result.MissingReferences,
				"baseline:"+m.BaselineID+" (instance "+m.ID+")")
		}
	}
	if m.ArtifactPath != "" {
		p := m.ArtifactPath
		if !filepath.IsAbs(p) {
			p = filepath.Join(instDir, p)
		}
		if _, err := os.Stat(p); err != nil {
			r.result.MissingReferences = append(r.result.MissingReferences,
				"artifact:"+m.ArtifactPath+" (instance "+m.ID+")")
		}
	}
}

// rewriteMirror writes instance.json from the authoritative DB row. The
// baseline/artifact references (which the DB does not hold yet) are carried
// over from the previous mirror.
func (r *Recovery) rewriteMirror(ctx context.Context, id string) {
	var state, category, owner, policy, dir, terminal, recovered string
	var expires, last, credential, session sql.NullString
	var ttl, heap, protected int
	err := r.store.DB().QueryRowContext(ctx, `SELECT state, category, owner, cleanup_policy, ttl_hours,
			expires_at, last_activity_at, dir, heap_mb, credential_id, session_id, protected_persistent,
			terminal_intent, recovered_mode FROM instances WHERE id = ?`, id).
		Scan(&state, &category, &owner, &policy, &ttl, &expires, &last, &dir, &heap,
			&credential, &session, &protected, &terminal, &recovered)
	if err != nil {
		return
	}
	root := instance.InstanceRoot(r.cfg.DataRoot, id, dir)
	if _, err := os.Stat(root); err != nil {
		// Never recreate an instance directory just to write its mirror: the
		// missing dir stays reported on every startup, and the old mirror's
		// references are explicitly marked lost instead of silently dropped.
		r.addMissingDir(root)
		r.addLostMirror(id, root)
		return
	}
	old, oldErr := instance.ReadMirror(root)
	if oldErr != nil && !os.IsNotExist(oldErr) {
		r.addLostMirror(id, root)
	}
	m := instance.Mirror{
		ID:                  id,
		State:               instance.State(state),
		Category:            instance.Category(category),
		Owner:               owner,
		CleanupPolicy:       instance.Policy(policy),
		TTLHours:            ttl,
		ExpiresAt:           parseTS(expires.String),
		LastActivity:        parseTS(last.String),
		Dir:                 dir,
		HeapMB:              heap,
		CredentialID:        credential.String,
		SessionID:           session.String,
		ProtectedPersistent: protected != 0,
		TerminalIntent:      terminal,
		RecoveredMode:       recovered,
		BaselineID:          old.BaselineID,
		ArtifactPath:        old.ArtifactPath,
		UpdatedAt:           r.now(),
	}
	_ = r.store.DB().QueryRowContext(ctx, `SELECT slot, game, devmcp, paperws FROM ports WHERE instance_id = ?`, id).
		Scan(&m.Slot, &m.GamePort, &m.DevMCPPort, &m.PaperWSPort)
	_ = instance.WriteMirror(root, m)
}

func parseTS(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, _ := time.Parse(tsLayout, s)
	return t
}

// reconcileOperations fails every interrupted operation with diagnostics, then
// repairs the instances they left behind and resumes persisted destroy intents.
func (r *Recovery) reconcileOperations(ctx context.Context) {
	db := r.store.DB()

	rows, err := db.QueryContext(ctx, `SELECT id, kind, instance_id, desired_terminal_action
		FROM operations WHERE state IN ('queued','running') ORDER BY created_at, rowid`)
	if err != nil {
		r.errf("list interrupted operations: %v", err)
		return
	}
	type interrupted struct{ id, kind, instanceID, intent string }
	var ops []interrupted
	for rows.Next() {
		var op interrupted
		if err := rows.Scan(&op.id, &op.kind, &op.instanceID, &op.intent); err == nil {
			ops = append(ops, op)
		}
	}
	rows.Close()
	for _, op := range ops {
		var instState string
		_ = db.QueryRowContext(ctx, `SELECT state FROM instances WHERE id = ?`, op.instanceID).Scan(&instState)
		oe := instance.OpError{
			Code:        "daemon_restarted",
			Message:     "operation interrupted by daemon restart",
			Retryable:   true,
			Diagnostics: fmt.Sprintf("kind=%s instance=%s state=%s intent=%s", op.kind, op.instanceID, instState, op.intent),
		}
		b, _ := json.Marshal(oe)
		if _, err := db.ExecContext(ctx, `UPDATE operations SET state = 'failed', error_json = ?, updated_at = ? WHERE id = ?`,
			string(b), r.now().Format(tsLayout), op.id); err != nil {
			r.errf("fail operation %s: %v", op.id, err)
			continue
		}
		r.result.FailedOperations = append(r.result.FailedOperations, op.id)
	}

	rows, err = db.QueryContext(ctx, `SELECT id, state, terminal_intent, dir FROM instances WHERE state <> 'DELETED'`)
	if err != nil {
		r.errf("list instances for reconciliation: %v", err)
		return
	}
	type instRow struct {
		id, state, terminal, dir string
	}
	var insts []instRow
	for rows.Next() {
		var inst instRow
		if err := rows.Scan(&inst.id, &inst.state, &inst.terminal, &inst.dir); err == nil {
			insts = append(insts, inst)
		}
	}
	rows.Close()
	for _, inst := range insts {
		switch instance.State(inst.state) {
		case instance.PROVISIONING:
			// The provisioning flow never finished: fail it and release the
			// quota it was holding (a crashed create otherwise leaks its slot
			// and RAM/disk reservation until an explicit destroy, #42).
			r.markInstance(ctx, inst.id, instance.FAILED, "daemon_restarted")
			if err := r.releaseQuotaFor(ctx, inst.id); err != nil {
				r.errf("release quota for failed provisioning %s: %v", inst.id, err)
			}
			r.result.OrphanDirs = append(r.result.OrphanDirs,
				instance.InstanceRoot(r.cfg.DataRoot, inst.id, inst.dir))
		case instance.CLEANUP:
			if inst.terminal != "destroy" {
				r.markInstance(ctx, inst.id, instance.CLEANUP_FAILED, "daemon_restarted")
			}
		}
	}

	// A persisted destroy intent resumes through the P1.5 path (never a
	// silent STOPPED orphan, never a second destroy operation).
	tx := auth.WithInternalPrincipal(ctx, "startup-recovery")
	rows, err = db.QueryContext(ctx, `SELECT id FROM instances WHERE terminal_intent = 'destroy' AND state <> 'DELETED' ORDER BY created_at, id`)
	if err != nil {
		r.errf("list destroy intents: %v", err)
		return
	}
	var resumeIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err == nil {
			resumeIDs = append(resumeIDs, id)
		}
	}
	rows.Close()
	for _, id := range resumeIDs {
		if _, err := r.lc.ResumeDestroy(tx, id); err != nil {
			r.errf("resume destroy %s: %v", id, err)
		}
	}
}

// reconcileProcesses marks instances whose supervised process died with the
// daemon. A tracked handle is consulted via the job's process list; an empty
// job means the process is gone.
func (r *Recovery) reconcileProcesses(ctx context.Context) {
	rows, err := r.store.DB().QueryContext(ctx, `SELECT id, state FROM instances WHERE state IN ('READY','STARTING','STOPPING')`)
	if err != nil {
		r.errf("list live-state instances: %v", err)
		return
	}
	type row struct{ id, state string }
	var live []row
	for rows.Next() {
		var x row
		if err := rows.Scan(&x.id, &x.state); err == nil {
			live = append(live, x)
		}
	}
	rows.Close()
	for _, x := range live {
		dead := false
		proc, ok := r.lc.Process(x.id)
		switch {
		case !ok:
			dead = true
		case x.state == string(instance.STOPPING):
			// A tracked handle keeps a stop retryable; otherwise there is no
			// process left to wait for.
			dead = false
		default:
			if jp, ok := proc.(interface{ JobPIDs() ([]uint32, error) }); ok {
				if pids, err := jp.JobPIDs(); err == nil && len(pids) == 0 {
					dead = true
				}
			}
		}
		if dead {
			r.markInstance(ctx, x.id, instance.FAILED, "daemon_restarted")
		}
	}
}

func (r *Recovery) markInstance(ctx context.Context, id string, state instance.State, reason string) {
	if _, err := r.store.DB().ExecContext(ctx,
		`UPDATE instances SET state = ?, failure_reason = ?, updated_at = ? WHERE id = ?`,
		string(state), reason, r.now().Format(tsLayout), id); err != nil {
		r.errf("mark instance %s %s: %v", id, state, err)
	}
}

// releaseQuotaFor frees the port slot and marks the instance's reservation
// released through the lifecycle's idempotent helper (#42).
func (r *Recovery) releaseQuotaFor(ctx context.Context, id string) error {
	return r.lc.ReleaseQuota(ctx, id)
}

// rehydratePorts re-bind-tests every reserved port. A held port becomes a
// reported conflict for its exact instance.
func (r *Recovery) rehydratePorts(ctx context.Context) {
	rows, err := r.store.DB().QueryContext(ctx, `SELECT instance_id, slot, game, devmcp, paperws FROM ports ORDER BY slot`)
	if err != nil {
		r.errf("list ports: %v", err)
		return
	}
	type pr struct {
		id string
		s  instance.Slot
	}
	var reservations []pr
	for rows.Next() {
		var p pr
		if err := rows.Scan(&p.id, &p.s.Index, &p.s.Game, &p.s.DevMCP, &p.s.PaperWS); err == nil {
			p.s.InstanceID = p.id
			reservations = append(reservations, p)
		}
	}
	rows.Close()

	r.conflicts = map[string][]PortConflict{}
	for _, p := range reservations {
		for _, pp := range []struct {
			port int
			role string
		}{{p.s.Game, "game"}, {p.s.DevMCP, "DeveloperMCP"}, {p.s.PaperWS, "PaperWS"}} {
			if r.cfg.BindTest(pp.port) != nil {
				r.conflicts[p.id] = append(r.conflicts[p.id],
					PortConflict{InstanceID: p.id, Port: pp.port, Role: pp.role})
			}
		}
	}
	r.refreshConflicts()
}

// writeReport persists the durable recovery report: JSON in the data root plus
// a recovery_reports row that GET /recovery and the UI dialog read.
func (r *Recovery) writeReport(ctx context.Context) {
	if r.reported || r.mode == ModeNormal {
		return
	}
	r.reported = true
	ts := r.now()
	path := filepath.Join(r.cfg.DataRoot, "recovery-report-"+ts.Format("20060102T150405Z")+".json")
	r.result.ReportPath = path
	b, err := json.MarshalIndent(r.result, "", "  ")
	if err != nil {
		r.errf("marshal recovery report: %v", err)
		return
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		r.errf("write recovery report %s: %v", path, err)
		return
	}
	id := fmt.Sprintf("rr-%d", ts.UnixNano())
	conflicts, _ := json.Marshal(r.result.Conflicts)
	blocked, _ := json.Marshal(r.result.BlockedInstances)
	salvaged, _ := json.Marshal(r.result.SalvagedInstances)
	_, err = r.store.DB().ExecContext(ctx, `INSERT INTO recovery_reports(id, mode, report_path, restored_from,
			conflicts_json, blocked_instances_json, salvaged_instances_json, created_at)
		VALUES (?,?,?,?,?,?,?,?)`,
		id, string(r.mode), path, r.result.RestoredFrom, string(conflicts), string(blocked), string(salvaged),
		ts.Format(tsLayout))
	if err != nil {
		r.errf("persist recovery report: %v", err)
		return
	}
	r.reportID = id
}
