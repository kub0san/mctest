package sessions

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mctest/internal/daemon/auth"
	"mctest/internal/store"
)

func newTestDB(t *testing.T) *sql.DB {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s.DB()
}

func newAgent(t *testing.T, db *sql.DB) (auth.Authenticator, auth.Credential, string) {
	t.Helper()
	a, err := auth.NewAuthenticator(db, filepath.Join(t.TempDir(), "credentials"))
	if err != nil {
		t.Fatal(err)
	}
	tok, err := a.MintAgent("opencode", false)
	if err != nil {
		t.Fatal(err)
	}
	cred, err := a.Verify(tok)
	if err != nil {
		t.Fatal(err)
	}
	return *a, cred, tok
}

func TestSessionLifecycle(t *testing.T) {
	db := newTestDB(t)
	m := NewSessionManager(db, 10)

	a, cred, _ := newAgent(t, db)
	sess, err := m.Register(cred, "external-1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sess.Owner, "agent:"+cred.ID+":") {
		t.Fatalf("owner = %q, want agent:<credential>:<session>", sess.Owner)
	}
	lease := time.Until(sess.LeaseExpiresAt)
	if lease < 9*time.Minute || lease > 11*time.Minute {
		t.Fatalf("lease = %v, want ~10m", lease)
	}

	time.Sleep(10 * time.Millisecond)
	if err := m.Touch(sess.ID); err != nil {
		t.Fatal(err)
	}
	touched, err := m.Validate(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !touched.LeaseExpiresAt.After(sess.LeaseExpiresAt) {
		t.Fatalf("Touch did not extend the lease: %v -> %v", sess.LeaseExpiresAt, touched.LeaseExpiresAt)
	}

	if err := m.Close(sess.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Validate(sess.ID); err == nil {
		t.Fatal("closed session still validates")
	}

	// ExpireSweep returns only expired, open sessions.
	short := NewSessionManager(db, 0) // lease = now + 0 minutes: expires immediately
	s2, err := short.Register(cred, "external-2")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	expired, err := short.ExpireSweep()
	if err != nil {
		t.Fatal(err)
	}
	if len(expired) != 1 || expired[0].ID != s2.ID {
		t.Fatalf("sweep = %+v, want only %s", expired, s2.ID)
	}
	if again, _ := short.ExpireSweep(); len(again) != 0 {
		t.Fatalf("second sweep returned %+v", again)
	}
	_ = a
}

func TestTouchNeverRevivesExpiredSession(t *testing.T) {
	db := newTestDB(t)
	_, cred, _ := newAgent(t, db)
	m := NewSessionManager(db, 0) // lease expires immediately
	sess, err := m.Register(cred, "")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	if err := m.Touch(sess.ID); err == nil {
		t.Fatal("Touch revived an expired session")
	}
	var lease string
	if err := db.QueryRow(`SELECT lease_expires_at FROM sessions WHERE id=?`, sess.ID).Scan(&lease); err != nil {
		t.Fatal(err)
	}
	if lease != sess.LeaseExpiresAt.UTC().Format(tsFormat) {
		t.Fatalf("lease = %s after a failed Touch, want the expired %s unchanged",
			lease, sess.LeaseExpiresAt.UTC().Format(tsFormat))
	}
}

// TestSweeperDoesNotCloseRenewedSession (#160): a lease renewed after the
// sweeper's SELECT must not be closed by the stale expiry check.
func TestSweeperDoesNotCloseRenewedSession(t *testing.T) {
	db := newTestDB(t)
	_, cred, _ := newAgent(t, db)
	m := NewSessionManager(db, 10)
	sess, err := m.Register(cred, "")
	if err != nil {
		t.Fatal(err)
	}
	cutoff := time.Now().Add(-time.Millisecond)
	if _, err := db.Exec(`UPDATE sessions SET lease_expires_at=? WHERE id=?`,
		cutoff.Add(-time.Second).UTC().Format(tsFormat), sess.ID); err != nil {
		t.Fatal(err)
	}
	// Renew the lease after the sweep selected the row but before its close.
	if _, err := db.Exec(`UPDATE sessions SET lease_expires_at=? WHERE id=?`,
		time.Now().Add(10*time.Minute).UTC().Format(tsFormat), sess.ID); err != nil {
		t.Fatal(err)
	}
	closed, err := m.closeExpired(sess.ID, cutoff)
	if err != nil {
		t.Fatal(err)
	}
	if closed {
		t.Fatal("stale sweeper close killed a renewed session")
	}
	if _, err := m.Validate(sess.ID); err != nil {
		t.Fatalf("renewed session invalid: %v", err)
	}
}

func TestRevokeAndRotateInvalidateSessions(t *testing.T) {
	db := newTestDB(t)
	m := NewSessionManager(db, 10)
	a, cred, tok := newAgent(t, db)

	sess, err := m.Register(cred, "")
	if err != nil {
		t.Fatal(err)
	}

	// Revoke: token fails, session row closed, session no longer validates.
	if err := a.Revoke(cred.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Verify(tok); err == nil {
		t.Fatal("revoked token still verifies")
	}
	if _, err := m.Validate(sess.ID); err == nil {
		t.Fatal("session survived credential revocation")
	}

	// Rotate: old token fails, new token works, registered session closed.
	tok2, err := a.MintAgent("opencode2", false)
	if err != nil {
		t.Fatal(err)
	}
	cred2, err := a.Verify(tok2)
	if err != nil {
		t.Fatal(err)
	}
	sess2, err := m.Register(cred2, "")
	if err != nil {
		t.Fatal(err)
	}
	tok3, err := a.Rotate(cred2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Verify(tok2); err == nil {
		t.Fatal("old token still verifies after rotate")
	}
	if _, err := a.Verify(tok3); err != nil {
		t.Fatalf("new token must verify: %v", err)
	}
	if _, err := m.Validate(sess2.ID); err == nil {
		t.Fatal("session survived credential rotation")
	}
}
