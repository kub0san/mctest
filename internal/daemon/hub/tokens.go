package hub

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"mctest/internal/daemon/auth"
)

// Hub role identifiers of Craftwire 0.11.2 (the serve token is the owner).
const (
	RoleReadOnly = "read-only"
	RoleBots     = "bots"
	RoleDev      = "dev"
)

var hubRoles = map[string]bool{RoleReadOnly: true, RoleBots: true, RoleDev: true}

// Tool-group identifiers of Craftwire 0.11.2 (TOOL_GROUPS).
var hubToolGroups = map[string]bool{
	"hub": true, "client": true, "server": true, "build": true, "dev": true,
	"bots": true, "debug": true, "proxy": true, "extras": true, "extensions": true,
}

// Issued is one agent hub token. Token is returned exactly once; only its
// SHA-256 hash is stored.
type Issued struct {
	Name  string
	Token string
	Path  string
	Role  string
	Tools []string
}

// MCPConfig is the agent-side hub connection template: the hub endpoint plus
// the path of the agent's own token file. It never carries the admin token.
type MCPConfig struct {
	Name      string   `json:"name"`
	Endpoint  string   `json:"endpoint"`
	TokenFile string   `json:"token_file"`
	Role      string   `json:"role"`
	Tools     []string `json:"tools,omitempty"`
}

// Render serializes the template as JSON.
func (m MCPConfig) Render() ([]byte, error) { return json.MarshalIndent(m, "", "  ") }

// AgentHubTokens issues, rotates and revokes the per-agent tokens of the
// shared hub. Metadata lives in SQLite; the token itself lives in one ACL'd
// file per agent under credentials/hub/agents.
type AgentHubTokens struct {
	DB       *sql.DB
	DataRoot string
	Endpoint string

	// Mint creates a token at the hub for one agent. Nil is an error; the
	// production wiring uses CLIMint.
	Mint func(ctx context.Context, name, role string, tools []string) (string, error)
	// Invalidate removes a token at the hub. Nil skips the hub-side removal
	// (tests only).
	Invalidate func(ctx context.Context, name string) error

	// mu serializes the mint/persist/invalidate sequences so two operations on
	// the same token cannot interleave their hub and file writes.
	// shortcut: one lock for every name; per-name locking when token ops become frequent.
	mu sync.Mutex
	// claimKey makes this instance's pending claim hash unique.
	claimKey [32]byte
}

// NewAgentHubTokens builds the production instance: tokens are minted through
// the craftwire CLI and stored under dataRoot/credentials/hub/agents.
func NewAgentHubTokens(db *sql.DB, dataRoot, endpoint string) *AgentHubTokens {
	a := &AgentHubTokens{
		DB:         db,
		DataRoot:   dataRoot,
		Endpoint:   endpoint,
		Mint:       CLIMint,
		Invalidate: CLIInvalidate,
	}
	if _, err := rand.Read(a.claimKey[:]); err != nil {
		panic("hub: cannot seed the token claim key: " + err.Error())
	}
	return a
}

// TokenFile is the per-agent token file path. The name is a single path
// component: a credential name with a separator or ".." must never redirect it.
func (a *AgentHubTokens) TokenFile(name string) string {
	return filepath.Join(a.DataRoot, "credentials", "hub", "agents", name+".token")
}

// validTokenName rejects names that are not one safe path component.
func validTokenName(name string) bool {
	return name != "" && name != "." && name != ".." &&
		!strings.ContainsAny(name, `/\:`) && filepath.Base(name) == name
}

func (a *AgentHubTokens) mint(ctx context.Context, name, role string, tools []string) (string, error) {
	if a.Mint == nil {
		return "", auth.Coded("INVALID_STATE", "no hub token issuer is configured")
	}
	token, err := a.Mint(ctx, name, role, tools)
	if err != nil {
		return "", fmt.Errorf("HUB_TOKEN_MINT: %w", err)
	}
	if token == "" {
		return "", auth.Coded("HUB_TOKEN_MINT", "the hub returned an empty token")
	}
	return token, nil
}

