package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mctest/internal/daemon/auth"
	"mctest/internal/store"
)

const testAdminHubToken = "cw_admin_0123456789abcdef0123456789abcdef0123456789abcdef"

var mintSeq int

func newTestTokens(t *testing.T) (*AgentHubTokens, *store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	tokens := NewAgentHubTokens(s.DB(), dir, "http://127.0.0.1:7777")
	tokens.Mint = func(_ context.Context, name, _ string, _ []string) (string, error) {
		mintSeq++
		return fmt.Sprintf("cw_%s_%s_%d", strings.Repeat("a", 8), name, mintSeq), nil
	}
	return tokens, s, dir
}

// TestAgentHubTokenLifecycle: Issue writes an agent-only token file and SQLite
// metadata; Rotate invalidates the old token; Revoke (also from the credential
// revoke hook) removes it; the MCP template names the endpoint and the agent's
// own token file, never the admin hub token.
func TestAgentHubTokenLifecycle(t *testing.T) {
	tokens, s, dir := newTestTokens(t)
	var invalidated []string
	tokens.Invalidate = func(_ context.Context, name string) error {
		invalidated = append(invalidated, name)
		return nil
	}
	ctx := context.Background()
	cred := auth.Credential{ID: "agent-alpha", Class: "agent", Name: "alpha"}

	issued, err := tokens.Issue(ctx, cred, "read-only", []string{"hub"})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	path := filepath.Join(dir, "credentials", "hub", "agents", "alpha.token")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("token file: %v", err)
	}
	if strings.TrimSpace(string(data)) != issued.Token {
		t.Fatalf("token file = %q, want the issued token", data)
	}
	if !tokens.Verify("alpha", issued.Token) {
		t.Fatal("issued token does not verify")
	}

	var role, tools, hash string
	if err := s.DB().QueryRow(`SELECT role, tools, token_sha256 FROM hub_agent_tokens WHERE name='alpha'`).
		Scan(&role, &tools, &hash); err != nil {
		t.Fatalf("metadata row: %v", err)
	}
	if role != "read-only" || !strings.Contains(tools, "hub") || hash != auth.HashToken(issued.Token) {
		t.Fatalf("metadata = role %q tools %q hash %q", role, tools, hash)
	}

	rotated, err := tokens.Rotate(ctx, "alpha")
	if err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	if rotated.Token == issued.Token {
		t.Fatal("Rotate returned the old token")
	}
	if tokens.Verify("alpha", issued.Token) {
		t.Fatal("the old token still verifies after Rotate")
	}
	if !tokens.Verify("alpha", rotated.Token) {
		t.Fatal("the rotated token does not verify")
	}
	if len(invalidated) == 0 || invalidated[0] != "alpha" {
		t.Fatalf("invalidated = %v, want the old hub token removed", invalidated)
	}
	data, _ = os.ReadFile(path)
	if strings.TrimSpace(string(data)) != rotated.Token {
		t.Fatalf("token file = %q, want the rotated token", data)
	}

	cfg, err := tokens.MCPConfig("alpha")
	if err != nil {
		t.Fatalf("MCPConfig: %v", err)
	}
	rendered, err := cfg.Render()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Endpoint != "http://127.0.0.1:7777" || cfg.TokenFile != path {
		t.Fatalf("MCP config = %+v, want the hub endpoint and the agent's own token file", cfg)
	}
	for _, leaked := range []string{testAdminHubToken, rotated.Token} {
		if strings.Contains(string(rendered), leaked) {
			t.Fatalf("MCP config leaks a token: %s", rendered)
		}
	}

	// The credential revoke hook must remove the hub token too.
	a, err := auth.NewAuthenticator(s.DB(), filepath.Join(dir, "credentials"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.MintAgent("alpha", false); err != nil {
		t.Fatal(err)
	}
	a.OnRevoke = tokens.RevokeCredential
	if err := a.Revoke("agent-alpha"); err != nil {
		t.Fatalf("credential revoke: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("hub token file survived the credential revoke: %v", err)
	}
	var rows int
	s.DB().QueryRow(`SELECT COUNT(*) FROM hub_agent_tokens WHERE name='alpha'`).Scan(&rows)
	if rows != 0 {
		t.Fatalf("hub token rows after revoke = %d, want 0", rows)
	}
}

// Unknown roles and tool groups are rejected: only the identifiers Craftwire
// 0.11.2 defines may reach a token request.
func TestAgentHubTokenValidation(t *testing.T) {
	tokens, _, _ := newTestTokens(t)
	ctx := context.Background()
	cred := auth.Credential{ID: "agent-beta", Class: "agent", Name: "beta"}

	if _, err := tokens.Issue(ctx, cred, "owner", nil); err == nil {
		t.Fatal("role owner accepted for an agent token")
	}
	if _, err := tokens.Issue(ctx, cred, "read-only", []string{"sorcery"}); err == nil {
		t.Fatal("unknown tool group accepted")
	}
	if _, err := tokens.Issue(ctx, auth.Credential{ID: "ui", Class: "admin", Name: "desktop-ui"}, "dev", nil); err == nil {
		t.Fatal("admin credential accepted as an agent hub token subject")
	}
}

// The rendered template is valid JSON with the exact connection keys.
func TestAgentHubTokenMCPTemplate(t *testing.T) {
	tokens, _, _ := newTestTokens(t)
	ctx := context.Background()
	cred := auth.Credential{ID: "agent-gamma", Class: "agent", Name: "gamma"}
	if _, err := tokens.Issue(ctx, cred, "bots", []string{"hub", "bots"}); err != nil {
		t.Fatal(err)
	}
	cfg, err := tokens.MCPConfig("gamma")
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := cfg.Render()
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(rendered, &parsed); err != nil {
		t.Fatalf("template is not JSON: %v\n%s", err, rendered)
	}
	if parsed["endpoint"] != "http://127.0.0.1:7777" || parsed["token_file"] == "" {
		t.Fatalf("template = %v", parsed)
	}
}

// TestIssueRejectsUnsafeCredentialName: the credential name becomes a path
// component, so a separator or ".." must be refused before minting.
func TestIssueRejectsUnsafeCredentialName(t *testing.T) {
	tokens, _, _ := newTestTokens(t)
	for _, name := range []string{"..", `..\escape`, "a/b", `a\b`} {
		_, err := tokens.Issue(context.Background(),
			auth.Credential{ID: "agent-x", Class: "agent", Name: name}, "read-only", nil)
		if err == nil {
			t.Fatalf("credential name %q was accepted", name)
		}
	}
}
