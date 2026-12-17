package docs

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// TestDocumentedMCPEntry keeps docs/opencode-mcp-setup.md honest: the JSON
// block must stay a valid OpenCode MCP entry for the mctest proxy.
func TestDocumentedMCPEntry(t *testing.T) {
	b, err := os.ReadFile("opencode-mcp-setup.md")
	if err != nil {
		t.Fatal(err)
	}
	md := string(b)
	start := strings.Index(md, "```json")
	if start < 0 {
		t.Fatal("no ```json block in the doc")
	}
	rest := md[start+len("```json"):]
	end := strings.Index(rest, "```")
	if end < 0 {
		t.Fatal("unterminated ```json block")
	}
	var parsed struct {
		MCP map[string]struct {
			Type        string            `json:"type"`
			Command     []string          `json:"command"`
			Environment map[string]string `json:"environment"`
		} `json:"mcp"`
	}
	if err := json.Unmarshal([]byte(rest[:end]), &parsed); err != nil {
		t.Fatalf("documented entry is not valid JSON: %v", err)
	}
	entry, ok := parsed.MCP["mctest"]
	if !ok {
		t.Fatal("no mcp.mctest entry")
	}
	if len(entry.Command) != 2 || entry.Command[0] != "mctest" || entry.Command[1] != "mcp" {
		t.Fatalf("command = %v, want [mctest mcp]", entry.Command)
	}
	cred := strings.ToLower(strings.ReplaceAll(entry.Environment["MCTEST_CREDENTIAL_FILE"], `\`, "/"))
	if !strings.Contains(cred, "credentials/agents/") {
		t.Fatalf("MCTEST_CREDENTIAL_FILE = %q, want it under credentials\\agents\\", entry.Environment["MCTEST_CREDENTIAL_FILE"])
	}
	if got := entry.Environment["MCTEST_DAEMON_URL"]; got != "http://127.0.0.1:24817" {
		t.Fatalf("MCTEST_DAEMON_URL = %q, want the loopback default", got)
	}
}
