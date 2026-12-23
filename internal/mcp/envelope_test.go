package mcp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestHTTPClientParsesErrorEnvelope: a daemon answering with the §6.2 JSON
// envelope yields a DaemonError carrying code, message, status, retryable and
// diagnostics.
func TestHTTPClientParsesErrorEnvelope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		io.WriteString(w, `{"code":"INVALID_STATE","message":"instance is running","retryable":false,"diagnostics":""}`)
	}))
	defer srv.Close()
	c := NewHTTPClient(srv.URL, nil)
	c.Authenticate("t")
	_, err := c.Call(context.Background(), http.MethodGet, "/api/v1/instances/x", nil)
	de, ok := err.(*DaemonError)
	if !ok {
		t.Fatalf("err = %T (%v), want *DaemonError", err, err)
	}
	if de.Code != "INVALID_STATE" {
		t.Errorf("code = %q, want INVALID_STATE", de.Code)
	}
	if de.Message != "instance is running" {
		t.Errorf("message = %q", de.Message)
	}
	if de.Status != http.StatusConflict {
		t.Errorf("status = %d, want 409", de.Status)
	}
	if de.Retryable {
		t.Errorf("retryable = true, want false")
	}
}

// TestDaemonErrorIncludesDiagnostics: the diagnostics the daemon sent must
// reach the text a user (or the agent) sees, not just the struct field.
func TestDaemonErrorIncludesDiagnostics(t *testing.T) {
	de := &DaemonError{Code: "OP_FAILED", Message: "restore failed", Diagnostics: "artifact sha256 mismatch"}
	got := de.Error()
	if !strings.Contains(got, "OP_FAILED: restore failed") || !strings.Contains(got, "artifact sha256 mismatch") {
		t.Fatalf("Error() = %q, want code, message and diagnostics", got)
	}
	plain := &DaemonError{Code: "OP_FAILED", Message: "restore failed"}
	if got := plain.Error(); got != "OP_FAILED: restore failed" {
		t.Fatalf("Error() without diagnostics = %q, want unchanged code+message", got)
	}
}

// TestHTTPClientRetriesRetryableError: an envelope with retryable=true is
// retried, and the successful second answer is returned.
func TestHTTPClientRetriesRetryableError(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, `{"code":"PORT_UNAVAILABLE","message":"port busy","retryable":true}`)
			return
		}
		io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()
	c := NewHTTPClient(srv.URL, nil)
	data, err := c.Call(context.Background(), http.MethodGet, "/api/v1/instances/x", nil)
	if err != nil {
		t.Fatalf("Call after a retryable error: %v", err)
	}
	if calls != 2 {
		t.Fatalf("daemon calls = %d, want 2 (one retry)", calls)
	}
	if !strings.Contains(string(data), `"ok":true`) {
		t.Fatalf("body = %s", data)
	}
}

// TestHTTPClientDoesNotRetryPermanentError: retryable=false is returned as-is
// after a single call.
func TestHTTPClientDoesNotRetryPermanentError(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		io.WriteString(w, `{"code":"INVALID_STATE","message":"instance is running","retryable":false}`)
	}))
	defer srv.Close()
	c := NewHTTPClient(srv.URL, nil)
	_, err := c.Call(context.Background(), http.MethodGet, "/api/v1/instances/x", nil)
	if err == nil {
		t.Fatal("Call succeeded, want the daemon error")
	}
	if calls != 1 {
		t.Fatalf("daemon calls = %d, want 1 (no retry)", calls)
	}
}

// TestHTTPClientDoesNotRetryRetryablePost: a retryable envelope on a
// non-idempotent request is returned as-is; repeating it could duplicate an
// action the daemon already performed.
func TestHTTPClientDoesNotRetryRetryablePost(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusGatewayTimeout)
		io.WriteString(w, `{"code":"TIMEOUT","message":"start timed out","retryable":true}`)
	}))
	defer srv.Close()
	c := NewHTTPClient(srv.URL, nil)
	_, err := c.Call(context.Background(), http.MethodPost, "/api/v1/instances/x/start", nil)
	if err == nil {
		t.Fatal("Call succeeded, want the daemon error")
	}
	if calls != 1 {
		t.Fatalf("daemon calls = %d, want 1 (no retry for POST)", calls)
	}
	var de *DaemonError
	if !errors.As(err, &de) || !de.Retryable {
		t.Fatalf("err = %v, want a *DaemonError keeping Retryable=true", err)
	}
}

// TestHTTPClientParsesLegacyTextError: plain "CODE: message" bodies still
// parse so older daemons don't break the proxy.
func TestHTTPClientParsesLegacyTextError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, "FORBIDDEN_SCOPE: admin credential required")
	}))
	defer srv.Close()
	c := NewHTTPClient(srv.URL, nil)
	c.Authenticate("t")
	_, err := c.Call(context.Background(), http.MethodGet, "/api/v1/instances/x", nil)
	de, ok := err.(*DaemonError)
	if !ok {
		t.Fatalf("err = %T (%v), want *DaemonError", err, err)
	}
	if de.Code != "FORBIDDEN_SCOPE" || de.Message != "admin credential required" || de.Status != http.StatusForbidden {
		t.Errorf("envelope = %+v", de)
	}
}
