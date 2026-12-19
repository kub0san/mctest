package mcp

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"mctest/internal/daemon/api"
)

// createAs creates an instance through a proxy and returns its instance and
// operation ids.
func createAs(t *testing.T, p *proxy) (instanceID, opID string) {
	t.Helper()
	m := callStruct(t, p, "mctest_servers_create", map[string]any{
		"software": "paper", "version": "1.21.4", "build": "latest", "autostart": false,
	})
	instanceID, _ = m["InstanceID"].(string)
	opID, _ = m["ID"].(string)
	if instanceID == "" || opID == "" {
		t.Fatalf("create returned %+v, want instance and operation ids", m)
	}
	return instanceID, opID
}

// TestAgentIsolation drives owner isolation through the proxy against the real
// daemon API: another agent must never see or touch A's instance, operation,
// console, logs, activity or baselines.
func TestAgentIsolation(t *testing.T) {
	d := newTestDaemon(t)
	pA := startProxy(t, d, d.mintAgent(t, "a", false), nil)
	pB := startProxy(t, d, d.mintAgent(t, "b", false), nil)

	idA, opA := createAs(t, pA)

	t.Run("agent create persistent/global is FORBIDDEN_SCOPE", func(t *testing.T) {
		// The proxy never forwards a category, so the daemon's denial is
		// asserted directly with a real agent session.
		token := d.mintAgent(t, "c", false)
		rr := d.request(t, http.MethodPost, "/api/v1/sessions", token, "", map[string]any{})
		if rr.Code != http.StatusCreated {
			t.Fatalf("open session: %d %s", rr.Code, rr.Body)
		}
		var sess struct{ ID string }
		if err := json.Unmarshal(rr.Body.Bytes(), &sess); err != nil {
			t.Fatal(err)
		}
		rr = d.request(t, http.MethodPost, "/api/v1/instances", token, sess.ID,
			map[string]any{"Category": "persistent", "Autostart": false})
		if rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "FORBIDDEN_SCOPE") {
			t.Fatalf("persistent create: %d %s, want 403 FORBIDDEN_SCOPE", rr.Code, rr.Body)
		}
	})

	t.Run("list/get another agent's instance", func(t *testing.T) {
		list := callStruct(t, pB, "mctest_servers_list", map[string]any{})
		items, _ := list["instances"].([]any)
		if len(items) != 0 {
			t.Fatalf("agent B listed %d instances, want none: %+v", len(items), items)
		}
		msg := callErr(t, pB, "mctest_servers_get", map[string]any{"instance_id": idA})
		if !strings.Contains(msg, "instance not found") || strings.Contains(msg, idA) || strings.Contains(msg, "agent-a") {
			t.Fatalf("get other's instance leaked: %q", msg)
		}
	})

	t.Run("poll another owner's operation", func(t *testing.T) {
		msg := callErr(t, pB, "mctest_operation_get", map[string]any{"operation_id": opA})
		if !strings.Contains(msg, "instance not found") || strings.Contains(msg, opA) || strings.Contains(msg, idA) {
			t.Fatalf("poll other's operation leaked: %q", msg)
		}
	})

	t.Run("read another owner's console/logs/activity", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			args map[string]any
		}{
			{"mctest_console_exec", map[string]any{"instance_id": idA, "command": "list"}},
			{"mctest_console_read", map[string]any{"instance_id": idA}},
			{"mctest_logs_tail", map[string]any{"instance_id": idA}},
		} {
			msg := callErr(t, pB, tc.name, tc.args)
			if !strings.Contains(msg, "instance not found") || strings.Contains(msg, idA) {
				t.Fatalf("%s on other's instance leaked: %q", tc.name, msg)
			}
		}

		// A real console exec by A is audited under A's owner; B's feed never
		// shows it.
		callStruct(t, pA, "mctest_server_start", map[string]any{"instance_id": idA})
		callStruct(t, pA, "mctest_console_exec", map[string]any{"instance_id": idA, "command": "say hi"})
		page := callStruct(t, pB, "mctest_activity_list", map[string]any{})
		items, _ := page["items"].([]any)
		for _, it := range items {
			if m, ok := it.(map[string]any); ok {
				if owner, _ := m["owner"].(string); strings.HasPrefix(owner, "agent:agent-a:") {
					t.Fatalf("agent B saw agent A's activity: %+v", m)
				}
			}
		}
	})

	t.Run("list/inspect/restore another owner's baselines", func(t *testing.T) {
		rr := d.request(t, http.MethodGet, "/api/v1/baselines", d.Admin, "", nil)
		if rr.Code == http.StatusNotFound && strings.Contains(rr.Body.String(), "404 page not found") {
			t.Skip("baselines API (P5.2) is not mounted on this daemon yet; isolation cannot be exercised")
		}
		for _, tc := range []struct {
			name string
			args map[string]any
		}{
			{"mctest_baselines_list", map[string]any{}},
			{"mctest_baseline_restore", map[string]any{"baseline_id": "some-baseline", "instance_id": idA}},
		} {
			msg := callErr(t, pB, tc.name, tc.args)
			if strings.Contains(msg, "agent-a") || strings.Contains(msg, idA) {
				t.Fatalf("%s leaked owner metadata: %q", tc.name, msg)
			}
			if msg == "" {
				t.Fatalf("%s on another owner's baseline was allowed", tc.name)
			}
		}
	})
}

