package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

// TestParseInterspersed verifies documented forms like "logs <id> --limit 2"
// as well as boolean and valued flags mixed with positionals (#261).
func TestParseInterspersed(t *testing.T) {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	limit := fs.Int("limit", 200, "")
	cursor := fs.Int64("cursor", 0, "")
	autostart := fs.Bool("autostart", true, "")

	pos, err := parseInterspersed(fs, []string{"inst-1", "--limit", "2", "--cursor", "10"})
	if err != nil {
		t.Fatal(err)
	}
	if *limit != 2 || *cursor != 10 || len(pos) != 1 || pos[0] != "inst-1" {
		t.Fatalf("limit=%d cursor=%d pos=%v", *limit, *cursor, pos)
	}
	pos, err = parseInterspersed(fs, []string{"--limit=5", "inst-2", "--no-autostart"})
	if err != nil {
		t.Fatal(err)
	}
	if *limit != 5 || *autostart || len(pos) != 1 || pos[0] != "inst-2" {
		t.Fatalf("limit=%d autostart=%v pos=%v", *limit, *autostart, pos)
	}
}

// TestImportLocalJarAndDeployCLI: a local jar is staged into the data root's
// imports dir (content-addressed) and POSTed to the deploy route (#262).
func TestImportLocalJarAndDeployCLI(t *testing.T) {
	var gotJar string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/instances/i-1/deploy" {
			var req map[string]string
			_ = json.NewDecoder(r.Body).Decode(&req)
			gotJar = req["jar_path"]
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	root := t.TempDir()
	t.Setenv("MCTEST_DATA_ROOT", root)
	jar := filepath.Join(t.TempDir(), "MyPlugin.jar")
	if err := os.WriteFile(jar, []byte("jar-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	args := []string{"server", "deploy", "i-1", jar, "--server", srv.URL}
	if err := run(args, &stdout, io.Discard); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	if !strings.Contains(stdout.String(), "deployed MyPlugin.jar") {
		t.Fatalf("deploy output = %q", stdout.String())
	}
	if !strings.HasPrefix(gotJar, filepath.Join(root, "imports")) {
		t.Fatalf("jar_path = %q, want staged under %s", gotJar, filepath.Join(root, "imports"))
	}
	if _, err := os.Stat(gotJar); err != nil {
		t.Fatalf("staged jar missing: %v", err)
	}
}

// TestDocumentedMCPEnvVars ensures the documented setup variables are honored
// by the CLI (#179).
func TestDocumentedMCPEnvVars(t *testing.T) {
	t.Setenv("MCTEST_DAEMON_URL", "http://127.0.0.1:12345")
	t.Setenv("MCTEST_CREDENTIAL_FILE", "")
	e := &cliEnv{}
	if got := e.baseURL(t.TempDir()); got != "http://127.0.0.1:12345" {
		t.Fatalf("baseURL = %q, want MCTEST_DAEMON_URL", got)
	}
	e.server = "http://127.0.0.1:9999"
	if got := e.baseURL(t.TempDir()); got != "http://127.0.0.1:9999" {
		t.Fatalf("flag should override env: got %q", got)
	}
}
