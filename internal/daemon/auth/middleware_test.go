package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func okHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
}

func adminToken(t *testing.T, d *testDaemon) string {
	t.Helper()
	b := readFile(t, d.dir+`/credentials/ui.token`)
	if len(b) == 0 {
		t.Fatal("ui.token missing")
	}
	return strings.TrimSpace(string(b))
}

func TestMiddlewareHostOriginAndToken(t *testing.T) {
	d := newTestDaemon(t)
	h := Middleware(d.Auth, 24817)(okHandler())

	foreignHost := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:24817/api/v1/x", nil)
	foreignHost.Host = "evil.com"
	if rr := httptest.NewRecorder(); serve(h, foreignHost, rr) && rr.Code != http.StatusForbidden {
		t.Fatalf("foreign Host: code %d, want 403", rr.Code)
	}

	foreignOrigin := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:24817/api/v1/x", nil)
	foreignOrigin.Header.Set("Origin", "http://evil.com")
	if rr := httptest.NewRecorder(); serve(h, foreignOrigin, rr) && rr.Code != http.StatusForbidden {
		t.Fatalf("foreign Origin: code %d, want 403", rr.Code)
	}

	noBearer := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:24817/api/v1/x", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, noBearer)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("no bearer: code %d, want 401", rr.Code)
	}

	var seen Principal
	capture := Middleware(d.Auth, 24817)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen, _ = PrincipalFrom(r.Context())
		w.WriteHeader(http.StatusOK)
	}))
	authd := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:24817/api/v1/x", nil)
	authd.Header.Set("Authorization", "Bearer "+adminToken(t, d))
	authd.Header.Set("X-Credential-ID", "spoofed") // must be ignored
	capture.ServeHTTP(httptest.NewRecorder(), authd)
	if seen.CredentialID != "ui" || seen.Class != "admin" {
		t.Fatalf("principal = %+v, want ui/admin from the credential (spoofed header ignored)", seen)
	}
}

func TestAgentForbiddenOnAdminRoute(t *testing.T) {
	d := newTestDaemon(t)
	agentTok := d.MintAgent(t, "opencode", false)
	h := Middleware(d.Auth, 24817)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, _ := PrincipalFrom(r.Context())
		if err := AuthorizeAdmin(p); err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:24817/api/v1/auth/agents", nil)
	req.Header.Set("Authorization", "Bearer "+agentTok)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "FORBIDDEN_SCOPE") {
		t.Fatalf("agent on admin route: %d %q", rr.Code, rr.Body.String())
	}
}

// serve runs the request and reports whether it was handled.
func serve(h http.Handler, req *http.Request, rr *httptest.ResponseRecorder) bool {
	h.ServeHTTP(rr, req)
	return true
}
