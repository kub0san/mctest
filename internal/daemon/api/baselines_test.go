package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"mctest/internal/baseline"
	"mctest/internal/instance"
)

// waitOperation polls opID through the operations API until it is terminal and
// fails the test when the operation did not succeed.
func waitOperation(t *testing.T, d *testDaemon, token, session, opID string) instance.Operation {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		rr := d.request(t, http.MethodGet, "/api/v1/operations/"+opID, token, session, nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("operation %s: %d %s", opID, rr.Code, rr.Body)
		}
		var op instance.Operation
		if err := json.Unmarshal(rr.Body.Bytes(), &op); err != nil {
			t.Fatal(err)
		}
		if op.Terminal() {
			if op.State != instance.OpSucceeded {
				t.Fatalf("operation %s = %s (%+v)", opID, op.State, op.Error)
			}
			return op
		}
		if time.Now().After(deadline) {
			t.Fatalf("operation %s did not finish", opID)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// instanceServerDir creates a minimal server tree for a reservation-only
// instance (its Dir is empty, so the data-root layout applies).
func instanceServerDir(t *testing.T, dataRoot, id string) {
	t.Helper()
	server := filepath.Join(dataRoot, "instances", id, "server")
	if err := os.MkdirAll(filepath.Join(server, "world"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(server, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{
		filepath.Join("world", "level.dat"):   "world",
		"server.properties":                   "level-name=world\nserver-port=25565\n",
		filepath.Join("config", "mctest.yml"): "instance: " + id + "\n",
	} {
		if err := os.WriteFile(filepath.Join(server, path), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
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

// snapshotInstance captures a baseline of instanceID through the API and
// returns the registered row after its operation finishes.
func snapshotInstance(t *testing.T, d *testDaemon, token, session, instanceID string) baseline.Baseline {
	t.Helper()
	rr := d.request(t, http.MethodPost, "/api/v1/instances/"+instanceID+"/snapshot", token, session, nil)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("snapshot %s: %d %s", instanceID, rr.Code, rr.Body)
	}
	var op instance.Operation
	if err := json.Unmarshal(rr.Body.Bytes(), &op); err != nil {
		t.Fatal(err)
	}
	waitOperation(t, d, token, session, op.ID)

	rr = d.request(t, http.MethodGet, "/api/v1/baselines?instance="+instanceID, token, session, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("list baselines: %d %s", rr.Code, rr.Body)
	}
	rows := decodeBaselines(t, rr.Body.Bytes())
	if len(rows) == 0 {
		t.Fatalf("capture finished but no baseline was listed for %s", instanceID)
	}
	return rows[0]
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

	blA := snapshotInstance(t, d, tokA, sessA, instA)
	if blA.State != baseline.BaselineReady {
		t.Fatalf("state = %s", blA.State)
	}

	// B cannot snapshot A's instance...
	if rr := d.request(t, http.MethodPost, "/api/v1/instances/"+instA+"/snapshot", tokB, sessB, nil); rr.Code != http.StatusNotFound {
		t.Fatalf("foreign snapshot: %d, want 404", rr.Code)
	}
	// ...nor see or read A's baseline.
	rr := d.request(t, http.MethodGet, "/api/v1/baselines", tokB, sessB, nil)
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

// TestBaselineRestoreOwnerScoped mirrors TestBaselinesOwnerScoped for the
// restore route (#152): an agent cannot restore another owner's baseline into
// its own instance, and the answer is the same blended 404 as get.
func TestBaselineRestoreOwnerScoped(t *testing.T) {
	d := newAPIDaemon(t)
	tokA := d.mintAgent(t, "a", false)
	sessA := d.openSession(t, tokA)
	instA := d.createInstance(t, tokA, sessA)
	tokB := d.mintAgent(t, "b", false)
	sessB := d.openSession(t, tokB)
	instB := d.createInstance(t, tokB, sessB)
	instanceServerDir(t, d.DataRoot, instA)
	instanceServerDir(t, d.DataRoot, instB)
	blA := snapshotInstance(t, d, tokA, sessA, instA)
	blB := snapshotInstance(t, d, tokB, sessB, instB)

	restore := func(token, session, baselineID, target string) (int, string) {
		rr := d.request(t, http.MethodPost, "/api/v1/baselines/"+baselineID+"/restore", token, session,
			map[string]string{"instance_id": target})
		if rr.Code != http.StatusAccepted {
			return rr.Code, rr.Body.String()
		}
		var op instance.Operation
		if err := json.Unmarshal(rr.Body.Bytes(), &op); err != nil {
			t.Fatal(err)
		}
		waitOperation(t, d, token, session, op.ID)
		return rr.Code, rr.Body.String()
	}

	// B cannot restore A's baseline into its own instance.
	if code, body := restore(tokB, sessB, blA.ID, instB); code != http.StatusNotFound {
		t.Fatalf("B restore A: %d %s, want 404", code, body)
	}
	// B restores its own baseline.
	if code, body := restore(tokB, sessB, blB.ID, instB); code != http.StatusAccepted {
		t.Fatalf("B restore own: %d %s", code, body)
	}
	// The admin sees every baseline: A's may be restored into B's instance.
	if code, body := restore(d.Admin, "", blA.ID, instB); code != http.StatusAccepted {
		t.Fatalf("admin restore A into B: %d %s", code, body)
	}
	// A restores its own.
	if code, body := restore(tokA, sessA, blA.ID, instA); code != http.StatusAccepted {
		t.Fatalf("A restore own: %d %s", code, body)
	}
	// No principal: rejected before any lookup.
	if code, _ := restore("", "", blA.ID, instA); code != http.StatusUnauthorized {
		t.Fatalf("anonymous restore: %d, want 401", code)
	}
}

// TestBaselinesListInstanceScoped (#219): ?instance= filters the list and the
// owner scope still applies to the returned rows.
func TestBaselinesListInstanceScoped(t *testing.T) {
	d := newAPIDaemon(t)
	tokA := d.mintAgent(t, "a", false)
	sessA := d.openSession(t, tokA)
	instA1 := d.createInstance(t, tokA, sessA)
	instA2 := d.createInstance(t, tokA, sessA)
	instanceServerDir(t, d.DataRoot, instA1)
	instanceServerDir(t, d.DataRoot, instA2)
	snapshotInstance(t, d, tokA, sessA, instA1)
	snapshotInstance(t, d, tokA, sessA, instA2)
	tokB := d.mintAgent(t, "b", false)
	sessB := d.openSession(t, tokB)

	list := func(token, session, query string) []baseline.Baseline {
		rr := d.request(t, http.MethodGet, "/api/v1/baselines"+query, token, session, nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("list%s: %d %s", query, rr.Code, rr.Body)
		}
		return decodeBaselines(t, rr.Body.Bytes())
	}

	if got := list(tokA, sessA, ""); len(got) != 2 {
		t.Fatalf("A all: %d, want 2", len(got))
	}
	got := list(tokA, sessA, "?instance="+instA1)
	if len(got) != 1 || got[0].InstanceID != instA1 {
		t.Fatalf("A ?instance=%s: %+v", instA1, got)
	}
	// Another owner's filter never leaks rows.
	if got := list(tokB, sessB, "?instance="+instA1); len(got) != 0 {
		t.Fatalf("B ?instance=%s: %d rows, want 0", instA1, len(got))
	}
	// The admin sees the instance's rows regardless of owner.
	if got := list(d.Admin, "", "?instance="+instA1); len(got) != 1 {
		t.Fatalf("admin ?instance=%s: %d rows, want 1", instA1, len(got))
	}
}
