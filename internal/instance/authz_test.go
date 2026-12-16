package instance

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"mctest/internal/daemon/auth"
)

const testTS = "2006-01-02T15:04:05.000Z07:00"

func seedCredential(t *testing.T, db *sql.DB, id, class string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO credentials(id, class, name, token_sha256) VALUES (?,?,?,?)`,
		id, class, id, id+"-hash"); err != nil {
		t.Fatalf("seed credential %s: %v", id, err)
	}
}

func seedSession(t *testing.T, db *sql.DB, id, credentialID, owner string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO sessions(id, credential_id, owner, lease_expires_at) VALUES (?,?,?,?)`,
		id, credentialID, owner, time.Now().Add(time.Hour).UTC().Format(testTS)); err != nil {
		t.Fatalf("seed session %s: %v", id, err)
	}
}

func agentCtx(credentialID, sessionID string) context.Context {
	return auth.WithPrincipal(context.Background(), auth.Principal{
		CredentialID: credentialID,
		Class:        "agent",
		SessionID:    sessionID,
	})
}

func TestServiceAuthorization(t *testing.T) {
	db, _ := newTestDB(t)
	l := testLifecycle(t, db, LifecycleConfig{})
	seedCredential(t, db, "admin-1", "admin")
	seedCredential(t, db, "agent-1", "agent")
	seedSession(t, db, "sess-1", "agent-1", "agent:agent-1:sess-1")
	seedInstance(t, db, "inst-own", READY, Temporary, "agent:agent-1:sess-1", Immediate, "")
	seedInstance(t, db, "inst-other", READY, Temporary, "agent:agent-2:sess-2", Immediate, "")
	seedOperation(t, db, "op-own", "start", "inst-own", "succeeded", "none")
	seedOperation(t, db, "op-other", "start", "inst-other", "succeeded", "none")

	adminCtx := auth.WithPrincipal(context.Background(), auth.Principal{CredentialID: "admin-1", Class: "admin"})
	if _, err := l.Poll(adminCtx, "op-other"); err != nil {
		t.Fatalf("admin poll: %v", err)
	}

	own := agentCtx("agent-1", "sess-1")
	if _, err := l.Poll(own, "op-own"); err != nil {
		t.Fatalf("agent poll own operation: %v", err)
	}

	op, err := l.Poll(own, "op-other")
	if auth.CodeOf(err) != "FORBIDDEN_OWNER" {
		t.Fatalf("agent-other poll = %v, want FORBIDDEN_OWNER", err)
	}
	if op != (Operation{}) {
		t.Fatalf("agent-other poll leaked an operation payload: %+v", op)
	}
	_, missingErr := l.Poll(own, "op-missing")
	if auth.CodeOf(missingErr) != "NOT_FOUND" {
		t.Fatalf("missing operation = %v, want NOT_FOUND", missingErr)
	}
	if !strings.HasSuffix(err.Error(), "instance not found") || !strings.HasSuffix(missingErr.Error(), "instance not found") {
		t.Fatalf("FORBIDDEN_OWNER must be shaped exactly like NOT_FOUND: %q vs %q", err, missingErr)
	}

	revoked := agentCtx("agent-revoked", "sess-1")
	if _, err := l.Poll(revoked, "op-own"); auth.CodeOf(err) != "UNAUTHORIZED" {
		t.Fatalf("revoked principal = %v, want UNAUTHORIZED", err)
	}

	if _, err := l.Poll(context.Background(), "op-own"); auth.CodeOf(err) != "FORBIDDEN" {
		t.Fatalf("missing principal = %v, want FORBIDDEN", err)
	}
}

func TestAgentCannotEscalateAtServiceLayer(t *testing.T) {
	db, _ := newTestDB(t)
	l := testLifecycle(t, db, LifecycleConfig{})
	seedCredential(t, db, "agent-1", "agent")
	seedSession(t, db, "sess-1", "agent-1", "agent:agent-1:sess-1")
	ctx := agentCtx("agent-1", "sess-1")

	cases := []struct {
		name string
		req  CreateRequest
	}{
		{"persistent category", CreateRequest{Category: Persistent}},
		{"migration", CreateRequest{Migration: true}},
		{"explicit owner", CreateRequest{Owner: "user"}},
		{"foreign credential", CreateRequest{CredentialID: "agent-2"}},
		{"foreign session", CreateRequest{SessionID: "sess-2"}},
	}
	for _, c := range cases {
		if _, err := l.Create(ctx, c.req); auth.CodeOf(err) != "FORBIDDEN_SCOPE" {
			t.Errorf("%s: err = %v, want FORBIDDEN_SCOPE", c.name, err)
		}
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM instances`); n != 0 {
		t.Fatalf("rejected escalations created %d instances, want 0 (never silently ignored)", n)
	}
}

func TestAgentCannotReadOthersOperation(t *testing.T) {
	db, _ := newTestDB(t)
	l := testLifecycle(t, db, LifecycleConfig{})
	seedCredential(t, db, "agent-1", "agent")
	seedSession(t, db, "sess-1", "agent-1", "agent:agent-1:sess-1")
	seedInstance(t, db, "inst-other", READY, Temporary, "agent:agent-2:sess-2", Immediate, "")
	seedOperation(t, db, "op-other", "start", "inst-other", "succeeded", "none")

	op, err := l.Poll(agentCtx("agent-1", "sess-1"), "op-other")
	if auth.CodeOf(err) != "FORBIDDEN_OWNER" {
		t.Fatalf("err = %v, want FORBIDDEN_OWNER", err)
	}
	if op != (Operation{}) {
		t.Fatalf("operation payload leaked: %+v", op)
	}
}
