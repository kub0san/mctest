package api

import (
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
	if m["DaemonPort"] != float64(24817) {
		t.Fatalf("DaemonPort = %v, want 24817", m["DaemonPort"])
	}
	if _, ok := m["ApprovedRoots"]; !ok {
		t.Fatal("ApprovedRoots missing from the settings payload")
	}
}
