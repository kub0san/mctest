package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"mctest/internal/baseline"
)

// instanceServerDir creates a minimal server tree for a reservation-only
// instance (its Dir is empty, so the data-root layout applies).
func instanceServerDir(t *testing.T, dataRoot, id string) {
	t.Helper()
	server := filepath.Join(dataRoot, "instances", id, "server")
	if err := os.MkdirAll(filepath.Join(server, "world"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(server, "world", "level.dat"), []byte("world"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func decodeBaselines(t *testing.T, body []byte) []baseline.Baseline {
	t.Helper()
	var out []baseline.Baseline
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode baselines: %v (%s)", err, body)
	}
	return out
}

// TestBaselinesOwnerScoped: agents see and read only their own baselines;
// the admin sees all. Another owner's baseline answers 404, not 403.
func TestBaselinesOwnerScoped(t *testing.T) {
	d := newAPIDaemon(t)
	tokA := d.mintAgent(t, "a", false)
	sessA := d.openSession(t, tokA)
	instA := d.createInstance(t, tokA, sessA)
	tokB := d.mintAgent(t, "b", false)
	sessB := d.openSession(t, tokB)
	instB := d.createInstance(t, tokB, sessB)
	instanceServerDir(t, d.DataRoot, instA)
	instanceServerDir(t, d.DataRoot, instB)

	rr := d.request(t, http.MethodPost, "/api/v1/instances/"+instA+"/snapshot", tokA, sessA, nil)
	if rr.Code != http.StatusCreated {
		t.Fatalf("snapshot: %d %s", rr.Code, rr.Body)
	}
	var blA baseline.Baseline
	if err := json.Unmarshal(rr.Body.Bytes(), &blA); err != nil {
		t.Fatal(err)
	}
	if blA.State != baseline.BaselineReady {
		t.Fatalf("state = %s", blA.State)
	}

	// B cannot snapshot A's instance...
	if rr := d.request(t, http.MethodPost, "/api/v1/instances/"+instA+"/snapshot", tokB, sessB, nil); rr.Code != http.StatusNotFound {
		t.Fatalf("foreign snapshot: %d, want 404", rr.Code)
	}
	// ...nor see or read A's baseline.
	rr = d.request(t, http.MethodGet, "/api/v1/baselines", tokB, sessB, nil)
	if rr.Code != http.StatusOK || len(decodeBaselines(t, rr.Body.Bytes())) != 0 {
		t.Fatalf("B list: %d %s", rr.Code, rr.Body)
	}
	if rr := d.request(t, http.MethodGet, "/api/v1/baselines/"+blA.ID, tokB, sessB, nil); rr.Code != http.StatusNotFound {
		t.Fatalf("B read A: %d, want 404", rr.Code)
	}
	// A sees its own.
	rr = d.request(t, http.MethodGet, "/api/v1/baselines", tokA, sessA, nil)
	if rr.Code != http.StatusOK || len(decodeBaselines(t, rr.Body.Bytes())) != 1 {
		t.Fatalf("A list: %d %s", rr.Code, rr.Body)
	}
	if rr := d.request(t, http.MethodGet, "/api/v1/baselines/"+blA.ID, tokA, sessA, nil); rr.Code != http.StatusOK {
		t.Fatalf("A read own: %d %s", rr.Code, rr.Body)
	}
	// Admin sees all.
	rr = d.request(t, http.MethodGet, "/api/v1/baselines", d.Admin, "", nil)
	if rr.Code != http.StatusOK || len(decodeBaselines(t, rr.Body.Bytes())) != 1 {
		t.Fatalf("admin list: %d %s", rr.Code, rr.Body)
	}
}