// invalidate removes the token at the hub. An already-absent token is success:
// after a partial operation the retry must not wedge on "not found".
func (a *AgentHubTokens) invalidate(ctx context.Context, name string) error {
	if a.Invalidate == nil {
		return nil
	}
	err := a.Invalidate(ctx, name)
	// The craftwire CLI reports an unknown token only as an error string.
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "not found") {
		return nil
	}
	return err
}

// discard removes a token minted by a failed Issue/Rotate so no orphan stays
// at the hub, keeping the original cause as the reported error.
func (a *AgentHubTokens) discard(ctx context.Context, name string, cause error) error {
	if err := a.invalidate(ctx, name); err != nil {
		return errors.Join(cause, fmt.Errorf("HUB_TOKEN_CLEANUP: removing the minted token for %s: %w", name, err))
	}
	return cause
}

// isUniqueViolation recognizes the SQLite driver's duplicate-key errors so
// concurrent Issue calls answer CONFLICT instead of a bare error (#39).
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint") ||
		strings.Contains(msg, "sqlite_constraint_unique") ||
		strings.Contains(msg, "primary key must be unique")
}

// lock takes the in-process token operation mutex, giving up when ctx ends so
// a revoked agent request is not wedged behind another token operation.
func (a *AgentHubTokens) lock(ctx context.Context) error {
	if !a.mu.TryLock() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
			a.mu.Lock()
			return nil
		}
	}
	return nil
}

// pendingHash is the token_sha256 placeholder of an in-flight Issue claim.
// It is an HMAC over the name with a process-local random key, so a concurrent
// Issue can tell its own claim apart from another in-flight claim (which
// fails with CONFLICT, not a failed rollback) without any stored state. Two
// processes both see the row as a live claim; one INSERT wins the UNIQUE key.
func (a *AgentHubTokens) pendingHash(name string) string {
	mac := hmac.New(sha256.New, a.claimKey[:])
	mac.Write([]byte(name))
	return "pending:" + hex.EncodeToString(mac.Sum(nil))
}

// Issue mints one agent token, writes its file and records the metadata.
//
// The name is claimed in SQLite before anything is minted: the row's UNIQUE
// key is the atomic reservation that makes concurrent Issue calls for one
// agent race-safe (#39). A loser fails with CONFLICT and never reaches the
// hub, so it cannot invalidate or delete a token the winner just installed.
// A failure after the claim rolls the claim back and discards the minted
// token, never leaving a ghost row that would block a retry.
func (a *AgentHubTokens) Issue(ctx context.Context, cred auth.Credential, role string, tools []string) (Issued, error) {
	if cred.Class != "agent" || cred.Name == "" {
		return Issued{}, auth.Coded("INVALID_REQUEST", "hub tokens belong to agent credentials")
	}
	if !validTokenName(cred.Name) {
		return Issued{}, auth.Coded("INVALID_REQUEST", "credential name %q is not a safe file name", cred.Name)
	}
	if !hubRoles[role] {
		return Issued{}, auth.Coded("INVALID_REQUEST", "unknown hub role %q (want read-only, bots or dev)", role)
	}
	for _, g := range tools {
		if !hubToolGroups[g] {
			return Issued{}, auth.Coded("INVALID_REQUEST", "unknown hub tool group %q", g)
		}
	}
	if err := a.lock(ctx); err != nil {
		return Issued{}, err
	}
	defer a.mu.Unlock()
	name := cred.Name
	path := a.TokenFile(name)

	// Reserve the name before minting: the UNIQUE key is the atomic claim, so
	// a concurrent Issue loses at this INSERT and never reaches the hub. The
	// placeholder is this instance's own claim hash, which can never match a
	// real token hash and lets cleanup touch only this Issue's claim.
	claim := a.pendingHash(name)
	_, err := a.DB.ExecContext(ctx, `INSERT INTO hub_agent_tokens
		(name, credential_id, role, tools, token_sha256, file_path, created_at)
		VALUES (?,?,?,?,?,?,?)`,
		name, cred.ID, role, marshalTools(tools), claim, path,
		time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		if isUniqueViolation(err) {
			return Issued{}, auth.Coded("CONFLICT", "hub token for %s already exists: rotate it", name)
		}
		return Issued{}, err
	}
	// Roll this Issue's claim back. The WHERE clause keeps the delete from
	// ever removing a row another operation has since replaced or committed.
	releaseClaim := func() {
		_, _ = a.DB.ExecContext(context.Background(),
			`DELETE FROM hub_agent_tokens WHERE name=? AND token_sha256=?`, name, claim)
	}

	token, err := a.mint(ctx, name, role, tools)
	if err != nil {
		releaseClaim()
		return Issued{}, err
	}
	if err := writeTokenFile(path, token); err != nil {
		// The mint already happened, so the hub holds a token nobody can
		// use: discard it. The file is left alone because a failed write may
		// have been a permissions failure on a file that was already there.
		releaseClaim()
		return Issued{}, a.discard(ctx, name, err)
	}
	res, err := a.DB.ExecContext(ctx, `UPDATE hub_agent_tokens SET token_sha256=? WHERE name=? AND token_sha256=?`,
		auth.HashToken(token), name, claim)
	if err != nil {
		_ = os.Remove(path)
		releaseClaim()
		return Issued{}, a.discard(ctx, name, err)
	}
	// Zero rows means the claim was spent by another writer while this mint
	// was in flight: this token is not the one the row describes, so it must
	// not be handed out or left at the hub.
	if n, _ := res.RowsAffected(); n == 0 {
		_ = os.Remove(path)
		return Issued{}, a.discard(ctx, name, fmt.Errorf("HUB_TOKEN_MINT: the reservation for %s was lost before the token could be recorded", name))
	}
	return Issued{Name: name, Token: token, Path: path, Role: role, Tools: tools}, nil
}

