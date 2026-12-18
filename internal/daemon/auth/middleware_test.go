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

func TestCORSPreflightAndHeaders(t *testing.T) {
	d := newTestDaemon(t)
	h := Middleware(d.Auth, 24817)(okHandler())

	// Preflight from the Wails production origin: 204, CORS headers, no token.
	preflight := httptest.NewRequest(http.MethodOptions, "http://127.0.0.1:24817/api/v1/instances", nil)
	preflight.Header.Set("Origin", "http://wails.localhost")
	preflight.Header.Set("Access-Control-Request-Method", "GET")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, preflight)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("preflight: code %d, want 204", rr.Code)
	}
	if got := rr.Header().Get("Access-Control-Allow-Origin"); got != "http://wails.localhost" {
		t.Fatalf("preflight ACAO = %q, want the request origin", got)
	}
	for header, want := range map[string]string{
		"Vary":                         "Origin",
		"Access-Control-Allow-Methods": "GET, POST, PATCH, DELETE, OPTIONS",
		"Access-Control-Allow-Headers": "Authorization, Content-Type, X-Mctest-Session",
		"Access-Control-Max-Age":       "600",
	} {
		if got := rr.Header().Get(header); got != want {
			t.Errorf("preflight %s = %q, want %q", header, got, want)
		}
	}
	if rr.Body.Len() != 0 {
		t.Errorf("preflight body = %q, want empty", rr.Body.String())
	}

	// A disallowed origin gets no CORS headers at all.
	evil := httptest.NewRequest(http.MethodOptions, "http://127.0.0.1:24817/api/v1/instances", nil)
	evil.Header.Set("Origin", "http://evil.com")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, evil)
	if got := rr.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("evil.com ACAO = %q, want none", got)
	}

	// A normal authenticated request from an allowed origin carries ACAO.
	get := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:24817/api/v1/instances", nil)
	get.Header.Set("Origin", "http://wails.localhost")
	get.Header.Set("Authorization", "Bearer "+adminToken(t, d))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, get)
	if rr.Code != http.StatusOK {
		t.Fatalf("authenticated GET: code %d, want 200", rr.Code)
	}
	if got := rr.Header().Get("Access-Control-Allow-Origin"); got != "http://wails.localhost" {
		t.Fatalf("GET ACAO = %q, want the request origin", got)
	}

	// A normal request from a disallowed origin keeps the old rejection.
	bad := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:24817/api/v1/instances", nil)
	bad.Header.Set("Origin", "http://evil.com")
	bad.Header.Set("Authorization", "Bearer "+adminToken(t, d))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, bad)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("evil.com GET: code %d, want 403", rr.Code)
	}
	if got := rr.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("evil.com GET ACAO = %q, want none", got)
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
