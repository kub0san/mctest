// Package sessions owns authoritative agent-session records: registered by
// the MCP proxy, renewed implicitly by activity, closed on proxy exit, and
// expired by a lease sweeper. Ownership and cleanup policy hang off these rows.
package sessions

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"

	"mctest/internal/daemon/auth"
)

// Session is one agent session. The owner id is
// agent:<credential-id>:<session-id> and is derived, never self-claimed.
type Session struct {
	ID             string
	CredentialID   string
	ExternalID     string
	Owner          string
	LeaseExpiresAt time.Time
	ClosedAt       *time.Time
}

// SessionManager reads and writes session rows.
type SessionManager struct {
	db    *sql.DB
	lease time.Duration
}

// NewSessionManager builds a manager; leaseMinutes is the lease length
// (config session_lease_minutes, default 10).
func NewSessionManager(db *sql.DB, leaseMinutes int) *SessionManager {
	return &SessionManager{db: db, lease: time.Duration(leaseMinutes) * time.Minute}
}

func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

const tsFormat = "2006-01-02T15:04:05.000Z07:00"

// Register creates a session for an agent credential. externalID is the
// harness's id (OPENCODE_SESSION_ID) kept as metadata only - it is never the
// authoritative session id.
func (m *SessionManager) Register(cred auth.Credential, externalID string) (Session, error) {
	id, err := newID()
	if err != nil {
		return Session{}, err
	}
	s := Session{
		ID:             id,
		CredentialID:   cred.ID,
		ExternalID:     externalID,
		Owner:          "agent:" + cred.ID + ":" + id,
		LeaseExpiresAt: time.Now().Add(m.lease),
	}
	_, err = m.db.Exec(`INSERT INTO sessions(id, credential_id, external_id, owner, lease_expires_at)
		VALUES (?,?,?,?,?)`, s.ID, s.CredentialID, s.ExternalID, s.Owner, s.LeaseExpiresAt.UTC().Format(tsFormat))
	if err != nil {
		return Session{}, err
	}
	return s, nil
}

// Touch renews the lease after authenticated activity. A closed or already
// expired session is never revived: the sweeper may not have run yet, but the
// lease is authoritative.
func (m *SessionManager) Touch(id string) error {
	now := time.Now()
	res, err := m.db.Exec(`UPDATE sessions SET last_seen_at = strftime('%Y-%m-%dT%H:%M:%fZ','now'), lease_expires_at = ?
		WHERE id = ? AND closed_at IS NULL AND lease_expires_at >= ?`,
		now.Add(m.lease).UTC().Format(tsFormat), id, now.UTC().Format(tsFormat))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return auth.Coded("UNAUTHORIZED", "session is closed or expired")
	}
	return nil
}

// Close marks the session closed (graceful proxy exit).
func (m *SessionManager) Close(id string) error {
	_, err := m.db.Exec(`UPDATE sessions SET closed_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE id = ? AND closed_at IS NULL`, id)
	return err
}

// closeExpired closes an open session only if its lease still lies before the
// sweep's cutoff. Touch renews lease_expires_at under the same database, so the
// sweeper cannot close a session renewed after its SELECT (#160).
func (m *SessionManager) closeExpired(id string, cutoff time.Time) (bool, error) {
	res, err := m.db.Exec(`UPDATE sessions SET closed_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE id = ? AND closed_at IS NULL AND lease_expires_at < ?`,
		id, cutoff.UTC().Format(tsFormat))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// Get returns the session row as recorded, including closed or expired ones:
// callers that enforce ownership (touch/close) must see the row even after its
// lease ended.
func (m *SessionManager) Get(id string) (Session, error) {
	var s Session
	var lease string
	var closed sql.NullString
	err := m.db.QueryRow(`SELECT id, credential_id, COALESCE(external_id,''), owner, lease_expires_at, closed_at
		FROM sessions WHERE id = ?`, id).Scan(&s.ID, &s.CredentialID, &s.ExternalID, &s.Owner, &lease, &closed)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, auth.Coded("NOT_FOUND", "unknown session")
	}
	if err != nil {
		return Session{}, err
	}
	s.LeaseExpiresAt, _ = time.Parse(tsFormat, lease)
	if closed.Valid {
		if ts, err := time.Parse(tsFormat, closed.String); err == nil {
			s.ClosedAt = &ts
		}
	}
	return s, nil
}

// Validate returns an open, unexpired session or an error.
func (m *SessionManager) Validate(id string) (Session, error) {
	var s Session
	var lease string
	var closed sql.NullString
	err := m.db.QueryRow(`SELECT id, credential_id, COALESCE(external_id,''), owner, lease_expires_at, closed_at
		FROM sessions WHERE id = ?`, id).Scan(&s.ID, &s.CredentialID, &s.ExternalID, &s.Owner, &lease, &closed)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, auth.Coded("UNAUTHORIZED", "unknown session")
	}
	if err != nil {
		return Session{}, err
	}
	if closed.Valid {
		return Session{}, auth.Coded("UNAUTHORIZED", "session closed")
	}
	exp, err := time.Parse(tsFormat, lease)
	if err != nil {
		return Session{}, err
	}
	if time.Now().After(exp) {
		return Session{}, auth.Coded("UNAUTHORIZED", "session lease expired")
	}
	s.LeaseExpiresAt = exp
	return s, nil
}

// ExpireSweep closes and returns every open session whose lease has passed.
// Callers apply each instance's cleanup policy to the returned owners.
func (m *SessionManager) ExpireSweep() ([]Session, error) {
	cutoff := time.Now()
	rows, err := m.db.Query(`SELECT id, credential_id, COALESCE(external_id,''), owner, lease_expires_at
		FROM sessions WHERE closed_at IS NULL AND lease_expires_at < ?`, cutoff.UTC().Format(tsFormat))
	if err != nil {
		return nil, err
	}
	var out []Session
	for rows.Next() {
		var s Session
		var lease string
		if err := rows.Scan(&s.ID, &s.CredentialID, &s.ExternalID, &s.Owner, &lease); err != nil {
			rows.Close()
			return nil, err
		}
		s.LeaseExpiresAt, _ = time.Parse(tsFormat, lease)
		out = append(out, s)
	}
	rows.Close()
	closed := make([]Session, 0, len(out))
	for _, s := range out {
		ok, err := m.closeExpired(s.ID, cutoff)
		if err != nil {
			return nil, err
		}
		if ok {
			closed = append(closed, s)
		}
	}
	return closed, nil
}

// List returns session rows, open and closed, ordered by id. A non-empty
// credentialID restricts the result to that credential's sessions.
func (m *SessionManager) List(credentialID string) ([]Session, error) {
	query := `SELECT id, credential_id, COALESCE(external_id,''), owner, lease_expires_at, closed_at
		FROM sessions`
	args := []any{}
	if credentialID != "" {
		query += ` WHERE credential_id = ?`
		args = append(args, credentialID)
	}
	rows, err := m.db.Query(query+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		var s Session
		var lease string
		var closed sql.NullString
		if err := rows.Scan(&s.ID, &s.CredentialID, &s.ExternalID, &s.Owner, &lease, &closed); err != nil {
			return nil, err
		}
		s.LeaseExpiresAt, _ = time.Parse(tsFormat, lease)
		if closed.Valid {
			if ts, err := time.Parse(tsFormat, closed.String); err == nil {
				s.ClosedAt = &ts
			}
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
