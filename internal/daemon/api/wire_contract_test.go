package api

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"

	"mctest/internal/baseline"
	"mctest/internal/daemon/auth"
	"mctest/internal/daemon/sessions"
	"mctest/internal/daemon/ws"
	"mctest/internal/instance"
	"mctest/internal/project"
	"mctest/internal/provision"
)

// updateWire rewrites the frontend fixtures from the Go structs:
//
//	go test ./internal/daemon/api -run TestWireFixtures -update
var updateWire = flag.Bool("update", false, "rewrite the frontend wire fixtures")

// wireFixturePath is the single golden file the TS mirror is checked against.
// The TS side (app/frontend/src/api/wire.test.ts) imports it and asserts each
// entry with `satisfies`, so a Go field rename breaks `tsc`.
const wireFixturePath = "../../../app/frontend/src/api/__fixtures__/wire.json"

// wireSamples marshals one representative value per wire type the frontend
// mirror declares. Values are fully populated so every field lands in the
// fixture; times are fixed so the golden file is deterministic.
func wireSamples() map[string]any {
	at := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	expires := at.Add(2 * time.Hour)
	owner := "agent:agent-builder:s-1"
	return map[string]any{
		"health": Health{
			Status:        "ok",
			Version:       "0.1.0",
			Commit:        "abc1234",
			UptimeSeconds: 90,
			Time:          "2026-12-24T12:00:00Z",
		},
		"operation": instance.Operation{
			ID:             "op-1",
			Kind:           "create",
			InstanceID:     "i-1",
			State:          instance.OpRunning,
			Progress:       40,
			Error:          &instance.OpError{Code: "PORT_UNAVAILABLE", Message: "port busy", Retryable: true, Diagnostics: "slot 3"},
			TerminalIntent: "destroy",
		},
		"instance": instance.Instance{
			ID:                  "i-1",
			State:               instance.READY,
			Category:            instance.Temporary,
			Owner:               owner,
			CleanupPolicy:       instance.Timeout,
			TTLHours:            2,
			ExpiresAt:           expires,
			LastActivity:        at,
			Dir:                 `C:\data\instances\i-1`,
			HeapMB:              2048,
			Slot:                instance.Slot{Index: 3, InstanceID: "i-1", Game: 25569, DevMCP: 25377, PaperWS: 25578},
			CredentialID:        "agent-builder",
			SessionID:           "s-1",
			TerminalIntent:      "",
			ProtectedPersistent: false,
		},
		"baseline": baseline.Baseline{
			ID:         "bl-1",
			Kind:       baseline.KindSnapshot,
			State:      baseline.BaselineReady,
			InstanceID: "i-1",
			Owner:      owner,
			Dir:        `C:\data\baselines\bl-1`,
			Manifest: baseline.Manifest{
				ID:         "bl-1",
				Kind:       baseline.KindSnapshot,
				CreatedAt:  at,
				Owner:      owner,
				InstanceID: "i-1",
				Name:       "before reset",
				Files:      []baseline.FileRecord{{Path: "server.properties", Size: 120, SHA256: "aa"}},
				Jars:       []baseline.FileRecord{{Path: "paper.jar", Size: 4096, SHA256: "bb"}},
				ConfigSnapshot: []baseline.FileRecord{
					{Path: "ops.json", Size: 42, SHA256: "cc"},
				},
				WorldDirs:      []string{"world"},
				PluginDataDirs: []string{"plugins/Essentials"},
				WorldRef:       &baseline.WorldRef{SnapshotID: "wr-1", Size: 2048, SHA256: "dd"},
				Sanitized:      true,
				AllowedIdentities: []baseline.Identity{
					{Name: "mimi", UUID: "11111111-2222-3333-4444-555555555555"},
				},
				SanitizedCategories:   []string{"ops"},
				UnsanitizedCategories: []string{"plugins"},
				StartupArgs:           []string{"-Xmx2G", "-jar", "paper.jar"},
			},
			CreatedAt: at,
		},
		"build_artifact": project.BuildArtifact{
			ID:        "art-1",
			ProjectID: "p-1",
			SHA256:    "ee",
			Path:      `C:\data\builds\p-1\app.jar`,
			Size:      8192,
			Log:       "BUILD SUCCESSFUL",
			CreatedAt: at,
		},
		"build": provision.Build{
			ID:      42,
			Channel: "STABLE",
			Name:    "paper-1.21.4-42",
			URL:     "https://example.invalid/paper-42.jar",
			SHA256:  "ff",
			Size:    4096,
		},
		"session": sessions.Session{
			ID:             "s-1",
			CredentialID:   "agent-builder",
			ExternalID:     "ext-1",
			Owner:          owner,
			LeaseExpiresAt: expires,
			ClosedAt:       &at,
		},
		"credential": auth.Credential{
			ID:         "agent-builder",
			Class:      "agent",
			Name:       "builder",
			AllowBuild: true,
			ExpiresAt:  &expires,
		},
		"event": ws.Event{
			Seq:        7,
			Time:       "2026-12-24T12:00:00Z",
			Type:       "instance",
			InstanceID: "i-1",
			Owner:      owner,
			SessionID:  "s-1",
			Action:     "start",
			Result:     "ok",
			Detail:     "started",
		},
		"activity_page": ActivityPage{
			Items: []ws.Event{{
				Seq:  7,
				Time: "2026-12-24T12:00:00Z",
				Type: "instance",
			}},
			NextCursor: 7,
		},
		"log_chunk": LogChunk{
			Lines:  []string{"[12:00:00] [Server thread/INFO]: Done (3.2s)!"},
			Cursor: 4096,
		},
		"file_list": FileList{
			Path: "plugins",
			Entries: []FileEntry{
				{Name: "x.jar", Dir: false, Size: 10, ModTime: "2026-12-24T12:00:00Z"},
			},
		},
		"reset_summary": resetSummary{
			InstanceID:        "i-1",
			Mode:              "world",
			ClearedPluginData: true,
			ConfirmedPaths:    []string{"plugins/Essentials"},
		},
	}
}

// TestWireFixtures locks the JSON shape of the daemon's response structs to
// the committed frontend fixture. A Go-side rename or type change fails here
// and, after -update, fails the TS `satisfies` assertions in wire.test.ts too.
func TestWireFixtures(t *testing.T) {
	want, err := json.MarshalIndent(wireSamples(), "", "  ")
	if err != nil {
		t.Fatalf("marshal wire samples: %v", err)
	}
	want = append(want, '\n')

	if *updateWire {
		if err := os.MkdirAll(filepath.Dir(wireFixturePath), 0o755); err != nil {
			t.Fatalf("create fixture dir: %v", err)
		}
		if err := os.WriteFile(wireFixturePath, want, 0o644); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		t.Logf("updated %s", wireFixturePath)
		return
	}

	got, err := os.ReadFile(wireFixturePath)
	if err != nil {
		t.Fatalf("read fixture (run with -update to create it): %v", err)
	}
	if string(got) != string(want) {
		t.Fatalf("wire fixture drifted from the Go structs:\n"+
			"run: go test ./internal/daemon/api -run TestWireFixtures -update\n"+
			"want:\n%s\ngot:\n%s", want, got)
	}
}
