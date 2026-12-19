package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"mctest/internal/provision"
)

// fakeProvFill serves the Fill v3 shapes for one project over TLS.
type fakeProvFill struct {
	project string
	server  *httptest.Server
	mu      sync.Mutex
	hits    map[string]int
}

func newFakeProvFill(t *testing.T, project string) *fakeProvFill {
	t.Helper()
	f := &fakeProvFill{project: project, hits: map[string]int{}}
	f.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.hits[r.URL.Path]++
		f.mu.Unlock()
		switch r.URL.Path {
		case "/projects/" + project:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"project":  map[string]any{"id": project},
				"versions": map[string][]string{"26": {"26.4", "26.3"}},
			})
		case "/projects/" + project + "/versions/26.3/builds":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 277, "channel": "STABLE", "downloads": map[string]any{"server:default": map[string]any{
					"name": "paper-26.3-277.jar", "url": "https://example.invalid/277.jar",
					"size": 1234, "checksums": map[string]string{"sha256": "aa11"},
				}}},
				{"id": 276, "channel": "STABLE", "downloads": map[string]any{"server:default": map[string]any{
					"name": "paper-26.3-276.jar", "url": "https://example.invalid/276.jar",
					"size": 1200, "checksums": map[string]string{"sha256": "bb22"},
				}}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "version_not_found"})
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeProvFill) source(t *testing.T) *provision.FillV3 {
	t.Helper()
	return provision.NewFillV3(f.server.URL, f.project, "mctest-test/0.1 (contact: test@localhost)", f.server.Client(), t.TempDir())
}

func (f *fakeProvFill) hitCount(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[path]
}

func TestProvisioningProviderRoutes(t *testing.T) {
	d := newAPIDaemon(t)
	paper := newFakeProvFill(t, "paper")
	leaf := newFakeProvFill(t, "leaf")
	d.S.Provisioning = &ProvisioningAPI{Providers: map[string]ProviderSource{
		"paper": paper.source(t),
		"leaf":  leaf.source(t),
	}}

	// Providers: the configured ids, sorted.
	rr := d.request(t, http.MethodGet, "/api/v1/provisioning/providers", d.Admin, "", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("providers: %d %s", rr.Code, rr.Body)
	}
	var providers []string
	if err := json.Unmarshal(rr.Body.Bytes(), &providers); err != nil {
		t.Fatal(err)
	}
	if strings.Join(providers, ",") != "leaf,paper" {
		t.Fatalf("providers = %v, want [leaf paper]", providers)
	}

	// Versions: Fill version ids, newest first.
	rr = d.request(t, http.MethodGet, "/api/v1/provisioning/paper/versions", d.Admin, "", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("versions: %d %s", rr.Code, rr.Body)
	}
	var versions []string
	if err := json.Unmarshal(rr.Body.Bytes(), &versions); err != nil {
		t.Fatal(err)
	}
	if strings.Join(versions, ",") != "26.4,26.3" {
		t.Fatalf("versions = %v, want [26.4 26.3]", versions)
	}

	// Builds: id/channel/sha256/size, newest first as Fill returns them.
	rr = d.request(t, http.MethodGet, "/api/v1/provisioning/paper/versions/26.3/builds", d.Admin, "", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("builds: %d %s", rr.Code, rr.Body)
	}
	var builds []struct {
		ID      int    `json:"id"`
		Channel string `json:"channel"`
		SHA256  string `json:"sha256"`
		Size    int64  `json:"size"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &builds); err != nil {
		t.Fatal(err)
	}
	if len(builds) != 2 || builds[0].ID != 277 || builds[1].ID != 276 {
		t.Fatalf("builds = %+v, want newest first [277 276]", builds)
	}
	if builds[0].Channel != "STABLE" || builds[0].SHA256 != "aa11" || builds[0].Size != 1234 {
		t.Fatalf("build fields = %+v", builds[0])
	}

	// The cache serves the second call without touching upstream.
	if n := paper.hitCount("/projects/paper/versions/26.3/builds"); n != 1 {
		t.Fatalf("builds upstream hits = %d, want 1 before the cached call", n)
	}
	if rr := d.request(t, http.MethodGet, "/api/v1/provisioning/paper/versions/26.3/builds", d.Admin, "", nil); rr.Code != http.StatusOK {
		t.Fatalf("cached builds: %d %s", rr.Code, rr.Body)
	}
	if n := paper.hitCount("/projects/paper/versions/26.3/builds"); n != 1 {
		t.Fatalf("builds upstream hits = %d after a second call, want 1 (cached)", n)
	}

	// Unknown provider: 404 PROV_NOT_FOUND.
	rr = d.request(t, http.MethodGet, "/api/v1/provisioning/purpur/versions", d.Admin, "", nil)
	if rr.Code != http.StatusNotFound || !strings.Contains(rr.Body.String(), "PROV_NOT_FOUND") {
		t.Fatalf("unknown provider: %d %s, want 404 PROV_NOT_FOUND", rr.Code, rr.Body)
	}

	// A Fill 404 is a clean PROVISIONING_FAILED body, never a panic.
	rr = d.request(t, http.MethodGet, "/api/v1/provisioning/paper/versions/999.0/builds", d.Admin, "", nil)
	if rr.Code != http.StatusBadGateway {
		t.Fatalf("missing version: %d %s, want 502", rr.Code, rr.Body)
	}
	if body := rr.Body.String(); !strings.Contains(body, "PROVISIONING_FAILED") || strings.Contains(body, "panic") {
		t.Fatalf("missing version body = %q, want a clean PROVISIONING_FAILED error", body)
	}
}

// TestProvisioningRoutesRequireAuth proves the group is on the authed mux.
func TestProvisioningRoutesRequireAuth(t *testing.T) {
	d := newAPIDaemon(t)
	paper := newFakeProvFill(t, "paper")
	d.S.Provisioning = &ProvisioningAPI{Providers: map[string]ProviderSource{"paper": paper.source(t)}}
	rr := d.request(t, http.MethodGet, "/api/v1/provisioning/providers", "", "", nil)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated providers: %d %s, want 401", rr.Code, rr.Body)
	}
	if n := paper.hitCount("/projects/paper"); n != 0 {
		t.Fatalf("unauthenticated request reached Fill (%d hits)", n)
	}
}

func TestVersionGreater(t *testing.T) {
	tests := []struct {
		a, b string
		want bool
	}{
		{"1.21.10", "1.21.9", true},
		{"1.21.9", "1.21.10", false},
		{"26.4.1", "26.4", true},
		{"26.4", "26.4.1", false},
		{"1.8.8", "1.21.11", false},
		{"26.4", "26.4", false},
		{"26.4-rc-2", "26.4-rc-10", false},
	}
	for _, tt := range tests {
		if got := versionGreater(tt.a, tt.b); got != tt.want {
			t.Errorf("versionGreater(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
		}
	}
}