// Rotate replaces the agent's token. The replacement is minted and persisted
// first; only then is the old token removed at the hub, so a failure never
// leaves the agent without a working token.
func (a *AgentHubTokens) Rotate(ctx context.Context, name string) (Issued, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var role, toolsJSON, path string
	err := a.DB.QueryRowContext(ctx, `SELECT role, tools, file_path FROM hub_agent_tokens WHERE name=?`, name).
		Scan(&role, &toolsJSON, &path)
	if errors.Is(err, sql.ErrNoRows) {
		return Issued{}, auth.Coded("NOT_FOUND", "hub token %s", name)
	}
	if err != nil {
		return Issued{}, err
	}
	tools := unmarshalTools(toolsJSON)
	token, err := a.mint(ctx, name, role, tools)
	if err != nil {
		return Issued{}, err
	}
	// Write beside the old file and swap it in only after the row commits, so
	// a failed write or update leaves the file and the hash in agreement.
	tmp := path + ".tmp"
	if err := writeTokenFile(tmp, token); err != nil {
		os.Remove(tmp)
		return Issued{}, a.discard(ctx, name, err)
	}
	if _, err := a.DB.ExecContext(ctx, `UPDATE hub_agent_tokens SET token_sha256=?, rotated_at=? WHERE name=?`,
		auth.HashToken(token), time.Now().UTC().Format(time.RFC3339Nano), name); err != nil {
		os.Remove(tmp)
		return Issued{}, a.discard(ctx, name, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		// The row already names the new token; a retry rewrites the file.
		return Issued{}, err
	}
	if err := a.invalidate(ctx, name); err != nil {
		return Issued{}, fmt.Errorf("HUB_TOKEN_ROTATE: the new token is active but the old hub token could not be removed: %w", err)
	}
	return Issued{Name: name, Token: token, Path: path, Role: role, Tools: tools}, nil
}

// Revoke removes the agent's hub token. It is idempotent: an unknown name is
// not an error (it may already have been revoked with its credential).
func (a *AgentHubTokens) Revoke(ctx context.Context, name string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	var path string
	err := a.DB.QueryRowContext(ctx, `SELECT file_path FROM hub_agent_tokens WHERE name=?`, name).Scan(&path)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := a.invalidate(ctx, name); err != nil {
		// Keep the row so a retry can still invalidate the hub copy.
		return fmt.Errorf("HUB_TOKEN_REVOKE: %w", err)
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	_, err = a.DB.ExecContext(ctx, `DELETE FROM hub_agent_tokens WHERE name=?`, name)
	return err
}

// RevokeCredential revokes every hub token of one credential. It is the hook
// the authenticator runs when a credential is revoked.
func (a *AgentHubTokens) RevokeCredential(credentialID string) error {
	rows, err := a.DB.Query(`SELECT name FROM hub_agent_tokens WHERE credential_id=?`, credentialID)
	if err != nil {
		return err
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		names = append(names, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, name := range names {
		if err := a.Revoke(ctx, name); err != nil {
			return err
		}
	}
	return nil
}

// Verify reports whether token is the agent's current hub token. The plaintext
// token is never stored, so this compares hashes.
func (a *AgentHubTokens) Verify(name, token string) bool {
	var hash string
	if err := a.DB.QueryRow(`SELECT token_sha256 FROM hub_agent_tokens WHERE name=?`, name).Scan(&hash); err != nil {
		return false
	}
	return hash != "" && hash == auth.HashToken(token)
}

// MCPConfig returns the connection template for one agent: the hub endpoint
// and the agent's own token file, never the admin hub token.
func (a *AgentHubTokens) MCPConfig(name string) (MCPConfig, error) {
	var path, role, toolsJSON string
	err := a.DB.QueryRow(`SELECT file_path, role, tools FROM hub_agent_tokens WHERE name=?`, name).Scan(&path, &role, &toolsJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return MCPConfig{}, auth.Coded("NOT_FOUND", "hub token %s", name)
	}
	if err != nil {
		return MCPConfig{}, err
	}
	return MCPConfig{Name: name, Endpoint: a.Endpoint, TokenFile: path, Role: role, Tools: unmarshalTools(toolsJSON)}, nil
}

func writeTokenFile(path, token string) error {
	// 0700/0600 plus an owner-only DACL on Windows: this scopes honest agents
	// and other OS users, not processes of the same user (see daemon/auth).
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		return err
	}
	return auth.SetOwnerOnly(path)
}

func marshalTools(tools []string) string {
	if len(tools) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(tools)
	return string(b)
}

func unmarshalTools(raw string) []string {
	var tools []string
	_ = json.Unmarshal([]byte(raw), &tools)
	return tools
}

// tokenPattern matches the printed hub token (cw_ + hex), never a prompt line.
var tokenPattern = regexp.MustCompile(`cw_[0-9a-fA-F]{16,}`)

// CLIMint mints a token through the craftwire CLI.
func CLIMint(ctx context.Context, name, role string, tools []string) (string, error) {
	args := []string{"craftwire@0.11.2", "token", "add", name, "--role", role}
	if len(tools) > 0 {
		args = append(args, "--tools", strings.Join(tools, ","))
	}
	out, err := runNPX(ctx, args...)
	if err != nil {
		return "", fmt.Errorf("craftwire token add: %w: %s", err, strings.TrimSpace(string(out)))
	}
	token := tokenPattern.FindString(string(out))
	if token == "" {
		return "", fmt.Errorf("craftwire token add printed no token")
	}
	return token, nil
}

// CLIInvalidate removes a token through the craftwire CLI.
func CLIInvalidate(ctx context.Context, name string) error {
	out, err := runNPX(ctx, "craftwire@0.11.2", "token", "remove", name)
	if err != nil {
		return fmt.Errorf("craftwire token remove: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func runNPX(ctx context.Context, args ...string) ([]byte, error) {
	if runtime.GOOS == "windows" {
		return exec.CommandContext(ctx, "cmd.exe", append([]string{"/c", "npx"}, args...)...).CombinedOutput()
	}
	return exec.CommandContext(ctx, "npx", args...).CombinedOutput()
}
