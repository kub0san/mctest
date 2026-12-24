package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestAPIClientErrorEnvelopeAndTruncation: the CLI must print the daemon's
// envelope as "<code>: <message>" and refuse a body that hit the 4 MiB cap
// instead of failing later with a cryptic JSON parse error.
func TestAPIClientErrorEnvelopeAndTruncation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/err":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":"NOT_FOUND","message":"no such instance","retryable":false}`))
		case "/big":
			// A success body over the cap: valid JSON only if read whole.
			_, _ = w.Write([]byte(`{"data":"` + strings.Repeat("x", maxResponseBytes) + `"}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer srv.Close()
	c := &apiClient{base: srv.URL}

	var out map[string]any
	err := c.do(http.MethodGet, "/err", nil, &out)
	if err == nil || err.Error() != "NOT_FOUND: no such instance" {
		t.Fatalf("error envelope = %v, want %q", err, "NOT_FOUND: no such instance")
	}

	err = c.do(http.MethodGet, "/big", nil, &out)
	if err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Fatalf("oversized response = %v, want a clear truncation error", err)
	}

	if err := c.do(http.MethodGet, "/ok", nil, &out); err != nil {
		t.Fatalf("small response: %v", err)
	}
	if out["ok"] != true {
		t.Fatalf("decoded = %v, want ok=true", out)
	}
}
