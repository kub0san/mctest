package mcp

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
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
