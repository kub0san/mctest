package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mctest/internal/daemon/auth"
	"mctest/internal/daemon/sessions"
	"mctest/internal/store"
)

func newTestAPI(t *testing.T) (http.Handler, *auth.Authenticator, *sessions.SessionManager, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	a, err := auth.NewAuthenticator(s.DB(), filepath.Join(dir, "credentials"))
	if err != nil {
		t.Fatal(err)
	}
	sm := sessions.NewSessionManager(s.DB(), 10)

	mux := http.NewServeMux()
	(&AuthAPI{Auth: a}).RegisterRoutes(mux)
	(&SessionsAPI{Sessions: sm}).RegisterRoutes(mux)
	h := auth.Middleware(a, 24817)(mux)

	tok, err := os.ReadFile(filepath.Join(dir, "credentials", "ui.token"))
	if err != nil {
		t.Fatal(err)
	}
	return h, a, sm, strings.TrimSpace(string(tok))
}

func do(t *testing.T, h http.Handler, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, "http://127.0.0.1:24817"+path, &buf)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestAgentCredentialAndSessionFlow(t *testing.T) {
	h, a, _, admin := newTestAPI(t)

	rr := do(t, h, http.MethodPost, "/api/v1/auth/agents", admin, map[string]any{"name": "opencode", "allow_build": false})
	if rr.Code != http.StatusCreated {
		t.Fatalf("create agent: %d %s", rr.Code, rr.Body)
	}
	var created struct{ ID, Token string }
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	agentCred, err := a.Verify(created.Token)
	if err != nil || agentCred.Class != "agent" {
		t.Fatalf("agent token: %v %+v", err, agentCred)
	}

	// Agents cannot mint other agents.
	if rr := do(t, h, http.MethodPost, "/api/v1/auth/agents", created.Token, map[string]any{"name": "x"}); rr.Code != http.StatusForbidden {
		t.Fatalf("agent minting: %d, want 403", rr.Code)
	}

	// Agent registers a session; owner is derived server-side.
	rr = do(t, h, http.MethodPost, "/api/v1/sessions", created.Token, map[string]any{"external_id": "ext-1"})
	if rr.Code != http.StatusCreated {
		t.Fatalf("register session: %d %s", rr.Code, rr.Body)
	}
	var sess sessions.Session
	if err := json.Unmarshal(rr.Body.Bytes(), &sess); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sess.Owner, "agent:"+agentCred.ID+":") {
		t.Fatalf("owner = %q", sess.Owner)
	}

	// Close it, then it no longer validates.
	if rr := do(t, h, http.MethodPost, "/api/v1/sessions/"+sess.ID+"/close", created.Token, nil); rr.Code != http.StatusNoContent {
		t.Fatalf("close: %d %s", rr.Code, rr.Body)
	}
}
