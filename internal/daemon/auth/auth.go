// Package auth owns credentials, the Principal contract and the HTTP
// middleware that turns a bearer token into a Principal.
//
// Security boundary (deliberate, documented): token files are protected by
// the user's profile ACL, which defends against OTHER OS users - not against
// arbitrary processes running as the SAME Windows user. Within one user
// account, credentials scope honest agents and provide audit attribution,
// not isolation. The MCP proxy receives only its own token file, never the
// admin token or data-root secrets.
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Credential is an authenticated client identity.
type Credential struct {
	ID         string
	Class      string // "admin" or "agent"
	Name       string
	AllowBuild bool
	ExpiresAt  *time.Time
}

// Authenticator verifies bearer tokens against hashed credentials.
type Authenticator struct {
	db       *sql.DB
	tokenDir string

	// OnRevoke, when set, runs after a credential is revoked: derived
	// credentials (hub tokens) are invalidated together with it.
	OnRevoke func(credentialID string) error
	// OnStreamCancel, when set, terminates live WebSocket streams opened by a
	// credential that is being revoked or rotated.
	OnStreamCancel func(credentialID string)
	// AgentTTL, when > 0, expires credentials minted by MintAgent after it
	// (config agent_credential_ttl_days).
	AgentTTL time.Duration
}

// HashToken is the only form a token takes at rest.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// NewAuthenticator prepares the token directory and reconciles the ui/cli
// admin credentials with their token files, creating them on first run. The
// token files are the source of truth; an existing token is never overwritten.
func NewAuthenticator(db *sql.DB, tokenDir string) (*Authenticator, error) {
	a := &Authenticator{db: db, tokenDir: tokenDir}
	agentsDir := filepath.Join(tokenDir, "agents")
	if err := os.MkdirAll(agentsDir, 0o700); err != nil {
		return nil, err
	}
	// On Windows perm bits are a no-op: lock the credentials dir and the
	// agents dir to the current user only. Protect the child (agents) dir
	// before the parent (credentials) dir: once the parent's DACL is made
	// owner-only and protected, SetNamedSecurityInfo on an existing child
	// fails with access-denied.
	if err := SetOwnerOnly(agentsDir); err != nil {
		return nil, err
	}
	if err := SetOwnerOnly(tokenDir); err != nil {
		return nil, err
	}
	// Reconcile the admin credentials with their token files. The FILES are the
	// source of truth: a mirror rebuild leaves them behind an empty DB, and a
	// crash between Rotate's file write and row update must never lock the
	// admin out. When both exist and disagree, the row is updated to the file.
	for _, admin := range []struct{ id, name string }{{"ui", "desktop-ui"}, {"cli", "cli"}} {
		file := filepath.Join(tokenDir, admin.id+".token")
		b, ferr := os.ReadFile(file)
		var rowHash string
		rerr := a.db.QueryRow(`SELECT token_sha256 FROM credentials WHERE id = ?`, admin.id).Scan(&rowHash)
		if rerr != nil && !errors.Is(rerr, sql.ErrNoRows) {
			return nil, rerr
		}
		switch {
		case ferr == nil:
			token := strings.TrimSpace(string(b))
			if token == "" {
				return nil, errors.New("admin token file is empty: " + file)
			}
			switch {
			case errors.Is(rerr, sql.ErrNoRows):
				// Mirror rebuild: the file survived, the row did not.
				if _, err := a.db.Exec(`INSERT INTO credentials(id, class, name, allow_build, token_sha256, expires_at)
					VALUES (?,?,?,1,?,NULL)`, admin.id, "admin", admin.name, HashToken(token)); err != nil {
					return nil, err
				}
			case rowHash != HashToken(token):
				if _, err := a.db.Exec(`UPDATE credentials SET token_sha256 = ? WHERE id = ?`, HashToken(token), admin.id); err != nil {
					return nil, err
				}
			}
		case !os.IsNotExist(ferr):
			return nil, ferr
		case errors.Is(rerr, sql.ErrNoRows):
			token, err := a.insertCredential(admin.id, "admin", admin.name, true, nil)
			if err != nil {
				return nil, err
			}
			if err := writeTokenFile(file, token); err != nil {
				return nil, err
			}
		default:
			// Row without a token file (crash between INSERT and write): rotate
			// the token so the daemon can start instead of dying on a conflict.
			token, err := randomToken()
			if err != nil {
				return nil, err
			}
			if _, err := a.db.Exec(`UPDATE credentials SET token_sha256 = ? WHERE id = ?`, HashToken(token), admin.id); err != nil {
				return nil, err
			}
			if err := writeTokenFile(file, token); err != nil {
				return nil, err
			}
		}
	}
	return a, nil
}