// TestRevocation: revoking the credential while the proxy session is live
// makes the next call fail and closes the session.
func TestRevocation(t *testing.T) {
	d := newTestDaemon(t)
	p := startProxy(t, d, d.mintAgent(t, "rev", false), nil)
	sessionID := p.client.SessionID()
	if _, err := p.call(t, "mctest_servers_list", map[string]any{}); err != nil {
		t.Fatalf("call before revoke: %v", err)
	}

	if err := d.Auth.Revoke("agent-rev"); err != nil {
		t.Fatal(err)
	}
	msg := callErr(t, p, "mctest_servers_list", map[string]any{})
	if !strings.Contains(msg, "UNAUTHORIZED") {
		t.Fatalf("call after revoke = %q, want UNAUTHORIZED", msg)
	}
	if _, err := d.Sessions.Validate(sessionID); err == nil {
		t.Fatal("session still valid after credential revocation")
	}
}

// TestAudit: console exec records credential, session, instance and action.
func TestAudit(t *testing.T) {
	d := newTestDaemon(t)
	p := startProxy(t, d, d.mintAgent(t, "audit", false), nil)
	id, _ := createAs(t, p)
	sessionID := p.client.SessionID()
	callStruct(t, p, "mctest_server_start", map[string]any{"instance_id": id})
	callStruct(t, p, "mctest_console_exec", map[string]any{"instance_id": id, "command": "say audited"})

	rr := d.request(t, http.MethodGet, "/api/v1/activity?limit=1000", d.Admin, "", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("activity: %d %s", rr.Code, rr.Body)
	}
	var page api.ActivityPage
	if err := json.Unmarshal(rr.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	for _, ev := range page.Items {
		if ev.Action != "console.exec" || ev.InstanceID != id {
			continue
		}
		if ev.SessionID != sessionID {
			t.Fatalf("audit session = %q, want %q", ev.SessionID, sessionID)
		}
		if ev.Owner != "agent:agent-audit:"+sessionID {
			t.Fatalf("audit owner = %q, want the authenticated owner", ev.Owner)
		}
		return
	}
	t.Fatalf("no console.exec audit event for instance %s in %+v", id, page.Items)
}

// TestAdminConsoleAttribution: an admin console.exec on another principal's
// instance is attributed to the authenticated admin, not to the instance's
// stored owner (design §143: audit identity comes from the authenticated
// credential, never from a stored or self-claimed field).
func TestAdminConsoleAttribution(t *testing.T) {
	d := newTestDaemon(t)

	// Agent A creates and starts a temporary instance.
	pA := startProxy(t, d, d.mintAgent(t, "agent-a", false), nil)
	idA, _ := createAs(t, pA)
	callStruct(t, pA, "mctest_server_start", map[string]any{"instance_id": idA})

	// Admin consoles into agent A's instance.
	pAdmin := startProxy(t, d, d.Admin, nil)
	callStruct(t, pAdmin, "mctest_console_exec", map[string]any{"instance_id": idA, "command": "say admin"})

	rr := d.request(t, http.MethodGet, "/api/v1/activity?limit=1000", d.Admin, "", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("activity: %d %s", rr.Code, rr.Body)
	}
	var page api.ActivityPage
	if err := json.Unmarshal(rr.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	for _, ev := range page.Items {
		if ev.Action != "console.exec" || ev.InstanceID != idA {
			continue
		}
		if ev.Owner != "user" {
			t.Fatalf("audit owner = %q, want %q (admin action attributed to admin, not instance owner)", ev.Owner, "user")
		}
		if ev.SessionID == "" {
			t.Fatalf("audit session empty, want the admin's session")
		}
		return
	}
	t.Fatalf("no console.exec audit event for instance %s in %+v", idA, page.Items)
}

// TestNoOverride: tool input cannot carry owner, category, credential, session
// or migration; the service only ever sees the authenticated identity.
func TestNoOverride(t *testing.T) {
	d := newTestDaemon(t)
	p := startProxy(t, d, d.mintAgent(t, "noover", false), nil)
	count := func() int {
		var n int
		if err := d.Store.DB().QueryRow(`SELECT COUNT(*) FROM instances`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := count()
	for _, field := range []string{"Owner", "Category", "CredentialID", "SessionID", "Migration"} {
		args := map[string]any{"software": "paper", "autostart": false, field: "agent-b"}
		if field == "Category" {
			args[field] = "persistent"
		}
		if field == "Migration" {
			args[field] = true
		}
		msg := callErr(t, p, "mctest_servers_create", args)
		if !strings.Contains(strings.ToLower(msg), strings.ToLower(field)) {
			t.Fatalf("%s override was not rejected by name: %q", field, msg)
		}
		if got := count(); got != before {
			t.Fatalf("%s override created an instance (%d -> %d)", field, before, got)
		}
	}

	m := callStruct(t, p, "mctest_servers_create", map[string]any{"software": "paper", "autostart": false})
	inst := callStruct(t, p, "mctest_servers_get", map[string]any{"instance_id": m["InstanceID"]})
	want := "agent:agent-noover:" + p.client.SessionID()
	if inst["Owner"] != want {
		t.Fatalf("owner = %v, want authenticated %q", inst["Owner"], want)
	}
}
