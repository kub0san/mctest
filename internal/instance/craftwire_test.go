package instance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mctest/internal/store"
)

const testAdminHubToken = "cw_admin_0123456789abcdef0123456789abcdef0123456789abcdef"

func testCraftwire(t *testing.T, inst Instance) *Craftwire {
	t.Helper()
	root := t.TempDir()
	inst.Dir = filepath.Join(root, "instances", inst.ID)
	return NewCraftwire(inst, root, "http://127.0.0.1:7777")
}

func craftwireConfigPath(cw *Craftwire, inst Instance) string {
	return filepath.Join(inst.WorkingDir(cw.DataRoot), "plugins", "Craftwire", "config.yml")
}

func readCraftwireConfig(t *testing.T, cw *Craftwire, inst Instance) string {
	t.Helper()
	b, err := os.ReadFile(craftwireConfigPath(cw, inst))
	if err != nil {
		t.Fatalf("config.yml: %v", err)
	}
	return string(b)
}

// TestCraftwireInstanceName: the hub-visible name is <slot>-<shortid>, never
// derived from the instance folder.
func TestCraftwireInstanceName(t *testing.T) {
	inst := Instance{ID: "0123456789abcdef", Slot: Slot{Index: 3}}
	inst.Dir = `C:\some\folder-name-1234`
	cw := testCraftwire(t, inst)
	if got := cw.InstanceName(); got != "3-01234567" {
		t.Fatalf("InstanceName() = %q, want 3-01234567", got)
	}
	if strings.Contains(cw.InstanceName(), "folder-name") {
		t.Fatal("instance name is folder-derived")
	}
	// Short ids are kept whole.
	short := Instance{ID: "abc", Slot: Slot{Index: 1}}
	if got := testCraftwire(t, short).InstanceName(); got != "1-abc" {
		t.Fatalf("InstanceName() = %q, want 1-abc", got)
	}
}

// TestCraftwireEphemeralTogglesOff: an ephemeral instance never gets eval,
// world-edit or bots, even when requested, and no hub secret is written.
func TestCraftwireEphemeralTogglesOff(t *testing.T) {
	inst := Instance{ID: "abcdef123456", Category: Temporary, Slot: Slot{Index: 2}}
	cw := testCraftwire(t, inst)
	cw.AdminToken = testAdminHubToken
	requested := Toggles{AllowEval: true, AllowWorldEdit: true, AllowBots: true, AllowBuild: false}
	if err := cw.WriteConfig(inst, requested); err != nil {
		t.Fatalf("WriteConfig: %v", err)
	}
	cfg := readCraftwireConfig(t, cw, inst)
	for _, want := range []string{
		`instance-name: "2-abcdef12"`,
		"allow-eval: false",
		"allow-world-edit: false",
		"allow-bots: false",
	} {
		if !strings.Contains(cfg, want) {
			t.Fatalf("config missing %q:\n%s", want, cfg)
		}
	}
	if strings.Contains(cfg, testAdminHubToken) {
		t.Fatalf("the admin hub token leaked into config.yml:\n%s", cfg)
	}
}

// TestCraftwireGlobalProfile: the global instance (slot 0) follows the old
// server's Craftwire profile.
func TestCraftwireGlobalProfile(t *testing.T) {
	inst := Instance{ID: "global0001", Category: Persistent, Slot: Slot{Index: 0}}
	cw := testCraftwire(t, inst)
	if err := cw.WriteConfig(inst, Toggles{}); err != nil {
		t.Fatalf("WriteConfig: %v", err)
	}
	cfg := readCraftwireConfig(t, cw, inst)
	for _, want := range []string{
		`instance-name: "0-global00"`,
		"allow-eval: true",
		"allow-world-edit: true",
		"allow-bots: true",
		"allow-build: true",
		"record-events: true",
		"max-edit-volume: 1000000",
		"max-build-volume: 5000000",
		"build-journal-limit-mb: 512",
	} {
		if !strings.Contains(cfg, want) {
			t.Fatalf("global config missing %q:\n%s", want, cfg)
		}
	}
}

