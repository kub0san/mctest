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
		return fmt.Sprintf("cw_%s%08x", strings.Repeat("a", 32), mintSeq), nil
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
// remove the minted hub token, not only the file (#39). The reservation
// insert happens before the mint, so the failure is injected by spending the
// in-flight claim on the same name from inside the mint fake: the final
// update then matches no row and is treated as a failed insert.
func TestIssueDiscardsMintedTokenWhenInsertFails(t *testing.T) {
	tokens, _, _ := newTestTokens(t)
	var invalidated []string
	tokens.Invalidate = func(_ context.Context, name string) error {
		invalidated = append(invalidated, name)
		return nil
	}
	tokens.Mint = func(ctx context.Context, name, _ string, _ []string) (string, error) {
		// Another writer spent the claim between the reservation and the
		// mint's completion: the claim hash is replaced, so the final update
		// matches zero rows and the new token is discarded instead of handed
		// out.
		if _, err := tokens.DB.ExecContext(ctx, `UPDATE hub_agent_tokens SET token_sha256='spent' WHERE name=?`, name); err != nil {
			t.Fatalf("spend claim: %v", err)
		}
		return "cw_" + strings.Repeat("c", 32) + "deadbeef", nil
	}
	_, err := tokens.Issue(context.Background(), auth.Credential{ID: "agent-alpha", Class: "agent", Name: "alpha"}, "read-only", nil)
	if err == nil {
		t.Fatal("Issue succeeded despite the failed row update")
	}
	if len(invalidated) != 1 || invalidated[0] != "alpha" {
		t.Fatalf("invalidated = %v, want the minted token removed", invalidated)
	}
	if _, err := os.Stat(tokens.TokenFile("alpha")); !os.IsNotExist(err) {
		t.Fatalf("token file survived the failed issue: %v", err)
	}
	// The claim was already replaced by the other writer, so cleanup must not
	// touch that row: the WHERE clause only removes this Issue's own claim.
	var rows int
	tokens.DB.QueryRow(`SELECT COUNT(*) FROM hub_agent_tokens WHERE name='alpha'`).Scan(&rows)
	if rows != 1 {
		t.Fatalf("rows after cleanup = %d, want the other writer's row kept", rows)
	}
}

// TestIssueFailedMintReleasesOwnClaim: a failed mint removes only this issue's
// claim, so a retry can succeed.
func TestIssueFailedMintReleasesOwnClaim(t *testing.T) {
	tokens, _, _ := newTestTokens(t)
	tokens.Mint = func(context.Context, string, string, []string) (string, error) {
		return "", errors.New("hub unavailable")
	}
	cred := auth.Credential{ID: "agent-alpha", Class: "agent", Name: "alpha"}
	if _, err := tokens.Issue(context.Background(), cred, "read-only", nil); err == nil {
		t.Fatal("Issue succeeded with a failing mint")
	}
	var rows int
	tokens.DB.QueryRow(`SELECT COUNT(*) FROM hub_agent_tokens WHERE name='alpha'`).Scan(&rows)
	if rows != 0 {
		t.Fatalf("rows after failed mint = %d, want the claim released", rows)
	}
}

// TestIssueReservationFailureIsNotConflict: a non-unique insert failure (a
// trigger abort) is reported as that error, not as CONFLICT, and nothing is
// minted.
func TestIssueReservationFailureIsNotConflict(t *testing.T) {
	tokens, s, _ := newTestTokens(t)
	mints := 0
	tokens.Mint = func(context.Context, string, string, []string) (string, error) {
		mints++
		return "cw_" + strings.Repeat("d", 32) + "12345678", nil
	}
	if _, err := s.DB().Exec(`CREATE TRIGGER fail_hub_claim BEFORE INSERT ON hub_agent_tokens
		BEGIN SELECT RAISE(ABORT, 'boom'); END`); err != nil {
		t.Fatal(err)
	}
	_, err := tokens.Issue(context.Background(), auth.Credential{ID: "agent-alpha", Class: "agent", Name: "alpha"}, "read-only", nil)
	if err == nil {
		t.Fatal("Issue succeeded despite the failing claim")
	}
	if auth.CodeOf(err) == "CONFLICT" {
		t.Fatalf("a trigger abort was reported as CONFLICT: %v", err)
	}
	if mints != 0 {
		t.Fatalf("mints = %d, want 0 when the claim failed", mints)
	}
}

