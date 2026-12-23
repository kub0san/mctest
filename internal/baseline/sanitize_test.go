package baseline

import (
	"crypto/md5"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mctest/internal/instance"
)

// testUUID is the deterministic name->UUID mapping the fixtures use, so a
// player file and a usercache entry agree without hard-coded UUIDs.
func testUUID(name string) string {
	h := md5.Sum([]byte("mctest:" + name))
	return fmt.Sprintf("%x-%x-%x-%x-%x", h[0:4], h[4:6], h[6:8], h[8:10], h[10:16])
}

func uuidsFor(names ...string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = testUUID(n)
	}
	return out
}

type fakeUsercache struct {
	entries []UsercacheEntry
	err     error
}

func (f fakeUsercache) Entries() ([]UsercacheEntry, error) { return f.entries, f.err }

func usercacheFor(names ...string) UsercacheReader {
	var es []UsercacheEntry
	for _, n := range names {
		es = append(es, UsercacheEntry{Name: n, UUID: testUUID(n)})
	}
	return fakeUsercache{entries: es}
}

func writeFixtureFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

type fixturePart func(t *testing.T, inst *instance.Instance)

// worldDir lays out one world with playerdata/stats/advancements for uuids.
func worldDir(name string, uuids []string) fixturePart {
	return func(t *testing.T, inst *instance.Instance) {
		t.Helper()
		root := filepath.Join(inst.ServerDir(), name)
		for _, u := range uuids {
			writeFixtureFile(t, filepath.Join(root, "playerdata", u+".dat"), "player")
			writeFixtureFile(t, filepath.Join(root, "stats", u+".json"), "{}")
			writeFixtureFile(t, filepath.Join(root, "advancements", u+".json"), "{}")
		}
	}
}

// pluginDataDir writes one plugin data file at rel under the server root.
func pluginDataDir(rel string) fixturePart {
	return func(t *testing.T, inst *instance.Instance) {
		t.Helper()
		writeFixtureFile(t, filepath.Join(inst.ServerDir(), filepath.FromSlash(rel)), "plugin data")
	}
}

func stoppedInstanceWith(t *testing.T, parts ...fixturePart) instance.Instance {
	t.Helper()
	inst := instance.Instance{
		ID: "inst-test", State: instance.STOPPED, Dir: t.TempDir(),
		Category: instance.Temporary, Owner: "user",
	}
	for _, p := range parts {
		p(t, &inst)
	}
	return inst
}

// hasPlayerFile reports whether any file named after name's UUID remains.
func hasPlayerFile(serverRoot, name string) bool {
	uuid := testUUID(name)
	found := false
	_ = filepath.WalkDir(serverRoot, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasPrefix(d.Name(), uuid) {
			found = true
		}
		return nil
	})
	return found
}

func TestPluginDataLabelsPartiallySanitized(t *testing.T) {
	inst := stoppedInstanceWith(t,
		worldDir("world", uuidsFor("AgentView", "qcart", "stranger")),
		pluginDataDir("plugins/Essentials/userdata/x.yml"))
	rep, err := SanitizeServer(inst.ServerDir(),
		[]string{filepath.Join(inst.ServerDir(), "world")},
		[]string{filepath.Join(inst.ServerDir(), "plugins", "Essentials")},
		[]Identity{{Name: "AgentView"}, {Name: "qcart"}},
		usercacheFor("AgentView", "qcart"))
	if err != nil {
		t.Fatal(err)
	}
	if !rep.PartiallySanitized {
		t.Fatal("plugin data present must label PARTIALLY_SANITIZED")
	}
	if len(rep.UnsanitizedCategories) != 1 || rep.UnsanitizedCategories[0] != "Essentials:userdata" {
		t.Fatalf("categories=%v", rep.UnsanitizedCategories)
	}
	if hasPlayerFile(inst.ServerDir(), "stranger") {
		t.Fatal("stranger playerdata kept")
	}
	if !hasPlayerFile(inst.ServerDir(), "AgentView") || !hasPlayerFile(inst.ServerDir(), "qcart") {
		t.Fatal("allowed playerdata removed")
	}
}

