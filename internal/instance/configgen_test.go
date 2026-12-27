package instance

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"mctest/internal/daemon/auth"
)

func TestServerPropertiesDefaults(t *testing.T) {
	props := GenerateServerProperties(DefaultProfile())
	for _, want := range []string{
		"server-ip=127.0.0.1",
		"online-mode=false", "enable-rcon=false", "enable-query=false",
		"view-distance=12", "simulation-distance=5", "max-players=20",
		"gamemode=creative", "difficulty=easy",
	} {
		if !strings.Contains(props, want) {
			t.Errorf("server.properties missing %q", want)
		}
	}
	for _, banned := range []string{"management-server", "rcon.password", "offline-mode"} {
		if strings.Contains(props, banned) {
			t.Errorf("server.properties must not contain %q", banned)
		}
	}
}

func TestOpsJSONTrimmed(t *testing.T) {
	type op struct {
		UUID                string `json:"uuid"`
		Name                string `json:"name"`
		Level               int    `json:"level"`
		BypassesPlayerLimit bool   `json:"bypassesPlayerLimit"`
	}
	var src []op
	for i := 0; i < 30; i++ {
		src = append(src, op{UUID: "uuid-" + string(rune('a'+i)), Name: "bot" + string(rune('a'+i)), Level: 4})
	}
	src = append(src, op{UUID: "uuid-q", Name: "qcart", Level: 4}, op{UUID: "uuid-v", Name: "AgentView", Level: 4})
	raw, _ := json.Marshal(src)

	out, err := GenerateOpsJSON([]string{"qcart", "AgentView"}, raw)
	if err != nil {
		t.Fatal(err)
	}
	var kept []op
	if err := json.Unmarshal(out, &kept); err != nil {
		t.Fatal(err)
	}
	if len(kept) != 2 {
		t.Fatalf("kept %d entries, want 2: %s", len(kept), out)
	}
	for _, k := range kept {
		if k.Name != "qcart" && k.Name != "AgentView" {
			t.Fatalf("unexpected kept identity %q", k.Name)
		}
	}
}

func TestOpsJSONGeneratedFromProfile(t *testing.T) {
	type op struct {
		UUID  string `json:"uuid"`
		Name  string `json:"name"`
		Level int    `json:"level"`
	}
	out, err := GenerateOpsJSON([]string{"qcart", "AgentView"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var kept []op
	if err := json.Unmarshal(out, &kept); err != nil {
		t.Fatal(err)
	}
	// Offline-mode UUIDs, as Java's UUID.nameUUIDFromBytes("OfflinePlayer:<name>")
	// computes them (cross-checked with a JDK).
	want := map[string]string{
		"AgentView": "9f405998-7c7d-33c3-9633-da8ed65bc604",
		"qcart":     "4138b063-029f-3475-9c51-3c26abb72403",
	}
	if len(kept) != len(want) {
		t.Fatalf("kept %d entries, want %d: %s", len(kept), len(want), out)
	}
	for _, k := range kept {
		if want[k.Name] != k.UUID {
			t.Errorf("%s uuid = %q, want %q", k.Name, k.UUID, want[k.Name])
		}
		if k.Level != 4 {
			t.Errorf("%s level = %d, want 4", k.Name, k.Level)
		}
	}
}

func TestConfigGenerationIsIdempotentAndSecretFree(t *testing.T) {
	p := DefaultProfile()
	a := GenerateServerProperties(p)
	b := GenerateServerProperties(p)
	if a != b {
		t.Fatal("same profile must produce identical bytes")
	}
	for _, secret := range []string{"token", "password", "secret"} {
		if strings.Contains(strings.ToLower(a), secret) {
			t.Fatalf("server.properties contains %q", secret)
		}
	}
}

func TestWhitelistJSONAndProfile(t *testing.T) {
	data, err := GenerateWhitelistJSON([]string{"qcart", "AgentView", "qcart", " "})
	if err != nil {
		t.Fatal(err)
	}
	var entries []whitelistEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].Name != "AgentView" || entries[1].Name != "qcart" {
		t.Fatalf("whitelist entries = %+v", entries)
	}
	for _, e := range entries {
		if !strings.Contains(e.UUID, "-") || e.UUID != offlineUUID(e.Name) {
			t.Fatalf("uuid for %s = %q, want offline UUID", e.Name, e.UUID)
		}
	}
	p := DefaultProfile()
	p.Whitelist = true
	if !strings.Contains(GenerateServerProperties(p), "white-list=true\n") {
		t.Fatalf("expected whitelist enabled in server.properties")
	}
}

func TestCreateBlockedByEulaGate(t *testing.T) {
	db := newTestStore(t)
	pm, _ := NewPorts(8)
	accepted := false
	lc := NewLifecycle(db, pm, LifecycleConfig{
		RAMBudgetMB:     8192,
		DiskBudgetBytes: 64 << 30,
		EulaGate: func() error {
			if !accepted {
				return auth.Coded("EULA_NOT_ACCEPTED", "accept the Minecraft EULA first")
			}
			return nil
		},
	})
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{CredentialID: "ui", Class: "admin"})
	seedCredential(t, db, "ui", "admin")
	req := CreateRequest{Category: Temporary, Autostart: false}

	if _, err := lc.Create(ctx, req); err == nil || auth.CodeOf(err) != "EULA_NOT_ACCEPTED" {
		t.Fatalf("create before acceptance: %v, want EULA_NOT_ACCEPTED", err)
	}

	accepted = true
	op, err := lc.Create(ctx, req)
	if err != nil {
		t.Fatalf("create after acceptance: %v", err)
	}
	if op.ID == "" {
		t.Fatal("expected an operation id")
	}
}