// TestCraftwireHandshakeFailure: a handshake failure is a recorded warning,
// never an error from WriteConfig.
func TestCraftwireHandshakeFailure(t *testing.T) {
	inst := Instance{ID: "11112222", Category: Temporary, Slot: Slot{Index: 1}}
	cw := testCraftwire(t, inst)
	cw.Handshake = func(context.Context, string) ([]string, error) {
		return nil, errors.New("hub unreachable")
	}
	if err := cw.WriteConfig(inst, Toggles{}); err != nil {
		t.Fatalf("WriteConfig returned %v, want a warning only", err)
	}
	warnings := cw.Warnings()
	if len(warnings) == 0 || !strings.Contains(warnings[0], "hub unreachable") {
		t.Fatalf("warnings = %v, want the handshake failure", warnings)
	}
}

// TestCraftwireHandshakeSeesInstance: a successful list_instances containing
// the generated name adds no warning.
func TestCraftwireHandshakeSeesInstance(t *testing.T) {
	inst := Instance{ID: "33334444", Category: Temporary, Slot: Slot{Index: 1}}
	cw := testCraftwire(t, inst)
	var probed string
	cw.Handshake = func(_ context.Context, endpoint string) ([]string, error) {
		probed = endpoint
		return []string{cw.InstanceName()}, nil
	}
	if err := cw.WriteConfig(inst, Toggles{}); err != nil {
		t.Fatal(err)
	}
	if probed != "http://127.0.0.1:7777" {
		t.Fatalf("handshake probed %q, want the hub endpoint", probed)
	}
	if w := cw.Warnings(); len(w) != 0 {
		t.Fatalf("warnings = %v, want none", w)
	}
}

// TestCraftwireHubUnreachableIsWarning: an unreachable hub is an Integration
// warning; READY is still reached (the handshake never blocks readiness).
func TestCraftwireHubUnreachableIsWarning(t *testing.T) {
	inst, logPath := readinessInstance(t)
	mark := mustMark(t, logPath)
	appendLog(t, logPath, testDoneLine+"\n")

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := l.Addr().(*net.TCPAddr).Port
	l.Close()

	r := newTestReadiness(ReadinessConfig{
		Stabilization: 0,
		Craftwire: CraftwireSpec{
			Enabled:      true,
			HubURL:       fmt.Sprintf("http://127.0.0.1:%d", closedPort),
			InstanceName: "1-deadbeef",
		},
	})
	out, err := r.Assess(context.Background(), inst, mark)
	if err != nil || !Ready(out) {
		t.Fatalf("an unreachable hub must not block READY: ready=%v err=%v outcomes=%+v", Ready(out), err, out)
	}
	o, ok := findOutcome(out, "craftwire")
	if !ok || o.Category != Integration || o.Status != StatusWarn {
		t.Fatalf("craftwire outcome = %+v, want integration warning", o)
	}
}

// TestCraftwireCompatibilitySeed: Craftwire 0.11.2 documents MC 26.2/26.3 as
// VERIFIED (evidence 2026-12-16) and 26.4 as UNVERIFIED.
func TestCraftwireCompatibilitySeed(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var compat string
	if err := s.DB().QueryRow(`SELECT compatibility FROM plugin_catalog WHERE name='craftwire-paper' AND version='0.11.2'`).Scan(&compat); err != nil {
		t.Fatalf("craftwire catalog row: %v", err)
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(compat), &m); err != nil {
		t.Fatalf("compatibility %q: %v", compat, err)
	}
	for version, want := range map[string]string{"26.2": "VERIFIED", "26.3": "VERIFIED", "26.4": "UNVERIFIED"} {
		if got := m[version]; got != want {
			t.Fatalf("Craftwire 0.11.2 on %s = %q, want %q (all: %v)", version, got, want, m)
		}
	}
	var notes string
	s.DB().QueryRow(`SELECT notes FROM plugin_catalog WHERE name='craftwire-paper' AND version='0.11.2'`).Scan(&notes)
	if !strings.Contains(notes, "2026-12-16") {
		t.Fatalf("notes = %q, want the evidence date", notes)
	}
}
