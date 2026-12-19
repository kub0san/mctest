package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"mctest/internal/daemon/auth"
)

// envelopeBody parses one JSON error envelope from the response.
func envelopeBody(t *testing.T, rr *httptest.ResponseRecorder) auth.Envelope {
	t.Helper()
	ct := rr.Header().Get("Content-Type")
	if !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("content-type = %q, want application/json", ct)
	}
	var env auth.Envelope
	if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
		t.Fatalf("response is not a JSON envelope: %v: %s", err, rr.Body)
	}
	return env
}

// TestUnauthorizedReturnsEnvelope: an unauthenticated request answers with the
// §6.2 JSON envelope, not bare text.
func TestUnauthorizedReturnsEnvelope(t *testing.T) {
	h, _, _, _ := newTestAPI(t)
	rr := do(t, h, http.MethodGet, "/api/v1/instances", "", nil)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated = %d %s, want 401", rr.Code, rr.Body)
	}
	env := envelopeBody(t, rr)
	if env.Code != "UNAUTHORIZED" || env.Message == "" || env.Retryable {
		t.Fatalf("envelope = %+v", env)
	}
}

// TestMalformedRequestBodyEnvelope: a malformed JSON body answers 400 with an
// INVALID_REQUEST envelope.
func TestMalformedRequestBodyEnvelope(t *testing.T) {
	d := newAPIDaemon(t)
	req := httptest.NewRequest(http.MethodPost, d.HTTP.URL+"/api/v1/instances",
		strings.NewReader("{not json"))
	req.Header.Set("Authorization", "Bearer "+d.Admin)
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	d.S.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("malformed body = %d %s, want 400", rr.Code, rr.Body)
	}
	env := envelopeBody(t, rr)
	if env.Code != "INVALID_REQUEST" {
		t.Fatalf("envelope code = %q, want INVALID_REQUEST", env.Code)
	}
}

// TestWriteServiceErrorCodeMappings: every spec code maps to a 4xx/5xx status,
// carries a clean (code-free) message, and reports retryability.
func TestWriteServiceErrorCodeMappings(t *testing.T) {
	cases := []struct {
		code      string
		want      int
		retryable bool
	}{
		{"UNAUTHORIZED", http.StatusUnauthorized, false},
		{"FORBIDDEN_SCOPE", http.StatusForbidden, false},
		{"EULA_NOT_ACCEPTED", http.StatusForbidden, false},
		{"NOT_FOUND", http.StatusNotFound, false},
		{"FORBIDDEN_OWNER", http.StatusNotFound, false},
		{"INVALID_STATE", http.StatusConflict, false},
		{"PORT_UNAVAILABLE", http.StatusConflict, true},
		{"QUOTA_EXCEEDED", http.StatusTooManyRequests, false},
		{"TOO_LARGE", http.StatusRequestEntityTooLarge, false},
		{"INVALID_REQUEST", http.StatusBadRequest, false},
		{"BYTECODE_INCOMPATIBLE", http.StatusUnprocessableEntity, false},
		{"JAVA_MISSING", http.StatusServiceUnavailable, false},
		{"CHECKSUM_MISMATCH", http.StatusUnprocessableEntity, false},
		{"AMBIGUOUS_INSTANCE", http.StatusConflict, false},
		{"TIMEOUT", http.StatusGatewayTimeout, true},
		{"PROVISIONING_FAILED", http.StatusBadGateway, false},
		{"DAEMON_UNREACHABLE", http.StatusBadGateway, true},
		{"INTERNAL", http.StatusInternalServerError, false},
	}
	for _, c := range cases {
		t.Run(c.code, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeServiceError(rec, auth.Coded(c.code, "detail message"))
			if rec.Code != c.want {
				t.Fatalf("status = %d, want %d", rec.Code, c.want)
			}
			env := envelopeBody(t, rec)
			if env.Code != c.code {
				t.Errorf("code = %q, want %q", env.Code, c.code)
			}
			wantMessage := "detail message"
			if c.code == "INTERNAL" {
				wantMessage = "internal server error"
			}
			if env.Message != wantMessage {
				t.Errorf("message = %q, want %q", env.Message, wantMessage)
			}
			if env.Retryable != c.retryable {
				t.Errorf("retryable = %v, want %v", env.Retryable, c.retryable)
			}
		})
	}
}

// TestWriteServiceErrorDropsRawOsError: bare os/sql/json errors answer INTERNAL
// with a generic message so absolute data-root paths never reach clients.
func TestWriteServiceErrorDropsRawOsError(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "instances", "i1", "logs", "latest.log")
	rec := httptest.NewRecorder()
	writeServiceError(rec, fmt.Errorf("open %s: permission denied", secret))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	env := envelopeBody(t, rec)
	if env.Code != "INTERNAL" {
		t.Errorf("code = %q, want INTERNAL", env.Code)
	}
	if env.Message != "internal server error" {
		t.Errorf("message = %q, want generic", env.Message)
	}
	if strings.Contains(rec.Body.String(), secret) || strings.Contains(env.Message, secret) {
		t.Fatalf("absolute path leaked into error body: %s", rec.Body)
	}
}

// TestWriteServiceErrorInternalDropsMessage: an explicitly INTERNAL coded error
// still reports a generic message (never a raw detail that may leak paths).
func TestWriteServiceErrorInternalDropsMessage(t *testing.T) {
	rec := httptest.NewRecorder()
	writeServiceError(rec, auth.Coded("INTERNAL", "some diagnostic detail"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	env := envelopeBody(t, rec)
	if env.Code != "INTERNAL" || env.Message != "internal server error" {
		t.Errorf("envelope = %+v", env)
	}
}

// ---------------------------------------------------------------------------
// Test server on a loopback listener (Protect checks the Host header).

func TestUnauthorizedHostRejected(t *testing.T) {
	// middleware returns FORBIDDEN for a foreign Host header.
	h, _, _, admin := newTestAPI(t)
	req := httptest.NewRequest(http.MethodGet, "http://evil.example/api/v1/instances", nil)
	req.Host = "evil.example"
	req.Header.Set("Authorization", "Bearer "+admin)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("foreign host = %d %s, want 403", rr.Code, rr.Body)
	}
	env := envelopeBody(t, rr)
	if env.Code != "FORBIDDEN" {
		t.Errorf("code = %q, want FORBIDDEN", env.Code)
	}
}
