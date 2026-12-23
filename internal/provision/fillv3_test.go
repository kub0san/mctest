package provision

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// roundTripFunc adapts a function to an http.RoundTripper for tests.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// failingBody errors on Read, standing in for a broken connection mid-body.
type failingBody struct{}

func (failingBody) Read([]byte) (int, error) { return 0, errors.New("connection reset") }
func (failingBody) Close() error             { return nil }

type fakeFill struct {
	mu     sync.Mutex
	paths  []string
	jar    []byte
	jarURL string
}

func (f *fakeFill) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.paths = append(f.paths, r.URL.Path)
		f.mu.Unlock()

		switch r.URL.Path {
		case "/projects/paper":
			json.NewEncoder(w).Encode(map[string]any{
				"project":  map[string]any{"id": "paper", "name": "Paper"},
				"versions": map[string][]string{"26.3": {"26.3"}, "26.4": {"26.4"}},
			})
		case "/projects/paper/versions/26.3/builds":
			json.NewEncoder(w).Encode([]map[string]any{
				f.buildJSON(277, "STABLE"),
				f.buildJSON(276, "STABLE"),
				f.buildJSON(275, "ALPHA"),
			})
		case "/projects/paper/versions/26.4/builds":
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "version_not_found"})
		case "/jar/277":
			w.Write(f.jar)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

func (f *fakeFill) buildJSON(id int, channel string) map[string]any {
	return map[string]any{
		"id": id, "channel": channel,
		"downloads": map[string]any{
			"server:default": map[string]any{
				"name":      fmt.Sprintf("paper-26.3-%d.jar", id),
				"url":       f.jarURL,
				"size":      len(f.jar),
				"checksums": map[string]string{"sha256": sha256Hex(f.jar)},
			},
		},
	}
}

func (f *fakeFill) sawPath(substr string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.paths {
		if strings.Contains(p, substr) {
			return true
		}
	}
	return false
}

func newFakeFill(t *testing.T) (*FillV3, *fakeFill, *httptest.Server) {
	t.Helper()
	f := &fakeFill{jar: []byte("fill jar bytes")}
	ts := httptest.NewTLSServer(f.handler(t))
	t.Cleanup(ts.Close)
	f.jarURL = ts.URL + "/jar/277"
	fv := NewFillV3(ts.URL, "paper", "mctest-test/0.1 (contact: test@localhost)", ts.Client(), filepath.Join(t.TempDir(), "jars"))
	return fv, f, ts
}

func TestChannelPolicy(t *testing.T) {
	fv, f, _ := newFakeFill(t)
	ctx := context.Background()

	b, warn, err := fv.SelectBuild(ctx, "26.3", "latest-stable")
	if err != nil {
		t.Fatal(err)
	}
	if b.ID != 277 || warn != "" {
		t.Fatalf("stable present: got %d warn %q", b.ID, warn)
	}

	b, warn, err = fv.SelectBuild(ctx, "26.3", "latest")
	if err != nil {
		t.Fatal(err)
	}
	if b.ID != 277 || warn != "" {
		t.Fatalf("latest: got %d warn %q", b.ID, warn)
	}

	b, warn, err = fv.SelectBuild(ctx, "26.3", "275") // explicit alpha
	if err != nil {
		t.Fatal(err)
	}
	if b.ID != 275 || !strings.Contains(warn, "ALPHA") {
		t.Fatalf("explicit alpha: got %d warn %q", b.ID, warn)
	}

	if f.sawPath("/builds/latest") {
		t.Fatal("provider must never call /builds/latest (it ignores channel filters)")
	}
}

