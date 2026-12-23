package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The Files API speaks in paths relative to the instance server root: the
// host's data-root layout never reaches the UI.
func TestFilesPathsAreInstanceRelative(t *testing.T) {
	d := newAPIDaemon(t)
	id := d.createInstance(t, d.Admin, "")
	root := filepath.Join(d.DataRoot, "instances", id, "server")
	if err := os.MkdirAll(filepath.Join(root, "plugins"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "plugins", "config.yml"), []byte("x: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	rr := d.request(t, http.MethodGet, "/api/v1/instances/"+id+"/files?path=plugins", d.Admin, "", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("list: %d %s", rr.Code, rr.Body)
	}
	var list FileList
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if list.Path != "plugins" {
		t.Errorf("list path = %q, want %q", list.Path, "plugins")
	}
	if strings.Contains(list.Path, d.DataRoot) {
		t.Errorf("list path %q leaks the data root %q", list.Path, d.DataRoot)
	}

	rr = d.request(t, http.MethodGet, "/api/v1/instances/"+id+"/files/content?path=plugins/config.yml", d.Admin, "", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("content: %d %s", rr.Code, rr.Body)
	}
	var content FileContent
	if err := json.Unmarshal(rr.Body.Bytes(), &content); err != nil {
		t.Fatal(err)
	}
	if content.Path != "plugins/config.yml" {
		t.Errorf("content path = %q, want %q", content.Path, "plugins/config.yml")
	}
}
