package instance

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"mctest/internal/daemon/auth"
	"mctest/internal/daemon/sessions"
)

// Clock is the cleanup clock seam; tests inject a fixed time, nil means now.
type Clock func() time.Time

const (
	defaultTempTTL        = 8 * time.Hour
	defaultIdleTimeout    = 30 * time.Minute
	defaultPlayerRecheck  = 30 * time.Second
	defaultIdlePlayerPoll = 60 * time.Second
)

// CleanupConfig is the cleanup sweeper's settings and its process/console seams.
type CleanupConfig struct {
	Clock Clock // nil = time.Now

	// TempTTL / IdleTimeout bound a `timeout` instance (config
	// temp_ttl_hours 8 h / idle_timeout_minutes 30 min).
	TempTTL     time.Duration
	IdleTimeout time.Duration

	// PlayerRecheck is how often a deferred destroy is re-checked
	// (config cleanup_player_recheck_seconds, 30 s).
	PlayerRecheck time.Duration
	// IdlePlayerPoll is the console `list` cadence while idle is evaluated
	// (config idle_player_poll_seconds, 60 s).
	IdlePlayerPoll time.Duration

	// Players is the player-presence seam: tests inject it, production reads
	// the log and cross-checks the console list.
	Players func(instanceID string) (int, error)
	// List runs one console `list` and returns its output. Nil means the
	// console is unavailable, so presence is unknown while the server runs.
	List func(ctx context.Context, instanceID string) (string, error)
}

// Cleanup applies instance cleanup policies on session end, TTL and idle.
// It is the only place that turns a policy into an outcome, so every trigger
// (session end, TTL, idle, retry) produces the same documented result.
type Cleanup struct {
	lc  *Lifecycle
	db  *sql.DB
	cfg CleanupConfig
}

// NewCleanup builds a cleanup applier over the store and the lifecycle.
func NewCleanup(db *sql.DB, lc *Lifecycle, cfg CleanupConfig) *Cleanup {
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	if cfg.TempTTL == 0 {
		cfg.TempTTL = defaultTempTTL
	}
	if cfg.IdleTimeout == 0 {
		cfg.IdleTimeout = defaultIdleTimeout
	}
	if cfg.PlayerRecheck == 0 {
		cfg.PlayerRecheck = defaultPlayerRecheck
	}
	if cfg.IdlePlayerPoll == 0 {
		cfg.IdlePlayerPoll = defaultIdlePlayerPoll
	}
	return &Cleanup{lc: lc, db: db, cfg: cfg}
}

func (c *Cleanup) now() time.Time { return c.cfg.Clock() }

// DefaultPolicy is R29's default by category and owner: persistent instances
// are never auto-deleted, agent temporary instances time out, and user/admin
// temporary instances are preserved until explicitly destroyed.
func DefaultPolicy(category Category, owner string) Policy {
	switch category {
	case Persistent:
		return ""
	case Temporary:
		if strings.HasPrefix(owner, "agent:") {
			return Timeout
		}
		return PreserveManual
	}
	return ""
}

// policyOf resolves the instance's policy, falling back to the R29 default for
// rows created before the policy was persisted.
func (c *Cleanup) policyOf(inst Instance) Policy {
	if inst.CleanupPolicy != "" {
		return inst.CleanupPolicy
	}
	return DefaultPolicy(inst.Category, inst.Owner)
}

// ApplyForSession applies one ended session's cleanup policy to its instances.
// It is idempotent: an instance already DELETED is skipped, and an interrupted
// destroy is resumed rather than duplicated.
func (c *Cleanup) ApplyForSession(ctx context.Context, sess sessions.Session) error {
	ids, err := c.sessionInstanceIDs(ctx, sess)
	if err != nil {
		return err
	}
	for _, id := range ids {
		inst, err := loadInstance(ctx, c.db, id)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if inst.State == DELETED {
			continue
		}
		if inst.State == CLEANUP || inst.State == CLEANUP_FAILED {
			// A destroy is already recorded: resume it, never start another.
			if err := c.resumeDestroy(ctx, inst); err != nil {
				return err
			}
			continue
		}
		switch c.policyOf(inst) {
		case Immediate:
			if err := c.destroyPlayerSafe(ctx, inst); err != nil {
				return err
			}
		case PreserveOnFailure:
			// Kept for inspection; TTL is its only automatic deletion.
			continue
		default:
			// timeout is bounded by TTL/idle in ApplyDue; preserve-manual and
			// persistent instances are never auto-deleted on session end.
			continue
		}
	}
	return nil
}

// ApplyDue applies TTL/idle policies and resumes interrupted cleanups. The
// idle clock is the time since the last console execution or player presence:
// log reads and session leases never touch last_activity_at.
func (c *Cleanup) ApplyDue(ctx context.Context) error {
	ids, err := c.temporaryIDs(ctx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		inst, err := loadInstance(ctx, c.db, id)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if inst.State == DELETED {
			continue
		}
		if inst.State == CLEANUP || inst.State == CLEANUP_FAILED {
			if err := c.resumeDestroy(ctx, inst); err != nil {
				return err
			}
			continue
		}
		switch c.policyOf(inst) {
		case Timeout:
			due, err := c.timeoutDue(ctx, inst)
			if err != nil {
				return err
			}
			if !due {
				continue
			}
		case PreserveOnFailure:
			if !c.ttlDue(inst) {
				continue
			}
		default:
			continue
		}
		if err := c.destroyPlayerSafe(ctx, inst); err != nil {
			return err
		}
	}
	return nil
}

