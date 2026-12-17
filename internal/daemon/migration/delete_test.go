package migration

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mctest/internal/daemon/auth"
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
