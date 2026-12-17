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

// DeleteOld is the operator-driven S10: it deletes the legacy server folder
// with SafeDeleteTree, confined to the trusted parent, only after the saga's
// S9 chat-bridge switch is complete and verified and --confirm is given. The
// confirmed deletion is the irreversible boundary; it can never run twice.
func (m *Migrator) DeleteOld(ctx context.Context, confirm bool) error {
	if m.cfg.DB == nil {
		return auth.Coded("INVALID_STATE", "migration: database is required")
	}
	ctx = auth.WithInternalPrincipal(ctx, "migration")
	s := NewSaga(SagaConfig{DB: m.cfg.DB, OldRoot: m.cfg.OldServerDir})

	r, err := s.latestRow(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return auth.Coded("INVALID_STATE", "migration: no cutover saga to delete from")
	}
	if err != nil {
		return err
	}
	if r.DeleteCommittedAt != "" {
		return ErrIrreversible
	}
	if r.Direction != dirForward || !r.bridgeVerified() {
		return auth.Coded("INVALID_STATE", "migration: the chat-bridge switch (S9) is not complete and verified")
	}
	// The confirmation is the saga's recorded one (A3), re-affirmed by the
	// operator; there is no indefinite holding state.
	if !confirm || !r.ConfirmDelete {
		return ErrConfirmRequired
	}

	// Durable intent before touching the folder: once deletion may have begun
	// there is nothing to roll back to.
	if err := s.setDeleteStarted(ctx, r); err != nil {
		return err
	}
	if err := s.record(ctx, m.cfg.DB, r, StepDeleteOld, "before", journalDetail(r, "manual delete-old confirmed")); err != nil {
		return err
	}
	for _, line := range launcherEvidence(m.cfg.OldServerDir) {
		if err := s.record(ctx, m.cfg.DB, r, StepDeleteOld, "before", line); err != nil {
			return err
		}
	}
	if err := fsutil.SafeDeleteTree(m.cfg.OldServerParent, m.cfg.OldServerDir); err != nil {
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