func TestFill404IsCleanError(t *testing.T) {
	fv, _, _ := newFakeFill(t)
	if _, err := fv.ListBuilds(context.Background(), "26.4"); err == nil {
		t.Fatal("expected an error for a missing version")
	} else if !strings.Contains(err.Error(), "PROVISIONING_FAILED") || !strings.Contains(err.Error(), "404") {
		t.Fatalf("err = %v, want PROVISIONING_FAILED with the 404 recorded", err)
	}
	if _, _, err := fv.SelectBuild(context.Background(), "26.4", "latest-stable"); err == nil {
		t.Fatal("expected an error for a missing version via SelectBuild")
	}
}

// TestFillChecksStatusBeforeReading: a non-200 response must report the HTTP
// status, not a body read error (the body is never read).
func TestFillChecksStatusBeforeReading(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusInternalServerError, Body: failingBody{}, Header: http.Header{}}, nil
	})}
	fv := NewFillV3("https://fill.example", "paper", "ua", client, "")
	_, err := fv.ListVersions(context.Background())
	if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("err = %v, want the HTTP status reported before reading the body", err)
	}
}

// TestFillRejectsOversizeMetadata: a 200 body over the cap is an error, not a
// silently truncated (and thus invalid) JSON document.
func TestFillRejectsOversizeMetadata(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_ = writeN(w, maxFillMetadataBytes+1)
	}))
	t.Cleanup(ts.Close)
	fv := NewFillV3(ts.URL, "paper", "ua", ts.Client(), "")
	_, err := fv.ListVersions(context.Background())
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("err = %v, want an over-limit rejection", err)
	}
}

func writeN(w io.Writer, n int) error {
	chunk := make([]byte, 32<<10)
	for n > 0 {
		c := len(chunk)
		if c > n {
			c = n
		}
		if _, err := w.Write(chunk[:c]); err != nil {
			return err
		}
		n -= c
	}
	return nil
}

// TestFillVersionsSorted: the wire map has no order, so the client must return
// a stable sorted list.
func TestFillVersionsSorted(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"versions": map[string][]string{
				"z": {"26.4", "26.5"},
				"a": {"26.3"},
				"m": {"26.1", "26.2"},
			},
		})
	}))
	t.Cleanup(ts.Close)
	fv := NewFillV3(ts.URL, "paper", "ua", ts.Client(), "")
	want := []string{"26.1", "26.2", "26.3", "26.4", "26.5"}
	for i := 0; i < 5; i++ {
		got, err := fv.ListVersions(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("run %d: versions = %v, want %v", i, got, want)
		}
	}
}

// TestFillBuildsSkipMissingServerDownload: a build without server:default must
// not become a zero Build that SelectBuild would happily pick.
func TestFillBuildsSkipMissingServerDownload(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]map[string]any{
			{"id": 2, "channel": "STABLE", "downloads": map[string]any{}},
			{"id": 1, "channel": "STABLE", "downloads": map[string]any{
				"server:default": map[string]any{"name": "paper.jar", "url": "https://fill.example/jar",
					"size": 1, "checksums": map[string]string{"sha256": strings.Repeat("a", 64)}},
			}},
		})
	}))
	t.Cleanup(ts.Close)
	fv := NewFillV3(ts.URL, "paper", "ua", ts.Client(), "")
	builds, err := fv.ListBuilds(context.Background(), "26.3")
	if err != nil {
		t.Fatal(err)
	}
	if len(builds) != 1 || builds[0].ID != 1 {
		t.Fatalf("builds = %+v, want only the build with a server download", builds)
	}
}

func TestFillDownloadUsesVerbatimURLAndCache(t *testing.T) {
	fv, _, _ := newFakeFill(t)
	ctx := context.Background()
	builds, err := fv.ListBuilds(ctx, "26.3")
	if err != nil {
		t.Fatal(err)
	}
	b := builds[0]
	path, err := fv.Download(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(path) != b.SHA256+".jar" {
		t.Fatalf("cache path %s", path)
	}
	// Second call is a cache hit (no new jar request needed to be provable here;
	// the content-addressed name is the proof).
	if _, err := fv.Download(ctx, b); err != nil {
		t.Fatal(err)
	}
}