// ObservePlayers returns the connected player count, or an error when it
// cannot be determined (destruction must then defer, never assume zero).
// A server that is not running has no players - unless a process handle is
// still tracked (a failed stop leaves FAILED with a live process), in which
// case liveness is unconfirmed and presence is unknown.
func (c *Cleanup) ObservePlayers(ctx context.Context, instanceID string) (int, error) {
	inst, err := loadInstance(ctx, c.db, instanceID)
	if err != nil {
		return 0, err
	}
	if !running(inst.State) {
		if c.lc != nil && c.lc.HasProcess(instanceID) {
			return 0, fmt.Errorf("player count unknown: instance %s is %s with a live process", instanceID, inst.State)
		}
		return 0, nil
	}
	if c.cfg.Players != nil {
		return c.cfg.Players(instanceID)
	}
	fromLog, err := logPlayers(filepath.Join(inst.Dir, "server", "logs", "latest.log"))
	if err != nil {
		return 0, fmt.Errorf("player count unknown: %w", err)
	}
	if c.cfg.List == nil {
		return 0, errors.New("player count unknown: console unavailable")
	}
	out, err := c.cfg.List(ctx, instanceID)
	if err != nil {
		return 0, fmt.Errorf("player count unknown: %w", err)
	}
	fromList, err := listPlayers(out)
	if err != nil {
		return 0, err
	}
	if fromLog != fromList {
		return 0, fmt.Errorf("player count unknown: log shows %d, console list shows %d", fromLog, fromList)
	}
	return fromList, nil
}

// destroyPlayerSafe defers while players are online or the count is unknown.
func (c *Cleanup) destroyPlayerSafe(ctx context.Context, inst Instance) error {
	n, err := c.ObservePlayers(ctx, inst.ID)
	if err != nil || n > 0 {
		// Re-checked next sweep (cleanup_player_recheck_seconds); never
		// treated as zero.
		return nil
	}
	return c.destroy(ctx, inst)
}

// destroy drives the recorded destroy intent. It runs as the daemon itself and
// reuses the lifecycle's durable intent, so a retry resumes one operation.
func (c *Cleanup) destroy(ctx context.Context, inst Instance) error {
	ctx = auth.WithInternalPrincipal(ctx, "cleanup-sweeper")
	var err error
	if inst.State == CLEANUP || inst.State == CLEANUP_FAILED {
		_, err = c.lc.ResumeDestroy(ctx, inst.ID)
	} else {
		_, err = c.lc.Destroy(ctx, inst.ID)
	}
	return err
}

// resumeDestroy completes a recorded destroy only once no process is still
// tracked: a CLEANUP row with a live handle must not delete its files (or the
// world of a running server).
func (c *Cleanup) resumeDestroy(ctx context.Context, inst Instance) error {
	if c.lc != nil && c.lc.HasProcess(inst.ID) {
		return nil
	}
	return c.destroy(ctx, inst)
}

// timeoutDue reports whether a timeout instance reached its TTL or its idle
// window. The idle clock is the time since the last console execution or
// player presence, so presence observed here resets it; an unknown count
// defers.
func (c *Cleanup) timeoutDue(ctx context.Context, inst Instance) (bool, error) {
	if c.ttlDue(inst) {
		return true, nil
	}
	if inst.LastActivity.IsZero() || c.now().Sub(inst.LastActivity) < c.cfg.IdleTimeout {
		return false, nil
	}
	n, err := c.ObservePlayers(ctx, inst.ID)
	if err != nil {
		return false, nil
	}
	if n > 0 {
		// Presence resets idle. Run as the daemon: the sweeper has no principal.
		touch := auth.WithInternalPrincipal(ctx, "cleanup-sweeper")
		if err := c.lc.RecordActivity(touch, inst.ID); err != nil {
			return false, err
		}
		return false, nil
	}
	return true, nil
}

func (c *Cleanup) ttlDue(inst Instance) bool {
	return !inst.ExpiresAt.IsZero() && !c.now().Before(inst.ExpiresAt)
}

func (c *Cleanup) sessionInstanceIDs(ctx context.Context, sess sessions.Session) ([]string, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT id FROM instances
		WHERE state <> 'DELETED' AND category = 'temporary'
		  AND (owner = ? OR (session_id IS NOT NULL AND session_id = ?))
		ORDER BY created_at, id`, sess.Owner, sess.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (c *Cleanup) temporaryIDs(ctx context.Context) ([]string, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT id FROM instances
		WHERE category = 'temporary' AND state <> 'DELETED' ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func running(st State) bool { return st == READY || st == STARTING }

var presenceLine = regexp.MustCompile(`^(\S+) (joined|left) the game\s*$`)

// logPlayers counts players from the server log's join/leave lines. A missing
// log means no recorded joins yet.
func logPlayers(path string) (int, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	online := map[string]bool{}
	for _, line := range strings.Split(string(data), "\n") {
		// Only the message after the log prefix counts, and chat lines
		// ("<player> ...") are never events: a player typing "joined the
		// game" must not become a phantom online player that blocks cleanup.
		i := strings.Index(line, "]: ")
		if i < 0 {
			continue
		}
		msg := line[i+3:]
		if strings.HasPrefix(msg, "<") {
			continue
		}
		m := presenceLine.FindStringSubmatch(msg)
		if m == nil {
			continue
		}
		if m[2] == "joined" {
			online[m[1]] = true
		} else {
			delete(online, m[1])
		}
	}
	return len(online), nil
}

// listPlayers parses the console `list` output
// ("There are 2 of a max of 20 players online: Steve, Alex").
func listPlayers(out string) (int, error) {
	i := strings.LastIndex(out, "online:")
	if i < 0 {
		return 0, fmt.Errorf("player count unknown: unreadable list output %q", strings.TrimSpace(out))
	}
	rest := strings.TrimSpace(out[i+len("online:"):])
	if rest == "" {
		return 0, nil
	}
	return len(strings.Split(rest, ",")), nil
}
