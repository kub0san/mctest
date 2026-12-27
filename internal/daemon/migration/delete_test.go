package migration

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mctest/internal/daemon/auth"
	"mctest/internal/fsutil"
)

// deleteEnv is a temp mirror of the trusted parent C:\Tools: the target folder
// and a sibling "...-old" fixture that must survive every deletion.
type deleteEnv struct {
	db      *sql.DB
	parent  string
	target  string
	sibling string
}

func newDeleteEnv(t *testing.T) *deleteEnv {
	t.Helper()
	db, _ := newTestDB(t)
	parent := t.TempDir()
	e := &deleteEnv{
		db:      db,
		parent:  parent,
		target:  filepath.Join(parent, "global-test-server-26.3"),
		sibling: filepath.Join(parent, "global-test-server-26.3-old"),
	}
	for _, d := range []string{e.target, e.sibling} {
		if err := os.MkdirAll(filepath.Join(d, "plugins"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(e.target, "server.jar"), []byte("jar"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.sibling, "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *deleteEnv) migrator() *Migrator {
	return New(Config{DB: e.db, OldServerDir: e.target, OldServerParent: e.parent})
}

// seedSaga records one cutover saga at the given step with a bridge result.
func (e *deleteEnv) seedSaga(t *testing.T, step Step, bridge string, confirm bool) {
	t.Helper()
	mustExec(t, e.db, `INSERT INTO migration_saga(id, state, step, direction, gates_ok,
			confirm_delete, old_root, bridge_result_json, old_stopped_at)
		VALUES ('s1','running',?, 'forward', 1, ?, ?, ?, '2026-12-17T00:00:00.000Z')`,
		string(step), boolInt(confirm), e.target, bridge)
}

func verifiedBridge() string {
	return `{"inbox_path":"C:\\inbox\\qcart-inbox.jsonl","verified":true}`
}

func (e *deleteEnv) committed(t *testing.T) string {
	t.Helper()
	var at sql.NullString
	if err := e.db.QueryRow(`SELECT delete_committed_at FROM migration_saga WHERE id = 's1'`).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at.String
}

func (e *deleteEnv) started(t *testing.T) string {
	t.Helper()
	var at sql.NullString
	if err := e.db.QueryRow(`SELECT delete_started_at FROM migration_saga WHERE id = 's1'`).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at.String
}

func (e *deleteEnv) exists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Stat(path)
	return err == nil
}

func (e *deleteEnv) journalDetails(t *testing.T) []string {
	t.Helper()
	rows, err := e.db.Query(`SELECT detail FROM migration_journal WHERE step = 'S10' ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

func TestDeleteRequiresConfirmAndGates(t *testing.T) {
	ctx := context.Background()

	t.Run("refuses before S9", func(t *testing.T) {
		e := newDeleteEnv(t)
		e.seedSaga(t, StepFinalSmoke, verifiedBridge(), true)
		err := e.migrator().DeleteOld(ctx, true)
		if auth.CodeOf(err) != "INVALID_STATE" {
			t.Fatalf("err = %v, want INVALID_STATE", err)
		}
		if !e.exists(t, e.target) {
			t.Fatal("target was deleted before S9")
		}
		if e.committed(t) != "" {
			t.Fatal("delete_committed_at persisted before S9")
		}
	})

	t.Run("refuses an unverified bridge", func(t *testing.T) {
		e := newDeleteEnv(t)
		e.seedSaga(t, StepChatBridge, `{"inbox_path":"x","verified":false}`, true)
		err := e.migrator().DeleteOld(ctx, true)
		if auth.CodeOf(err) != "INVALID_STATE" {
			t.Fatalf("err = %v, want INVALID_STATE", err)
		}
		if !e.exists(t, e.target) {
			t.Fatal("target was deleted with an unverified bridge")
		}
	})

	t.Run("refuses without confirm", func(t *testing.T) {
		e := newDeleteEnv(t)
		e.seedSaga(t, StepChatBridge, verifiedBridge(), true)
		err := e.migrator().DeleteOld(ctx, false)
		if !errors.Is(err, ErrConfirmRequired) {
			t.Fatalf("err = %v, want ErrConfirmRequired", err)
		}
		if !e.exists(t, e.target) {
			t.Fatal("target was deleted without --confirm")
		}
		if e.committed(t) != "" {
			t.Fatal("delete_committed_at persisted without --confirm")
		}
	})

	t.Run("refuses when the saga did not record confirm", func(t *testing.T) {
		e := newDeleteEnv(t)
		e.seedSaga(t, StepChatBridge, verifiedBridge(), false)
		if err := e.migrator().DeleteOld(ctx, true); !errors.Is(err, ErrConfirmRequired) {
			t.Fatalf("err = %v, want ErrConfirmRequired", err)
		}
		if !e.exists(t, e.target) {
			t.Fatal("target was deleted without the saga's recorded confirmation")
		}
	})

	t.Run("deletes the target and keeps the sibling", func(t *testing.T) {
		e := newDeleteEnv(t)
		e.seedSaga(t, StepChatBridge, verifiedBridge(), true)
		if err := e.migrator().DeleteOld(ctx, true); err != nil {
			t.Fatalf("delete old: %v", err)
		}
		if e.exists(t, e.target) {
			t.Fatal("target still exists after the confirmed delete")
		}
		if !e.exists(t, filepath.Join(e.sibling, "keep.txt")) {
			t.Fatal("the sibling ...-old fixture was touched")
		}
		if e.committed(t) == "" {
			t.Fatal("delete_committed_at was not persisted")
		}

		// The irreversible boundary: a second call never deletes again.
		if err := e.migrator().DeleteOld(ctx, true); !errors.Is(err, ErrIrreversible) {
			t.Fatalf("second call err = %v, want ErrIrreversible", err)
		}
		if !e.exists(t, filepath.Join(e.sibling, "keep.txt")) {
			t.Fatal("the sibling was touched by the second call")
		}
	})
}

func TestDeleteRefusesEscapingTarget(t *testing.T) {
	e := newDeleteEnv(t)
	e.seedSaga(t, StepChatBridge, verifiedBridge(), true)
	m := New(Config{DB: e.db, OldServerDir: e.target, OldServerParent: e.sibling})
	err := m.DeleteOld(context.Background(), true)
	if err == nil || !strings.Contains(err.Error(), "PATH_ESCAPE") {
		t.Fatalf("err = %v, want PATH_ESCAPE", err)
	}
	if !e.exists(t, e.target) {
		t.Fatal("target was deleted outside the trusted parent")
	}
	if e.committed(t) != "" {
		t.Fatal("delete_committed_at persisted after a refused deletion")
	}
}

// TestDeleteRefusesFlagMismatch: the saga's recorded old_root is authoritative;
// a typo'd flag must never delete the flag path.
func TestDeleteRefusesFlagMismatch(t *testing.T) {
	e := newDeleteEnv(t)
	typo := filepath.Join(e.parent, "global-test-server-typo")
	if err := os.MkdirAll(typo, 0o755); err != nil {
		t.Fatal(err)
	}
	e.seedSaga(t, StepChatBridge, verifiedBridge(), true)
	m := New(Config{DB: e.db, OldServerDir: typo, OldServerParent: e.parent})
	err := m.DeleteOld(context.Background(), true)
	if err == nil {
		t.Fatal("a flag that disagrees with the saga's old_root was accepted")
	}
	if !e.exists(t, e.target) {
		t.Fatal("the saga's recorded old_root was deleted")
	}
	if !e.exists(t, typo) {
		t.Fatal("the typo'd flag path was deleted")
	}
	if e.committed(t) != "" {
		t.Fatal("delete_committed_at persisted after a refused deletion")
	}
}

// TestDeleteRefusesMissingTarget: SafeDeleteTree treats a missing folder as
// success, so it must be refused before anything is committed.
func TestDeleteRefusesMissingTarget(t *testing.T) {
	e := newDeleteEnv(t)
	e.seedSaga(t, StepChatBridge, verifiedBridge(), true)
	if err := os.RemoveAll(e.target); err != nil {
		t.Fatal(err)
	}
	err := e.migrator().DeleteOld(context.Background(), true)
	if err == nil {
		t.Fatal("a missing target was accepted")
	}
	if e.started(t) != "" || e.committed(t) != "" {
		t.Fatalf("recorded a deletion that never happened: started=%q committed=%q", e.started(t), e.committed(t))
	}
}

// TestDeleteTrustedParentIsFixed: the trusted parent is C:\Tools, never
// derived from the target.
func TestDeleteTrustedParentIsFixed(t *testing.T) {
	e := newDeleteEnv(t)
	m := New(Config{DB: e.db, OldServerDir: e.target})
	if m.cfg.OldServerParent != DefaultOldServerParent {
		t.Fatalf("trusted parent = %q, want the fixed %q", m.cfg.OldServerParent, DefaultOldServerParent)
	}
}

// TestSagaDeleteUsesConfirmedPath: the saga's S10 delegates to the same
// implementation - S9-verified, confirmed and launcher-evidence-recording.
func TestDeleteSagaUsesConfirmedPath(t *testing.T) {
	e := newDeleteEnv(t)
	if err := os.WriteFile(filepath.Join(e.target, "TestServer.ps1"), []byte("launcher"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.seedSaga(t, StepChatBridge, verifiedBridge(), true)
	m := New(Config{DB: e.db, OldServerDir: e.target, OldServerParent: e.parent})
	s := NewSaga(SagaConfig{DB: e.db, Deleter: m.OldFolder()})
	if err := s.Resume(context.Background()); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if e.exists(t, e.target) {
		t.Fatal("the saga-driven delete did not remove the target")
	}
	details := strings.Join(e.journalDetails(t), "\n")
	if !strings.Contains(details, "retired: "+filepath.Join(e.target, "TestServer.ps1")) {
		t.Errorf("the saga-driven delete did not report the retired launcher:\n%s", details)
	}
	if e.committed(t) == "" {
		t.Fatal("the saga-driven delete did not persist delete_committed_at")
	}
}

// TestSagaDeleteWithoutDeleterDoesNotPanic: a nil Deleter is an error, never a
// nil dereference.
func TestDeleteSagaWithoutDeleterDoesNotPanic(t *testing.T) {
	e := newDeleteEnv(t)
	e.seedSaga(t, StepChatBridge, verifiedBridge(), true)
	s := NewSaga(SagaConfig{DB: e.db})
	if err := s.Resume(context.Background()); err == nil {
		t.Fatal("want an error for a saga with no deleter")
	}
	if !e.exists(t, e.target) {
		t.Fatal("target was deleted without a deleter")
	}
}

func TestDeleteReportsRetiredLaunchers(t *testing.T) {
	ctx := context.Background()

	t.Run("present launchers are reported as retired", func(t *testing.T) {
		e := newDeleteEnv(t)
		for _, name := range []string{"TestServer.ps1", "TestServerWorktree.ps1", "start-server.cmd", "start-issue4-smoke.cmd"} {
			if err := os.WriteFile(filepath.Join(e.target, name), []byte("launcher"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		e.seedSaga(t, StepChatBridge, verifiedBridge(), true)
		if err := e.migrator().DeleteOld(ctx, true); err != nil {
			t.Fatalf("delete old: %v", err)
		}
		details := strings.Join(e.journalDetails(t), "\n")
		for _, name := range []string{"TestServer.ps1", "TestServerWorktree.ps1", "start-server.cmd", "start-issue4-smoke.cmd"} {
			want := "retired: " + filepath.Join(e.target, name)
			if !strings.Contains(details, want) {
				t.Errorf("journal does not report %q:\n%s", want, details)
			}
		}
	})

	t.Run("missing launchers are reported as absent", func(t *testing.T) {
		e := newDeleteEnv(t)
		e.seedSaga(t, StepChatBridge, verifiedBridge(), true)
		if err := e.migrator().DeleteOld(ctx, true); err != nil {
			t.Fatalf("delete old: %v", err)
		}
		details := strings.Join(e.journalDetails(t), "\n")
		for _, want := range []string{
			"absent: " + filepath.Join(e.target, "TestServer.ps1"),
			"absent: " + filepath.Join(e.target, "TestServerWorktree.ps1"),
			"absent: start-*.cmd",
		} {
			if !strings.Contains(details, want) {
				t.Errorf("journal does not report %q:\n%s", want, details)
			}
		}
	})
}

// TestDeleteEscapingTargetDoesNotSetDeleteStarted (#47): a containment refusal
// happens before the irreversible marker is written, so rollback stays
// available.
func TestDeleteEscapingTargetDoesNotSetDeleteStarted(t *testing.T) {
	e := newDeleteEnv(t)
	e.seedSaga(t, StepChatBridge, verifiedBridge(), true)
	m := New(Config{DB: e.db, OldServerDir: e.target, OldServerParent: e.sibling})
	err := m.DeleteOld(context.Background(), true)
	if err == nil || !strings.Contains(err.Error(), "PATH_ESCAPE") {
		t.Fatalf("err = %v, want PATH_ESCAPE", err)
	}
	if e.started(t) != "" || e.committed(t) != "" {
		t.Fatalf("a refused delete left the irreversible marker: started=%q committed=%q", e.started(t), e.committed(t))
	}
	if !e.exists(t, e.target) {
		t.Fatal("target was deleted outside the trusted parent")
	}
}

// TestSagaDeleteEscapingTargetDoesNotSetDeleteStarted (#47): the saga-driven
// S10 runs the same containment preflight before setDeleteStarted.
func TestSagaDeleteEscapingTargetDoesNotSetDeleteStarted(t *testing.T) {
	e := newDeleteEnv(t)
	e.seedSaga(t, StepChatBridge, verifiedBridge(), true)
	m := New(Config{DB: e.db, OldServerDir: e.target, OldServerParent: e.sibling})
	s := NewSaga(SagaConfig{DB: e.db, Deleter: m.OldFolder()})
	err := s.Resume(context.Background())
	if err == nil || !strings.Contains(err.Error(), "PATH_ESCAPE") {
		t.Fatalf("resume err = %v, want PATH_ESCAPE", err)
	}
	if e.started(t) != "" || e.committed(t) != "" {
		t.Fatalf("a refused delete left the irreversible marker: started=%q committed=%q", e.started(t), e.committed(t))
	}
	if !e.exists(t, e.target) {
		t.Fatal("target was deleted outside the trusted parent")
	}
}

type refusingDeleter struct{ err error }

func (d refusingDeleter) DeleteOld(ctx context.Context, root string) error { return d.err }

// TestSagaDeleteRefusedBeforeTouchingClearsMarker (#47): a deleter failure
// that removed zero entries clears delete_started_at, while a partial delete
// that did remove entries keeps the irreversible marker.
func TestSagaDeleteRefusedBeforeTouchingClearsMarker(t *testing.T) {
	ctx := context.Background()

	t.Run("zero entries deleted clears marker", func(t *testing.T) {
		e := newDeleteEnv(t)
		e.seedSaga(t, StepChatBridge, verifiedBridge(), true)
		derr := &fsutil.PartialDeleteError{Remaining: []string{e.target}, Err: errors.New("access denied")}
		s := NewSaga(SagaConfig{DB: e.db, Deleter: refusingDeleter{err: derr}})
		if err := s.Resume(ctx); err == nil {
			t.Fatal("want an error from the refusing deleter")
		}
		if e.started(t) != "" || e.committed(t) != "" {
			t.Fatalf("a delete that touched nothing left the marker: started=%q committed=%q", e.started(t), e.committed(t))
		}
	})

	t.Run("partial delete with entries keeps marker", func(t *testing.T) {
		e := newDeleteEnv(t)
		e.seedSaga(t, StepChatBridge, verifiedBridge(), true)
		derr := &fsutil.PartialDeleteError{
			Deleted:   []string{filepath.Join(e.target, "server.jar")},
			Remaining: []string{e.target},
			Err:       errors.New("locked"),
		}
		s := NewSaga(SagaConfig{DB: e.db, Deleter: refusingDeleter{err: derr}})
		if err := s.Resume(ctx); err == nil {
			t.Fatal("want an error from the partial deleter")
		}
		if e.started(t) == "" {
			t.Fatal("a partial delete lost delete_started_at")
		}
		if e.committed(t) != "" {
			t.Fatal("a partial delete committed")
		}
	})
}

func TestDeleteRefusedBeforeTouching(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"path escape", errors.New("PATH_ESCAPE: outside root"), true},
		{"wrapped path escape", fmt.Errorf("delete: %w", errors.New("PATH_ESCAPE: outside root")), false},
		{"zero-entry partial", &fsutil.PartialDeleteError{Remaining: []string{"a"}}, true},
		{"non-empty partial", &fsutil.PartialDeleteError{Deleted: []string{"a"}, Remaining: []string{"b"}}, false},
		{"other error", errors.New("boom"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := deleteRefusedBeforeTouching(tc.err); got != tc.want {
				t.Fatalf("deleteRefusedBeforeTouching(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
