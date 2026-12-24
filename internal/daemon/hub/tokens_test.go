package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

// TestRotateKeepsOldTokenWhenMintFails: minting happens before the old token is
// invalidated, so a failed mint leaves the agent with its working token.
func TestRotateKeepsOldTokenWhenMintFails(t *testing.T) {
	tokens, _, _ := newTestTokens(t)
	var invalidated []string
	tokens.Invalidate = func(_ context.Context, name string) error {
		invalidated = append(invalidated, name)
		return nil
	}
	ctx := context.Background()
	issued, err := tokens.Issue(ctx, auth.Credential{ID: "agent-alpha", Class: "agent", Name: "alpha"}, "read-only", nil)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	tokens.Mint = func(context.Context, string, string, []string) (string, error) {
		return "", errors.New("hub unavailable")
	}
	if _, err := tokens.Rotate(ctx, "alpha"); err == nil {
		t.Fatal("Rotate succeeded with a failing mint")
	}
	if len(invalidated) != 0 {
		t.Fatalf("invalidated = %v, want the old token kept", invalidated)
	}
	if !tokens.Verify("alpha", issued.Token) {
		t.Fatal("the old token no longer verifies after a failed rotate")
	}
	data, err := os.ReadFile(issued.Path)
	if err != nil || strings.TrimSpace(string(data)) != issued.Token {
		t.Fatalf("token file = %q (%v), want the old token", data, err)
	}
}

// TestRotateInvalidatesAfterPersisting: the hub-side removal is the last step;
// when it runs, the file and the row already hold the new token.
func TestRotateInvalidatesAfterPersisting(t *testing.T) {
	tokens, _, _ := newTestTokens(t)
	ctx := context.Background()
	issued, err := tokens.Issue(ctx, auth.Credential{ID: "agent-alpha", Class: "agent", Name: "alpha"}, "read-only", nil)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	var checked bool
	tokens.Invalidate = func(_ context.Context, name string) error {
		var hash string
		if err := tokens.DB.QueryRow(`SELECT token_sha256 FROM hub_agent_tokens WHERE name=?`, name).Scan(&hash); err != nil {
			t.Errorf("metadata row during invalidate: %v", err)
			return nil
		}
		data, err := os.ReadFile(issued.Path)
		if err != nil {
			t.Errorf("token file during invalidate: %v", err)
			return nil
		}
		if hash == auth.HashToken(issued.Token) || hash != auth.HashToken(strings.TrimSpace(string(data))) {
			t.Errorf("invalidate ran before the new token was persisted: hash=%q file=%q", hash, data)
		}
		checked = true
		return nil
	}
	if _, err := tokens.Rotate(ctx, "alpha"); err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	if !checked {
		t.Fatal("Invalidate was never called")
	}
}

// TestRotateToleratesMissingOldToken: a retry after a partial rotation must not
// wedge on the hub reporting that the old token is already gone.
func TestRotateToleratesMissingOldToken(t *testing.T) {
	tokens, _, _ := newTestTokens(t)
	tokens.Invalidate = func(context.Context, string) error {
		return errors.New("craftwire token remove: token alpha not found")
	}
	ctx := context.Background()
	if _, err := tokens.Issue(ctx, auth.Credential{ID: "agent-alpha", Class: "agent", Name: "alpha"}, "read-only", nil); err != nil {
		t.Fatalf("Issue: %v", err)
	}
	rotated, err := tokens.Rotate(ctx, "alpha")
	if err != nil {
		t.Fatalf("Rotate with an already-absent old token: %v", err)
	}
	if !tokens.Verify("alpha", rotated.Token) {
		t.Fatal("the rotated token does not verify")
	}
}

// TestIssueDiscardsMintedTokenWhenInsertFails: a failed metadata insert must
// remove the minted hub token, not only the file.
func TestIssueDiscardsMintedTokenWhenInsertFails(t *testing.T) {
	tokens, s, _ := newTestTokens(t)
	var invalidated []string
	tokens.Invalidate = func(_ context.Context, name string) error {
		invalidated = append(invalidated, name)
		return nil
	}
	if _, err := s.DB().Exec(`CREATE TRIGGER fail_hub_insert BEFORE INSERT ON hub_agent_tokens
		BEGIN SELECT RAISE(ABORT, 'boom'); END`); err != nil {
		t.Fatal(err)
	}
	_, err := tokens.Issue(context.Background(), auth.Credential{ID: "agent-alpha", Class: "agent", Name: "alpha"}, "read-only", nil)
	if err == nil {
		t.Fatal("Issue succeeded despite the failing insert")
	}
	if len(invalidated) != 1 || invalidated[0] != "alpha" {
		t.Fatalf("invalidated = %v, want the minted token removed", invalidated)
	}
	if _, err := os.Stat(tokens.TokenFile("alpha")); !os.IsNotExist(err) {
		t.Fatalf("token file survived the failed issue: %v", err)
	}
}

// TestTokenOpsSerialize: concurrent rotates of one name never interleave their
// mint calls, so one operation cannot invalidate another's fresh token.
func TestTokenOpsSerialize(t *testing.T) {
	tokens, _, _ := newTestTokens(t)
	ctx := context.Background()
	if _, err := tokens.Issue(ctx, auth.Credential{ID: "agent-alpha", Class: "agent", Name: "alpha"}, "read-only", nil); err != nil {
		t.Fatalf("Issue: %v", err)
	}
	var current, peak, seq int32
	var peakMu sync.Mutex
	tokens.Mint = func(context.Context, string, string, []string) (string, error) {
		n := atomic.AddInt32(&current, 1)
		peakMu.Lock()
		if n > peak {
			peak = n
		}
		peakMu.Unlock()
		time.Sleep(5 * time.Millisecond)
		atomic.AddInt32(&current, -1)
		return fmt.Sprintf("cw_%s_%d", strings.Repeat("b", 8), atomic.AddInt32(&seq, 1)), nil
	}
	tokens.Invalidate = func(context.Context, string) error { return nil }

	var wg sync.WaitGroup
	errs := make(chan error, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := tokens.Rotate(ctx, "alpha"); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Rotate: %v", err)
	}
	if peak > 1 {
		t.Fatalf("mint calls overlapped: peak concurrency = %d", peak)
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
