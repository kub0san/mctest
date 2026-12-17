package migration

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"

	"mctest/internal/daemon/auth"
	"mctest/internal/fsutil"
)

// The launcher family retired with the old folder (§18 step 9). The explicit
// names are always reported (present or absent); the globs report every
// matching sibling script.
var (
	retiredLaunchers = []string{"TestServer.ps1", "TestServerWorktree.ps1"}
	retiredGlobs     = []string{"start-*.cmd", "stop-*.cmd"}
)

// DeleteOld is the operator-driven S10: it deletes the saga's recorded old
// folder with SafeDeleteTree, confined to the fixed trusted parent, only after
// the saga's S9 chat-bridge switch is complete and verified and --confirm is
// given. The confirmed deletion is the irreversible boundary; it can never run
// twice.
func (m *Migrator) DeleteOld(ctx context.Context, confirm bool) error {
	ctx = auth.WithInternalPrincipal(ctx, "migration")
	s, r, err := m.latestSaga(ctx)
	if err != nil {
		return err
	}
	if r.DeleteCommittedAt != "" {
		return ErrIrreversible
	}
	if err := m.checkDeleteGates(r, confirm); err != nil {
		return err
	}
	// The row is authoritative: a flag that disagrees with it is refused
	// instead of deleting whatever the flag points at.
	if !samePath(r.OldRoot, m.cfg.OldServerDir) {
		return auth.Coded("INVALID_STATE",
			"migration: the configured old server dir %s disagrees with the saga's recorded old_root %s",
			m.cfg.OldServerDir, r.OldRoot)
	}
	if err := m.checkDeleteTarget(r); err != nil {
		return err
	}
	if err := s.setDeleteStarted(ctx, r); err != nil {
		return err
	}
	if err := m.deleteOldFolder(ctx, s, r); err != nil {
		return err
	}
	// The irreversible boundary is durable before the saga is marked done.
	if err := s.setDeleteCommitted(ctx, r); err != nil {
		return err
	}
	if err := s.completeStep(ctx, r, StepDeleteOld); err != nil {
		return err
	}
	return s.markState(ctx, r, sagaDone)
}

// OldFolder returns the saga's S10 deleter. It delegates to the same deletion
// implementation as the manual path, so there is never a second S10.
func (m *Migrator) OldFolder() OldFolderDeleter { return oldFolderDeleter{m: m} }

type oldFolderDeleter struct{ m *Migrator }

// DeleteOld satisfies OldFolderDeleter. The saga owns the S10 bookkeeping
// (started/committed); this only performs the shared, evidence-recording
// deletion.
func (d oldFolderDeleter) DeleteOld(ctx context.Context, root string) error {
	ctx = auth.WithInternalPrincipal(ctx, "migration")
	s, r, err := d.m.latestSaga(ctx)
	if err != nil {
		return err
	}
	if r.DeleteCommittedAt != "" {
		// A crash after the boundary: completing the step is all that is left.
		return nil
	}
	if !samePath(root, r.OldRoot) {
		return auth.Coded("INVALID_STATE",
			"migration: the saga requested %s but recorded old_root %s", root, r.OldRoot)
	}
	if err := d.m.checkDeleteGates(r, true); err != nil {
		return err
	}
	if err := d.m.checkDeleteTarget(r); err != nil {
		return err
	}
	return d.m.deleteOldFolder(ctx, s, r)
}

// latestSaga loads the newest saga row (any state).
func (m *Migrator) latestSaga(ctx context.Context) (*Saga, *sagaRow, error) {
	if m.cfg.DB == nil {
		return nil, nil, auth.Coded("INVALID_STATE", "migration: database is required")
	}
	s := NewSaga(SagaConfig{DB: m.cfg.DB})
	r, err := s.latestRow(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, auth.Coded("INVALID_STATE", "migration: no cutover saga to delete from")
	}
	if err != nil {
		return nil, nil, err
	}
	return s, r, nil
}

// checkDeleteGates requires S9 to be complete with a verified bridge result,
// and the confirmation to be both given now and recorded by the saga (A3).
func (m *Migrator) checkDeleteGates(r *sagaRow, confirm bool) error {
	if r.Direction != dirForward || !r.bridgeVerified() {
		return auth.Coded("INVALID_STATE", "migration: the chat-bridge switch (S9) is not complete and verified")
	}
	if !confirm || !r.ConfirmDelete {
		return ErrConfirmRequired
	}
	return nil
}

// checkDeleteTarget refuses a missing folder: SafeDeleteTree treats it as
// success, and committing that would record a deletion that never happened.
// An already-started delete may finish, since the folder can be gone because
// the previous attempt removed it.
func (m *Migrator) checkDeleteTarget(r *sagaRow) error {
	if _, err := os.Stat(r.OldRoot); err != nil {
		if errors.Is(err, os.ErrNotExist) && r.DeleteStartedAt != "" {
			return nil
		}
		return auth.Coded("INVALID_STATE", "migration: old server folder %s cannot be deleted: %v", r.OldRoot, err)
	}
	return nil
}

// deleteOldFolder is the one irreversible deletion: report the launcher family,
// then remove the folder through SafeDeleteTree inside the trusted parent.
func (m *Migrator) deleteOldFolder(ctx context.Context, s *Saga, r *sagaRow) error {
	if err := s.record(ctx, s.cfg.DB, r, StepDeleteOld, "before", journalDetail(r, "old folder deletion confirmed")); err != nil {
		return err
	}
	for _, line := range launcherEvidence(r.OldRoot) {
		if err := s.record(ctx, s.cfg.DB, r, StepDeleteOld, "before", line); err != nil {
			return err
		}
	}
	return fsutil.SafeDeleteTree(m.cfg.OldServerParent, r.OldRoot)
}

// bridgeVerified reports that S9 completed with a verified bridge switch.
func (r *sagaRow) bridgeVerified() bool {
	if stepIndex(r.Step) < stepIndex(StepChatBridge) {
		return false
	}
	var res BridgeSwitchResult
	return json.Unmarshal([]byte(r.BridgeResultJSON), &res) == nil && res.Verified
}

// launcherEvidence reports every launcher family file as retired, and every
// missing explicit launcher or empty family as absent: nothing is silently
// skipped.
func launcherEvidence(target string) []string {
	var out []string
	for _, name := range retiredLaunchers {
		path := filepath.Join(target, name)
		if _, err := os.Lstat(path); err == nil {
			out = append(out, "retired: "+path)
		} else {
			out = append(out, "absent: "+path)
		}
	}
	for _, pattern := range retiredGlobs {
		matches, err := filepath.Glob(filepath.Join(target, pattern))
		if err != nil || len(matches) == 0 {
			out = append(out, "absent: "+pattern)
			continue
		}
		sort.Strings(matches)
		for _, match := range matches {
			out = append(out, "retired: "+match)
		}
	}
	return out
}
