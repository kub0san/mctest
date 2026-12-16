package sessions_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"mctest/internal/daemon/auth"
	"mctest/internal/daemon/sessions"
	"mctest/internal/instance"
	"mctest/internal/store"
)

func newDB(t *testing.T) *sql.DB {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s.DB()
}

func seedInstance(t *testing.T, db *sql.DB, id, state, owner, policy, dir, sessionID string) {
	t.Helper()
	var sess any
	if sessionID != "" {
		sess = sessionID
	}
	if _, err := db.Exec(`INSERT INTO instances(id, state, category, owner, cleanup_policy, session_id, heap_mb, dir)
		VALUES (?,?,?,?,?,?,?,?)`, id, state, "temporary", owner, policy, sess, 1024, dir); err != nil {
		t.Fatalf("seed instance %s: %v", id, err)
	}
}

func instanceState(t *testing.T, db *sql.DB, id string) string {
	t.Helper()
	var s string
	if err := db.QueryRow(`SELECT state FROM instances WHERE id=?`, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func destroyOps(t *testing.T, db *sql.DB, id string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM operations WHERE instance_id=? AND kind='destroy'`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func newCleanup(t *testing.T, db *sql.DB) *instance.Cleanup {
	t.Helper()
	pm, err := instance.NewPorts(8)
	if err != nil {
		t.Fatal(err)
	}
	lc := instance.NewLifecycle(db, pm, instance.LifecycleConfig{})
	return instance.NewCleanup(db, lc, instance.CleanupConfig{
		Players: func(string) (int, error) { return 0, nil },
	})
}

func mustDir(t *testing.T, path string) string {
	t.Helper()
	world := filepath.Join(path, "server", "world", "level.dat")
	if err := os.MkdirAll(filepath.Dir(world), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(world, []byte("world"), 0o644); err != nil {
		t.Fatal(err)
	}
	return world
}

func TestSessionExpiryAppliesPolicy(t *testing.T) {
	db := newDB(t)
	authn, err := auth.NewAuthenticator(db, filepath.Join(t.TempDir(), "credentials"))
	if err != nil {
		t.Fatal(err)
	}
	tok, err := authn.MintAgent("opencode", false)
	if err != nil {
		t.Fatal(err)
	}
	cred, err := authn.Verify(tok)
	if err != nil {
		t.Fatal(err)
	}
	m := sessions.NewSessionManager(db, 0) // lease expires immediately
	sess, err := m.Register(cred, "")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "inst-1")
	world := mustDir(t, dir)
	seedInstance(t, db, "inst-1", "STOPPED", sess.Owner, "immediate", dir, sess.ID)

	time.Sleep(5 * time.Millisecond)
	sw := sessions.NewSweeper(m, newCleanup(t, db))
	if err := sw.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := instanceState(t, db, "inst-1"); got != "DELETED" {
		t.Fatalf("state after lease expiry = %s, want DELETED (immediate policy)", got)
	}
	if _, err := os.Stat(world); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("world survived policy cleanup: %v", err)
	}
}

func TestCloseExpiryAndRevocationDestroyOnce(t *testing.T) {
	db := newDB(t)
	authn, err := auth.NewAuthenticator(db, filepath.Join(t.TempDir(), "credentials"))
	if err != nil {
		t.Fatal(err)
	}
	mint := func(name string) (auth.Credential, sessions.Session) {
		t.Helper()
		tok, err := authn.MintAgent(name, false)
		if err != nil {
			t.Fatal(err)
		}
		cred, err := authn.Verify(tok)
		if err != nil {
			t.Fatal(err)
		}
		sess, err := sessions.NewSessionManager(db, 10).Register(cred, "")
		if err != nil {
			t.Fatal(err)
		}
		return cred, sess
	}
	_, s1 := mint("closed")
	_, s2 := mint("expired")
	cred3, s3 := mint("revoked")

	// Instances exist first, then their sessions end in three different ways.
	dirs := map[string]string{}
	for i, s := range []sessions.Session{s1, s2, s3} {
		id := "inst-" + string(rune('1'+i))
		dir := filepath.Join(t.TempDir(), id)
		dirs[id] = mustDir(t, dir)
		seedInstance(t, db, id, "STOPPED", s.Owner, "immediate", dir, s.ID)
	}

	if err := sessions.NewSessionManager(db, 10).Close(s1.ID); err != nil {
		t.Fatal(err)
	}
	// Force s2's lease into the past without waiting ten minutes.
	if _, err := db.Exec(`UPDATE sessions SET lease_expires_at=? WHERE id=?`,
		time.Now().Add(-time.Minute).UTC().Format("2006-01-02T15:04:05.000Z07:00"), s2.ID); err != nil {
		t.Fatal(err)
	}
	if err := authn.Revoke(cred3.ID); err != nil { // revocation cascades the session row away
		t.Fatal(err)
	}

	sw := sessions.NewSweeper(sessions.NewSessionManager(db, 10), newCleanup(t, db))
	for run := 0; run < 2; run++ {
		if err := sw.RunOnce(context.Background()); err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
		for id, world := range dirs {
			if got := instanceState(t, db, id); got != "DELETED" {
				t.Fatalf("run %d: %s state = %s, want DELETED", run, id, got)
			}
			if n := destroyOps(t, db, id); n != 1 {
				t.Fatalf("run %d: %s destroy operations = %d, want exactly 1", run, id, n)
			}
			if _, err := os.Stat(world); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("run %d: %s world survived: %v", run, id, err)
			}
		}
	}
}
