package sessions

import (
	"context"
	"strings"
	"time"
)

// Clock is the sweeper clock seam; tests inject a fixed time, nil means now.
type Clock func() time.Time

// Cleaner applies instance cleanup policy. *instance.Cleanup implements it.
type Cleaner interface {
	ApplyForSession(ctx context.Context, s Session) error
	ApplyDue(ctx context.Context) error
}

// Sweeper expires stale sessions and applies their instances' cleanup policy.
type Sweeper struct {
	sessions *SessionManager
	cleaner  Cleaner
	Clock    Clock // nil = time.Now
}

// NewSweeper builds a sweeper over the session manager and a cleaner.
func NewSweeper(m *SessionManager, cleaner Cleaner) *Sweeper {
	return &Sweeper{sessions: m, cleaner: cleaner, Clock: time.Now}
}

// RunOnce performs one sweep: close expired sessions, apply every ended
// session's policy, then apply TTL/idle policies. Deferred destroys stay ended
// and are re-checked on the next sweep, so a player-online instance is never
// destroyed.
func (s *Sweeper) RunOnce(ctx context.Context) error {
	if _, err := s.sessions.ExpireSweep(); err != nil {
		return err
	}
	ended, err := s.endedSessions(ctx)
	if err != nil {
		return err
	}
	for _, sess := range ended {
		if err := s.cleaner.ApplyForSession(ctx, sess); err != nil {
			return err
		}
	}
	return s.cleaner.ApplyDue(ctx)
}

// endedSessions lists agent sessions that still own live temporary instances
// but are no longer open: closed, lease-expired, or removed by a credential
// revocation (the sessions row cascades away, the owner string does not).
func (s *Sweeper) endedSessions(ctx context.Context) ([]Session, error) {
	now := time.Now()
	if s.Clock != nil {
		now = s.Clock()
	}
	rows, err := s.sessions.db.QueryContext(ctx, `SELECT i.owner FROM instances i
		WHERE i.category = 'temporary' AND i.state <> 'DELETED' AND i.owner LIKE 'agent:%'
		  AND NOT EXISTS (SELECT 1 FROM sessions s
		      WHERE (s.id = i.session_id OR s.owner = i.owner)
		        AND s.closed_at IS NULL AND s.lease_expires_at >= ?)
		GROUP BY i.owner ORDER BY i.owner`, now.UTC().Format(tsFormat))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		var owner string
		if err := rows.Scan(&owner); err != nil {
			return nil, err
		}
		if sess, ok := sessionFromOwner(owner); ok {
			out = append(out, sess)
		}
	}
	return out, rows.Err()
}

// sessionFromOwner splits agent:<credential>:<session>.
func sessionFromOwner(owner string) (Session, bool) {
	parts := strings.SplitN(owner, ":", 3)
	if len(parts) != 3 || parts[0] != "agent" {
		return Session{}, false
	}
	return Session{ID: parts[2], CredentialID: parts[1], Owner: owner}, true
}
