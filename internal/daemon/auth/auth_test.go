package auth

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mctest/internal/store"
)

// testDaemon is the minimal slice of a daemon the auth tests need: a real
// SQLite store (WAL) plus an authenticator rooted in the same data dir.
type testDaemon struct {
	DB   *sql.DB
	Auth *Authenticator
	dir  string
}

func newTestDaemon(t *testing.T) *testDaemon {
	t.Helper()
	dir := t.TempDir()
	s, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	a, err := NewAuthenticator(s.DB(), filepath.Join(dir, "credentials"))
	if err != nil {
		t.Fatal(err)
	}
	return &testDaemon{DB: s.DB(), Auth: a, dir: dir}
}

func (d *testDaemon) MintAgent(t *testing.T, name string, allowBuild bool) string {
	t.Helper()
	tok, err := d.Auth.MintAgent(name, allowBuild)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// StorageSurfaces lists every file a token could leak into.
func (d *testDaemon) StorageSurfaces() []string {
	paths := []string{
		filepath.Join(d.dir, "db.sqlite"),
		filepath.Join(d.dir, "db.sqlite-wal"),
		filepath.Join(d.dir, "db.sqlite-shm"),
	}
	backups, _ := filepath.Glob(filepath.Join(d.dir, "backups", "*"))
	return append(paths, backups...)
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	return b
}

func TestAgentTokenHashedAtRest(t *testing.T) {
	d := newTestDaemon(t)
	tok := d.MintAgent(t, "opencode", false)
	var stored string
	// query through SQLite so WAL-resident rows are visible
	if err := d.DB.QueryRow(`SELECT token_sha256 FROM credentials WHERE class='agent'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != HashToken(tok) {
		t.Fatalf("stored=%q, want the sha256 hash", stored)
	}
	for _, surface := range d.StorageSurfaces() { // db.sqlite, db.sqlite-wal, db.sqlite-shm, backups\*
		if bytes.Contains(readFile(t, surface), []byte(tok)) {
			t.Fatalf("plaintext token in %s", surface)
		}
	}
	if _, err := d.Auth.Verify(tok); err != nil {
		t.Fatalf("token file must authenticate: %v", err)
	}
	if _, err := d.Auth.Verify(tok + "x"); err == nil {
		t.Fatal("wrong token accepted")
	}
	if _, err := os.Stat(filepath.Join(d.dir, "credentials", "agents", "opencode.token")); err != nil {
		t.Fatalf("agent token file missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(d.dir, "credentials", "ui.token")); err != nil {
		t.Fatalf("first run must create ui.token: %v", err)
	}
	if _, err := os.Stat(filepath.Join(d.dir, "credentials", "cli.token")); err != nil {
		t.Fatalf("first run must create cli.token: %v", err)
	}
}

func TestMintAgentRejectsUnsafeNames(t *testing.T) {
	a := newTestDaemon(t).Auth
	for _, bad := range []string{"", "../x", "a/b", "a:b", "a b", strings.Repeat("x", 65)} {
		if _, err := a.MintAgent(bad, false); err == nil {
			t.Fatalf("MintAgent(%q) accepted an unsafe name", bad)
		}
	}
	if _, err := a.MintAgent("ok-name_1", false); err != nil {
		t.Fatalf("MintAgent(ok-name_1): %v", err)
	}
}

func TestMintAgentDuplicateNameIsConflict(t *testing.T) {
	a := newTestDaemon(t).Auth
	if _, err := a.MintAgent("dup", false); err != nil {
		t.Fatal(err)
	}
	_, err := a.MintAgent("dup", false)
	if CodeOf(err) != "CONFLICT" {
		t.Fatalf("duplicate agent error = %v, want CONFLICT (409)", err)
	}
	if StatusForCode(CodeOf(err)) != 409 {
		t.Fatalf("duplicate agent status = %d, want 409", StatusForCode(CodeOf(err)))
	}
}

func TestRevokeRemovesAgentTokenFile(t *testing.T) {
	a := newTestDaemon(t).Auth
	_, err := a.MintAgent("gone", false)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(a.TokenDir(), "agents", "gone.token")
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("token file missing: %v", err)
	}
	if err := a.Revoke("agent-gone"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("revoke left the token file behind: %v", err)
	}
}

func TestBootstrapAdminRestoresMirrorRebuild(t *testing.T) {
	a := newTestDaemon(t).Auth
	if _, err := a.db.Exec(`DELETE FROM credentials WHERE id = 'ui'`); err != nil {
		t.Fatal(err)
	}
	if err := a.BootstrapAdmin("ui"); err != nil {
		t.Fatalf("bootstrap after mirror rebuild: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(a.TokenDir(), "ui.token"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Verify(strings.TrimSpace(string(b))); err != nil {
		t.Fatalf("admin token no longer verifies after bootstrap: %v", err)
	}
}

// Startup treats the admin token files as the source of truth: a row that
// disagrees (crash between Rotate's two writes, restored DB) or is missing
// (mirror rebuild) must converge on the file, never lock the admin out.
func TestAdminReconcilesTokenFileAsSourceOfTruth(t *testing.T) {
	d := newTestDaemon(t)
	dir := d.Auth.TokenDir()
	fileToken := func(id string) string {
		b, err := os.ReadFile(filepath.Join(dir, id+".token"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(b))
	}
	uiToken, cliToken := fileToken("ui"), fileToken("cli")

	if _, err := d.DB.Exec(`UPDATE credentials SET token_sha256 = ? WHERE id = 'ui'`, HashToken("stale-row")); err != nil {
		t.Fatal(err)
	}
	if _, err := d.DB.Exec(`DELETE FROM credentials WHERE id = 'cli'`); err != nil {
		t.Fatal(err)
	}

	a, err := NewAuthenticator(d.DB, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Verify(uiToken); err != nil {
		t.Fatalf("ui file token no longer verifies: %v", err)
	}
	if _, err := a.Verify("stale-row"); err == nil {
		t.Fatal("stale ui row token still accepted")
	}
	if _, err := a.Verify(cliToken); err != nil {
		t.Fatalf("cli row not re-created from its file: %v", err)
	}
}

func TestRedeemRevokedCredentialFails(t *testing.T) {
	a := newTestDaemon(t)
	_, err := a.Auth.MintAgent("red", false)
	if err != nil {
		t.Fatal(err)
	}
	p := Principal{Class: "agent", CredentialID: "agent-red", SessionID: ""}
	if err := a.Auth.CredentialStillExists(p); err != nil {
		t.Fatalf("credential still exists: %v", err)
	}
	if err := a.Auth.Revoke("agent-red"); err != nil {
		t.Fatal(err)
	}
	if err := a.Auth.CredentialStillExists(p); err == nil {
		t.Fatal("revoked credential passed revalidation")
	}
}