func TestUnresolvableIdentityFailsClosed(t *testing.T) {
	inst := stoppedInstanceWith(t,
		worldDir("world", uuidsFor("AgentView", "stranger")),
		pluginDataDir("plugins/Essentials/userdata/x.yml"))
	_, err := SanitizeServer(inst.ServerDir(),
		[]string{filepath.Join(inst.ServerDir(), "world")},
		[]string{filepath.Join(inst.ServerDir(), "plugins", "Essentials")},
		[]Identity{{Name: "AgentView"}, {Name: "ghost"}},
		usercacheFor("AgentView"))
	if err == nil {
		t.Fatal("an unresolvable identity must abort the capture")
	}
	// Nothing was deleted: resolution happens before any mutation.
	if !hasPlayerFile(inst.ServerDir(), "stranger") {
		t.Fatal("fail-closed must not delete before the error")
	}
}

// TestMalformedUsercacheUUIDFailsClosed (#172): an empty or malformed uuid in
// the usercache must abort the capture. Treating it as resolved sets keep[""],
// so the allowed player's real files are deleted while the report claims they
// were kept - the opposite of the documented fail-closed contract.
func TestMalformedUsercacheUUIDFailsClosed(t *testing.T) {
	cases := []struct {
		name    string
		entries []UsercacheEntry
	}{
		{"missing uuid", []UsercacheEntry{{Name: "AgentView"}}},
		{"malformed uuid", []UsercacheEntry{{Name: "AgentView", UUID: "not-a-uuid"}}},
		{"duplicate name, last empty", []UsercacheEntry{
			{Name: "AgentView", UUID: testUUID("AgentView")},
			{Name: "AgentView"},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inst := stoppedInstanceWith(t, worldDir("world", uuidsFor("AgentView", "stranger")))
			_, err := SanitizeServer(inst.ServerDir(),
				[]string{filepath.Join(inst.ServerDir(), "world")}, nil,
				[]Identity{{Name: "AgentView"}}, fakeUsercache{entries: tc.entries})
			if err == nil {
				t.Fatal("a malformed usercache uuid must abort the capture")
			}
			if !hasPlayerFile(inst.ServerDir(), "AgentView") {
				t.Fatal("the allowed player's data was deleted because of a malformed cache entry")
			}
		})
	}
}

func TestSanitizerEdgeCases(t *testing.T) {
	oldAgentView := "11111111-1111-1111-1111-111111111111"
	current := "22222222-2222-2222-2222-222222222222"
	inst := stoppedInstanceWith(t,
		worldDir("world", []string{oldAgentView, current, testUUID("stranger")}))

	uc := fakeUsercache{entries: []UsercacheEntry{
		{Name: "AgentView", UUID: oldAgentView},
		{Name: "AgentView", UUID: current}, // name changed UUID: current wins
		{Name: "qcart", UUID: current},     // duplicate UUID across names
	}}
	rep, err := SanitizeServer(inst.ServerDir(),
		[]string{filepath.Join(inst.ServerDir(), "world")}, nil,
		[]Identity{{Name: "AgentView"}, {Name: "qcart"}}, uc)
	if err != nil {
		t.Fatal(err)
	}
	if rep.ChangedUUIDs != 1 {
		t.Fatalf("changed=%d, want 1", rep.ChangedUUIDs)
	}
	if rep.DuplicateUUIDs != 1 {
		t.Fatalf("duplicate=%d, want 1", rep.DuplicateUUIDs)
	}
	// old AgentView file + stranger, in playerdata/stats/advancements.
	if rep.RemovedPlayerFiles != 6 {
		t.Fatalf("removed=%d, want 6", rep.RemovedPlayerFiles)
	}
	if hasPlayerFile(inst.ServerDir(), "stranger") {
		t.Fatal("stranger kept")
	}

	// Corrupt usercache fails closed.
	inst2 := stoppedInstanceWith(t, worldDir("world", uuidsFor("AgentView")))
	_, err = SanitizeServer(inst2.ServerDir(),
		[]string{filepath.Join(inst2.ServerDir(), "world")}, nil,
		[]Identity{{Name: "AgentView"}}, fakeUsercache{err: errors.New("bad json")})
	if err == nil {
		t.Fatal("corrupt usercache must error")
	}
}
