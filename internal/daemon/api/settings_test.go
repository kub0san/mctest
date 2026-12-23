package api

import (
	"encoding/json"
	"testing"

	"mctest/internal/config"
)

// TestRedactedJSON: secret-named values never leave the daemon verbatim,
// nested objects and arrays included; ordinary settings keep their values.
func TestRedactedJSON(t *testing.T) {
	in := map[string]any{
		"DaemonPort": 24817,
		"HubToken":   "super-secret",
		"Nested":     map[string]any{"api_key": "k-1", "plain": "ok"},
		"Rows":       []any{map[string]any{"password": "p-1", "name": "n"}},
	}
	out, err := redactedJSON(in)
	if err != nil {
		t.Fatal(err)
	}
	m, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("redactedJSON returned %T, want an object", out)
	}
	if m["DaemonPort"] != float64(24817) {
		t.Fatalf("DaemonPort = %v, want 24817 kept", m["DaemonPort"])
	}
	if m["HubToken"] != "REDACTED" {
		t.Fatalf("HubToken = %v, want REDACTED", m["HubToken"])
	}
	nested := m["Nested"].(map[string]any)
	if nested["api_key"] != "REDACTED" || nested["plain"] != "ok" {
		t.Fatalf("nested = %v, want api_key redacted and plain kept", nested)
	}
	row := m["Rows"].([]any)[0].(map[string]any)
	if row["password"] != "REDACTED" || row["name"] != "n" {
		t.Fatalf("row = %v, want password redacted and name kept", row)
	}
}

// TestRedactedJSONKeepsConfigValues: no current config field is secret-named,
// so the real settings payload keeps every value.
func TestRedactedJSONKeepsConfigValues(t *testing.T) {
	out, err := redactedJSON(config.Default())
	if err != nil {
		t.Fatal(err)
	}
	m := out.(map[string]any)
	if m["daemon_port"] != float64(24817) {
		t.Fatalf("daemon_port = %v, want 24817", m["daemon_port"])
	}
	if _, ok := m["approved_roots"]; !ok {
		t.Fatal("approved_roots missing from the settings payload")
	}
}

// TestApplySettingsUsesWireTags: keys are matched by the JSON tag, so the Go
// field name is not accepted and a valid setting is applied.
func TestApplySettingsUsesWireTags(t *testing.T) {
	c := config.Default()
	if err := applySettings(&c, map[string]json.RawMessage{
		"max_concurrent_instances": json.RawMessage(`4`),
		"approved_roots":           json.RawMessage(`["C:\\Projects"]`),
	}); err != nil {
		t.Fatal(err)
	}
	if c.MaxConcurrentInstances != 4 {
		t.Fatalf("max_concurrent_instances = %d, want 4", c.MaxConcurrentInstances)
	}
	if err := applySettings(&c, map[string]json.RawMessage{
		"MaxConcurrentInstances": json.RawMessage(`5`),
	}); err == nil {
		t.Fatal("the Go field name must be rejected: the wire name is the tag")
	}
	if err := applySettings(&c, map[string]json.RawMessage{
		"not_a_setting": json.RawMessage(`1`),
	}); err == nil {
		t.Fatal("an unknown setting must be rejected")
	}
}

// TestApplySettingsRejectsRestartOnly: port, data root and daemon_exe cannot
// be adopted by the running daemon, so a PATCH of them fails instead of
// pretending to save and stranding the client.
func TestApplySettingsRejectsRestartOnly(t *testing.T) {
	for key, val := range map[string]string{
		"daemon_port": `24818`,
		"data_root":   `"C:\\elsewhere"`,
		"daemon_exe":  `"other.exe"`,
	} {
		c := config.Default()
		if err := applySettings(&c, map[string]json.RawMessage{key: json.RawMessage(val)}); err == nil {
			t.Fatalf("%s must be rejected as restart-only", key)
		}
	}
}