// writeTokenFile persists a token and restricts it to the current user.
func writeTokenFile(file, token string) error {
	if err := os.WriteFile(file, []byte(token+"\n"), 0o600); err != nil {
		return err
	}
	return SetOwnerOnly(file)
}

// BootstrapAdmin re-creates an admin credential row from an existing token
// file (mirror rebuild leaves the files but an empty DB, which locked every
// admin call out) and fills a missing token file from an existing row's hash
// path only when the file is absent: insert-or-ignore so a healthy daemon is a
// no-op.
func (a *Authenticator) BootstrapAdmin(id string) error {
	file := filepath.Join(a.tokenDir, id+".token")
	b, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	token := strings.TrimSpace(string(b))
	_, err = a.db.Exec(`INSERT OR IGNORE INTO credentials(id, class, name, allow_build, token_sha256, expires_at)
		VALUES (?,?,?,1,?,NULL)`, id, "admin", id, HashToken(token))
	return err
}

func randomToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func (a *Authenticator) insertCredential(id, class, name string, allowBuild bool, expiresAt *time.Time) (string, error) {
	token, err := randomToken()
	if err != nil {
		return "", err
	}
	var exp any
	if expiresAt != nil {
		exp = expiresAt.UTC().Format(time.RFC3339Nano)
	}
	if _, err := a.db.Exec(`INSERT INTO credentials(id, class, name, allow_build, token_sha256, expires_at)
		VALUES (?,?,?,?,?,?)`, id, class, name, allowBuild, HashToken(token), exp); err != nil {
		if isUniqueViolation(err) {
			return "", Coded("CONFLICT", "%s %q already exists", class, name)
		}
		return "", err
	}
	return token, nil
}

// isUniqueViolation recognizes the SQLite driver's duplicate-key errors so
// callers can answer 409 CONFLICT instead of a bare 500 INTERNAL (#182).
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint") ||
		strings.Contains(msg, "sqlite_constraint_unique") ||
		strings.Contains(msg, "primary key must be unique")
}

// validAgentName keeps credential names out of the filesystem and out of
// owner strings: no path separators, no colon (owner prefix ambiguity), no dots
// alone.
func validAgentName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == '-':
		case c == '.':
			if name == "." || name == ".." {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// MintAgent creates an agent credential and writes its token file. The
// caller (admin) decides the name and whether it may run project builds.
func (a *Authenticator) MintAgent(name string, allowBuild bool) (string, error) {
	if !validAgentName(name) {
		return "", Coded("INVALID_REQUEST", "agent name %q must be 1-64 chars of [A-Za-z0-9._-] and never a path separator", name)
	}
	id := "agent-" + name
	var expiresAt *time.Time
	if a.AgentTTL > 0 {
		ts := time.Now().Add(a.AgentTTL)
		expiresAt = &ts
	}
	token, err := a.insertCredential(id, "agent", name, allowBuild, expiresAt)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(a.tokenDir, "agents", name+".token"), []byte(token+"\n"), 0o600); err != nil {
		return "", err
	}
	if err := SetOwnerOnly(filepath.Join(a.tokenDir, "agents", name+".token")); err != nil {
		return "", err
	}
	return token, nil
}

