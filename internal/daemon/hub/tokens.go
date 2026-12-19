package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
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
}

// NewAgentHubTokens builds the production instance: tokens are minted through
// the craftwire CLI and stored under dataRoot/credentials/hub/agents.
func NewAgentHubTokens(db *sql.DB, dataRoot, endpoint string) *AgentHubTokens {
	return &AgentHubTokens{
		DB:         db,
		DataRoot:   dataRoot,
		Endpoint:   endpoint,
		Mint:       CLIMint,
		Invalidate: CLIInvalidate,
	}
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

// Issue mints one agent token, writes its file and records the metadata.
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
	name := cred.Name
	var exists int
	if err := a.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM hub_agent_tokens WHERE name=?`, name).Scan(&exists); err != nil {
		return Issued{}, err
	}
	if exists > 0 {
		return Issued{}, auth.Coded("CONFLICT", "hub token for %s already exists: rotate it", name)
	}

	token, err := a.mint(ctx, name, role, tools)
	if err != nil {
		return Issued{}, err
	}
	path := a.TokenFile(name)
	if err := writeTokenFile(path, token); err != nil {
		return Issued{}, err
	}
	if _, err := a.DB.ExecContext(ctx, `INSERT INTO hub_agent_tokens(name, credential_id, role, tools, token_sha256, file_path, created_at)
		VALUES (?,?,?,?,?,?,?)`,
		name, cred.ID, role, marshalTools(tools), auth.HashToken(token), path,
		time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		os.Remove(path)
		return Issued{}, err
	}
	return Issued{Name: name, Token: token, Path: path, Role: role, Tools: tools}, nil
}

// Rotate replaces the agent's token: the old one is removed at the hub and no
// longer verifies locally; the new one is written to the same file.
func (a *AgentHubTokens) Rotate(ctx context.Context, name string) (Issued, error) {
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
	if a.Invalidate != nil {
		if err := a.Invalidate(ctx, name); err != nil {
			return Issued{}, fmt.Errorf("HUB_TOKEN_ROTATE: %w", err)
		}
	}
	token, err := a.mint(ctx, name, role, tools)
	if err != nil {
		return Issued{}, err
	}
	if err := writeTokenFile(path, token); err != nil {
		return Issued{}, err
	}
	if _, err := a.DB.ExecContext(ctx, `UPDATE hub_agent_tokens SET token_sha256=?, rotated_at=? WHERE name=?`,
		auth.HashToken(token), time.Now().UTC().Format(time.RFC3339Nano), name); err != nil {
		return Issued{}, err
	}
	return Issued{Name: name, Token: token, Path: path, Role: role, Tools: tools}, nil
}

// Revoke removes the agent's hub token. It is idempotent: an unknown name is
// not an error (it may already have been revoked with its credential).
func (a *AgentHubTokens) Revoke(ctx context.Context, name string) error {
	var path string
	err := a.DB.QueryRowContext(ctx, `SELECT file_path FROM hub_agent_tokens WHERE name=?`, name).Scan(&path)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if a.Invalidate != nil {
		if err := a.Invalidate(ctx, name); err != nil {
			// Keep the row so a retry can still invalidate the hub copy.
			return fmt.Errorf("HUB_TOKEN_REVOKE: %w", err)
		}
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