// TestConcurrentIssueSingleWinner: concurrent Issue calls for one agent
// produce exactly one success; every loser is CONFLICT, never invalidates the
// winner's hub token, and never deletes the winner's file (#39).
func TestConcurrentIssueSingleWinner(t *testing.T) {
	tokens, _, dir := newTestTokens(t)
	var invalidated []string
	var mu sync.Mutex
	tokens.Invalidate = func(_ context.Context, name string) error {
		mu.Lock()
		invalidated = append(invalidated, name)
		mu.Unlock()
		return nil
	}
	tokens.Mint = func(_ context.Context, name, _ string, _ []string) (string, error) {
		time.Sleep(20 * time.Millisecond) // widen the race window
		n := atomic.AddInt32(&issueSeq, 1)
		return fmt.Sprintf("cw_%032x", n), nil
	}

	const n = 12
	var wg sync.WaitGroup
	errs := make([]error, n)
	issued := make([]Issued, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			issued[i], errs[i] = tokens.Issue(context.Background(), auth.Credential{ID: "agent-alpha", Class: "agent", Name: "alpha"}, "read-only", nil)
		}(i)
	}
	wg.Wait()

	var winner *Issued
	conflicts := 0
	for i, err := range errs {
		if err == nil {
			if winner != nil {
				t.Fatal("two Issue calls succeeded for one agent")
			}
			winner = &issued[i]
			continue
		}
		if auth.CodeOf(err) != "CONFLICT" {
			t.Fatalf("Issue[%d] = %v, want CONFLICT for a loser", i, err)
		}
		conflicts++
	}
	if winner == nil || conflicts != n-1 {
		t.Fatalf("winners=%v conflicts=%d, want one winner and %d conflicts", winner != nil, conflicts, n-1)
	}
	data, err := os.ReadFile(filepath.Join(dir, "credentials", "hub", "agents", "alpha.token"))
	if err != nil {
		t.Fatalf("winner token file: %v", err)
	}
	if strings.TrimSpace(string(data)) != winner.Token {
		t.Fatalf("token file = %q, want the winner's token", data)
	}
	if !tokens.Verify("alpha", winner.Token) {
		t.Fatal("the winner token does not verify")
	}
	if len(invalidated) != 0 {
		t.Fatalf("invalidated = %v, want no loser to touch the winner's hub token", invalidated)
	}
}

var issueSeq int32

// TestIssueRetryAfterMintFailureReleasesClaim: a failed mint releases the
// reservation so a retry can issue the token.
func TestIssueRetryAfterMintFailureReleasesClaim(t *testing.T) {
	tokens, _, _ := newTestTokens(t)
	cred := auth.Credential{ID: "agent-alpha", Class: "agent", Name: "alpha"}
	first := true
	tokens.Mint = func(context.Context, string, string, []string) (string, error) {
		if first {
			first = false
			return "", errors.New("hub unavailable")
		}
		return "cw_" + strings.Repeat("e", 32) + "12345678", nil
	}
	ctx := context.Background()
	if _, err := tokens.Issue(ctx, cred, "read-only", nil); err == nil {
		t.Fatal("Issue succeeded with a failing mint")
	}
	second, err := tokens.Issue(ctx, cred, "read-only", nil)
	if err != nil {
		t.Fatalf("retry Issue: %v", err)
	}
	if !tokens.Verify("alpha", second.Token) {
		t.Fatal("retried token does not verify")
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
		return fmt.Sprintf("cw_%s%08x", strings.Repeat("b", 32), atomic.AddInt32(&seq, 1)), nil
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