// ListCredentials returns every credential's metadata (never the token).
func (a *Authenticator) ListCredentials() ([]Credential, error) {
	rows, err := a.db.Query(`SELECT id, class, name, allow_build, expires_at FROM credentials ORDER BY class, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Credential{}
	for rows.Next() {
		var c Credential
		var exp sql.NullString
		if err := rows.Scan(&c.ID, &c.Class, &c.Name, &c.AllowBuild, &exp); err != nil {
			return nil, err
		}
		if exp.Valid {
			if ts, err := time.Parse(time.RFC3339Nano, exp.String); err == nil {
				c.ExpiresAt = &ts
			}
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Verify turns a bearer token into a Credential. Expired credentials fail.
func (a *Authenticator) Verify(token string) (Credential, error) {
	var c Credential
	var exp sql.NullString
	err := a.db.QueryRow(`SELECT id, class, name, allow_build, expires_at FROM credentials WHERE token_sha256 = ?`,
		HashToken(token)).Scan(&c.ID, &c.Class, &c.Name, &c.AllowBuild, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return Credential{}, Coded("UNAUTHORIZED", "unknown token")
	}
	if err != nil {
		return Credential{}, err
	}
	if exp.Valid {
		ts, err := time.Parse(time.RFC3339Nano, exp.String)
		if err != nil {
			return Credential{}, err
		}
		if time.Now().After(ts) {
			return Credential{}, Coded("UNAUTHORIZED", "credential expired")
		}
	}
	return c, nil
}

// credentialStillExists is the redeem-time revalidation: a revoked credential
// (row deleted) must not redeem tickets or hold live streams.
func (a *Authenticator) CredentialStillExists(p Principal) error {
	var n int
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM credentials WHERE id = ?`, p.CredentialID).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return Coded("UNAUTHORIZED", "credential revoked")
	}
	if p.Class == "agent" && p.SessionID != "" {
		var open int
		if err := a.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE id = ? AND credential_id = ? AND closed_at IS NULL`,
			p.SessionID, p.CredentialID).Scan(&open); err != nil {
			return err
		}
		if open == 0 {
			return Coded("UNAUTHORIZED", "session closed")
		}
	}
	return nil
}

// Revoke deletes a credential, closes its live sessions and removes its token
// file (admin tokens included - revoking ui/cli means editing files on disk).
// The OnRevoke hook invalidates derived credentials (hub tokens) as well.
func (a *Authenticator) Revoke(id string) error {
	// Read class/name BEFORE the delete: the token file path needs them, and
	// after the row is gone only the id-based fallback remains.
	var class, name string
	_ = a.db.QueryRow(`SELECT class, name FROM credentials WHERE id = ?`, id).Scan(&class, &name)
	if err := a.closeSessions(id); err != nil {
		return err
	}
	if _, err := a.db.Exec(`DELETE FROM credentials WHERE id = ?`, id); err != nil {
		return err
	}
	if err := a.removeTokenFile(id, class, name); err != nil {
		return err
	}
	if a.OnRevoke != nil {
		return a.OnRevoke(id)
	}
	return nil
}

// Rotate replaces the credential's token: old token stops working, sessions
// are closed, the new token is written to the same file. Returns the new token.
func (a *Authenticator) Rotate(id string) (string, error) {
	token, err := randomToken()
	if err != nil {
		return "", err
	}
	if err := a.closeSessions(id); err != nil {
		return "", err
	}
	var class, name string
	if err := a.db.QueryRow(`SELECT class, name FROM credentials WHERE id = ?`, id).Scan(&class, &name); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", Coded("NOT_FOUND", "credential %s", id)
		}
		return "", err
	}
	file := filepath.Join(a.tokenDir, id+".token")
	if class == "agent" {
		file = filepath.Join(a.tokenDir, "agents", name+".token")
	}
	// Write the file before the row: startup treats the file as the source of
	// truth, so a crash between the two writes converges on the NEW token
	// instead of reverting the row and silently undoing the rotation.
	if err := os.WriteFile(file, []byte(token+"\n"), 0o600); err != nil {
		return "", err
	}
	if _, err := a.db.Exec(`UPDATE credentials SET token_sha256 = ? WHERE id = ?`, HashToken(token), id); err != nil {
		return "", err
	}
	return token, nil
}

func (a *Authenticator) closeSessions(credentialID string) error {
	// End live streams too: a closed session or a revoked/rotated credential
	// must not keep receiving console output and events.
	if a.OnStreamCancel != nil {
		a.OnStreamCancel(credentialID)
	}
	_, err := a.db.Exec(`UPDATE sessions SET closed_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE credential_id = ? AND closed_at IS NULL`, credentialID)
	return err
}

func (a *Authenticator) removeTokenFile(id, class, name string) error {
	if class == "agent" && name != "" {
		os.Remove(filepath.Join(a.tokenDir, "agents", name+".token"))
		return nil
	}
	if class != "" {
		os.Remove(filepath.Join(a.tokenDir, id+".token"))
		return nil
	}
	// Row already deleted: best-effort by id.
	os.Remove(filepath.Join(a.tokenDir, id+".token"))
	return nil
}

// TokenDir exposes the credential file root (clients read their own file).
func (a *Authenticator) TokenDir() string { return a.tokenDir }
