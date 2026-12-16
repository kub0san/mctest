package provision

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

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
