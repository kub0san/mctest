package instance

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mctest/internal/daemon/sessions"
)

func fixedClock(at time.Time) Clock { return func() time.Time { return at } }

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func appendTestFile(t *testing.T, path, content string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(content); err != nil {
		t.Fatal(err)
	}
}

func seedExpiry(t *testing.T, db *sql.DB, id string, expires, lastActivity time.Time) {
	t.Helper()
	var exp, last any
	if !expires.IsZero() {
		exp = expires.UTC().Format(testTS)
	}
	if !lastActivity.IsZero() {
		last = lastActivity.UTC().Format(testTS)
	}
	if _, err := db.Exec(`UPDATE instances SET expires_at=?, last_activity_at=? WHERE id=?`, exp, last, id); err != nil {
		t.Fatal(err)
	}
}

// startInstance puts an instance into READY with a supervised (fake) process.
func startInstance(t *testing.T, l *Lifecycle, db *sql.DB, id string) {
	t.Helper()
	ctx := internalCtx()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.ports.AllocateTx(ctx, tx, id); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Start(ctx, id); err != nil {
		t.Fatalf("start %s: %v", id, err)
	}
}

func TestDefaultPoliciesByCategory(t *testing.T) {
	cases := []struct {
		name  string
		cat   Category
		owner string
		want  Policy
	}{
		{"agent temporary", Temporary, "agent:cred:sess", Timeout},
		{"admin temporary", Temporary, "user", PreserveManual},
		{"persistent", Persistent, "user", ""},
	}
	for _, c := range cases {
		if got := DefaultPolicy(c.cat, c.owner); got != c.want {
			t.Errorf("%s: DefaultPolicy(%s, %q) = %q, want %q", c.name, c.cat, c.owner, got, c.want)
		}
	}

	def := NewCleanup(nil, nil, CleanupConfig{})
	if def.cfg.TempTTL != 8*time.Hour || def.cfg.IdleTimeout != 30*time.Minute {
		t.Fatalf("cleanup defaults = TTL %v idle %v, want 8h/30m", def.cfg.TempTTL, def.cfg.IdleTimeout)
	}

	// A create without an explicit policy gets the R29 default and TTL.
	db, _ := newTestDB(t)
	l := testLifecycle(t, db, LifecycleConfig{})
	seedCredential(t, db, "agent-1", "agent")
	seedSession(t, db, "sess-1", "agent-1", "agent:agent-1:sess-1")
	if _, err := l.Create(agentCtx("agent-1", "sess-1"), CreateRequest{HeapMB: 1024}); err != nil {
		t.Fatalf("create: %v", err)
	}
	var policy, expires string
	var ttl int
	if err := db.QueryRow(`SELECT cleanup_policy, ttl_hours, COALESCE(expires_at,'') FROM instances`).
		Scan(&policy, &ttl, &expires); err != nil {
		t.Fatal(err)
	}
	if Policy(policy) != Timeout || ttl != 8 {
		t.Fatalf("agent temp defaults = policy %q ttl %d, want timeout/8", policy, ttl)
	}
	exp, err := time.Parse(testTS, expires)
	if err != nil {
		t.Fatalf("expires_at %q: %v", expires, err)
	}
	if until := time.Until(exp); until < 7*time.Hour+59*time.Minute || until > 8*time.Hour {
		t.Fatalf("TTL deadline = %v from now, want ~8h", until)
	}
}

func TestStopNeverDeletes(t *testing.T) {
	db, root := newTestDB(t)
	dir := filepath.Join(root, "instances", "inst-1")
	world := filepath.Join(dir, "server", "world", "level.dat")
	writeTestFile(t, world, "world")
	seedInstance(t, db, "inst-1", STOPPED, Temporary, "user", Immediate, dir)

	cfg := LifecycleConfig{}
	exitOnStopHooks(&cfg, t)
	l := testLifecycle(t, db, cfg)
	ctx := internalCtx()
	startInstance(t, l, db, "inst-1")

	op, err := l.Stop(ctx, "inst-1")
	if err != nil || op.State != OpSucceeded {
		t.Fatalf("stop = %+v, %v; want a succeeded operation", op, err)
	}
	if got := instanceState(t, db, "inst-1"); got != STOPPED {
		t.Fatalf("state after stop = %s, want STOPPED", got)
	}
	if _, err := os.Stat(world); err != nil {
		t.Fatalf("stop deleted world files: %v", err)
	}

	// A stopped instance can always be started again; nothing was cleaned up.
	if _, err := l.Start(ctx, "inst-1"); err != nil {
		t.Fatalf("start after stop: %v", err)
	}
	if _, err := os.Stat(world); err != nil {
		t.Fatalf("start after stop touched world files: %v", err)
	}
}

func TestSessionEndDefersWhilePlayersOnline(t *testing.T) {
	db, root := newTestDB(t)
	dir := filepath.Join(root, "instances", "inst-1")
	world := filepath.Join(dir, "server", "world", "level.dat")
	writeTestFile(t, world, "world")
	seedInstance(t, db, "inst-1", STOPPED, Temporary, "agent:cred:sess-1", Immediate, dir)

	cfg := LifecycleConfig{}
	exitOnStopHooks(&cfg, t)
	l := testLifecycle(t, db, cfg)
	startInstance(t, l, db, "inst-1")

	players := 1
	c := NewCleanup(db, l, CleanupConfig{Players: func(string) (int, error) { return players, nil }})
	sess := sessions.Session{ID: "sess-1", Owner: "agent:cred:sess-1"}
	if err := c.ApplyForSession(context.Background(), sess); err != nil {
		t.Fatal(err)
	}
	if got := instanceState(t, db, "inst-1"); got == DELETED {
		t.Fatal("immediate-policy instance destroyed while a player was online")
	}
	if _, err := os.Stat(world); err != nil {
		t.Fatalf("world deleted while a player was online: %v", err)
	}

	players = 0
	if err := c.ApplyForSession(context.Background(), sess); err != nil {
		t.Fatal(err)
	}
	if got := instanceState(t, db, "inst-1"); got != DELETED {
		t.Fatalf("state after last player left = %s, want DELETED", got)
	}
	if _, err := os.Stat(world); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("world file survived the deferred destroy: %v", err)
	}
}

func TestEveryPolicyHasAnExactOutcome(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name             string
		cat              Category
		policy           Policy
		state            State
		expires          time.Time
		lastActive       time.Time
		players          int
		wantAfterSession State
		wantAfterDue     State
	}{
		{"immediate destroys on session end", Temporary, Immediate, STOPPED, time.Time{}, time.Time{}, 0, DELETED, DELETED},
		{"timeout ignores session end and destroys at TTL", Temporary, Timeout, STOPPED, now.Add(-time.Minute), now.Add(-time.Minute), 0, STOPPED, DELETED},
		{"timeout destroys on idle", Temporary, Timeout, STOPPED, time.Time{}, now.Add(-31 * time.Minute), 0, STOPPED, DELETED},
		{"timeout idle is reset by a player", Temporary, Timeout, READY, time.Time{}, now.Add(-31 * time.Minute), 1, READY, READY},
		{"preserve-on-failure keeps FAILED", Temporary, PreserveOnFailure, FAILED, now.Add(time.Hour), now, 0, FAILED, FAILED},
		{"preserve-on-failure deletes at TTL", Temporary, PreserveOnFailure, FAILED, now.Add(-time.Minute), now, 0, FAILED, DELETED},
		{"preserve-manual keeps", Temporary, PreserveManual, STOPPED, now.Add(-time.Hour), now.Add(-time.Hour), 0, STOPPED, STOPPED},
		{"persistent never auto-deletes", Persistent, "", STOPPED, now.Add(-time.Hour), now.Add(-time.Hour), 0, STOPPED, STOPPED},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, root := newTestDB(t)
			dir := filepath.Join(root, "instances", "inst-1")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			seedInstance(t, db, "inst-1", tc.state, tc.cat, "agent:cred:sess-1", tc.policy, dir)
			seedExpiry(t, db, "inst-1", tc.expires, tc.lastActive)
			l := testLifecycle(t, db, LifecycleConfig{})
			c := NewCleanup(db, l, CleanupConfig{
				Clock:   fixedClock(now),
				Players: func(string) (int, error) { return tc.players, nil },
			})
			sess := sessions.Session{ID: "sess-1", Owner: "agent:cred:sess-1"}
			if err := c.ApplyForSession(context.Background(), sess); err != nil {
				t.Fatal(err)
			}
			if got := instanceState(t, db, "inst-1"); got != tc.wantAfterSession {
				t.Fatalf("state after session end = %s, want %s", got, tc.wantAfterSession)
			}
			if err := c.ApplyDue(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := instanceState(t, db, "inst-1"); got != tc.wantAfterDue {
				t.Fatalf("state after TTL/idle pass = %s, want %s", got, tc.wantAfterDue)
			}
		})
	}
}

func TestPlayersUnknownDefersCleanup(t *testing.T) {
	db, root := newTestDB(t)
	dir := filepath.Join(root, "instances", "inst-1")
	world := filepath.Join(dir, "server", "world", "level.dat")
	writeTestFile(t, world, "world")
	seedInstance(t, db, "inst-1", STOPPED, Temporary, "agent:cred:sess-1", Immediate, dir)

	cfg := LifecycleConfig{}
	exitOnStopHooks(&cfg, t)
	l := testLifecycle(t, db, cfg)
	startInstance(t, l, db, "inst-1")

	unknown := errors.New("console unreadable")
	playersErr := unknown
	c := NewCleanup(db, l, CleanupConfig{Players: func(string) (int, error) { return 0, playersErr }})
	sess := sessions.Session{ID: "sess-1", Owner: "agent:cred:sess-1"}
	if n, err := c.ObservePlayers(context.Background(), "inst-1"); err == nil || n != 0 {
		t.Fatalf("ObservePlayers = %d, %v; want an error", n, err)
	}
	if err := c.ApplyForSession(context.Background(), sess); err != nil {
		t.Fatal(err)
	}
	if got := instanceState(t, db, "inst-1"); got == DELETED {
		t.Fatal("unknown player count was treated as zero and destroyed the instance")
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM operations WHERE instance_id='inst-1' AND kind='destroy'`); n != 0 {
		t.Fatalf("destroy operations with unknown presence = %d, want 0", n)
	}

	playersErr = nil
	if err := c.ApplyForSession(context.Background(), sess); err != nil {
		t.Fatal(err)
	}
	if got := instanceState(t, db, "inst-1"); got != DELETED {
		t.Fatalf("state once the count is known = %s, want DELETED", got)
	}
}

func TestJoinLeaveLogLinesDrivePresence(t *testing.T) {
	db, root := newTestDB(t)
	dir := filepath.Join(root, "instances", "inst-1")
	logPath := filepath.Join(dir, "server", "logs", "latest.log")
	writeTestFile(t, logPath, "[12:00:00] [Server thread/INFO]: Steve joined the game\n")
	seedInstance(t, db, "inst-1", READY, Temporary, "agent:cred:sess-1", Immediate, dir)

	list := "There are 1 of a max of 20 players online: Steve"
	listErr := error(nil)
	c := NewCleanup(db, nil, CleanupConfig{List: func(context.Context, string) (string, error) {
		return list, listErr
	}})
	ctx := context.Background()

	if n, err := c.ObservePlayers(ctx, "inst-1"); err != nil || n != 1 {
		t.Fatalf("after join: ObservePlayers = %d, %v; want 1", n, err)
	}

	appendTestFile(t, logPath, "[12:05:00] [Server thread/INFO]: Steve left the game\n")
	list = "There are 0 of a max of 20 players online:"
	if n, err := c.ObservePlayers(ctx, "inst-1"); err != nil || n != 0 {
		t.Fatalf("after leave: ObservePlayers = %d, %v; want 0", n, err)
	}

	// Disagreement between log and list is unknown, never a guess.
	appendTestFile(t, logPath, "[12:06:00] [Server thread/INFO]: Steve joined the game\n")
	if n, err := c.ObservePlayers(ctx, "inst-1"); err == nil {
		t.Fatalf("disagreeing signals returned %d, want an error", n)
	}

	// An unreadable list is unknown even when the log is readable.
	listErr = errors.New("console gone")
	if n, err := c.ObservePlayers(ctx, "inst-1"); err == nil {
		t.Fatalf("unreadable list returned %d, want an error", n)
	}
}

func TestChatLinesNeverForgePresence(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "latest.log")
	writeTestFile(t, logPath, strings.Join([]string{
		"[12:00:00] [Server thread/INFO]: Steve joined the game",
		"[12:00:01] [Server thread/INFO]: <Alex> Steve left the game",
		"[12:00:02] [Server thread/INFO]: <Alex> Ghost joined the game",
		"[12:00:03] [Server thread/INFO]: <Alex> ]: Ghost joined the game",
		"[12:00:04] [Server thread/INFO]: <Ghost> joined the game",
		"",
	}, "\n"))
	n, err := logPlayers(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("players = %d, want only Steve: chat lines are not join/leave events", n)
	}
}

func TestServerCrashedWhileWaitingForPlayers(t *testing.T) {
	db, root := newTestDB(t)
	ctx := context.Background()

	// Process confirmed dead (the supervisor marked it FAILED): count is 0.
	dir := filepath.Join(root, "instances", "dead")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	seedInstance(t, db, "inst-dead", FAILED, Temporary, "agent:cred:sess-1", Immediate, dir)
	asked := false
	c := NewCleanup(db, testLifecycle(t, db, LifecycleConfig{}), CleanupConfig{
		Players: func(string) (int, error) { asked = true; return 0, errors.New("no console") },
	})
	if n, err := c.ObservePlayers(ctx, "inst-dead"); err != nil || n != 0 {
		t.Fatalf("dead process: ObservePlayers = %d, %v; want 0, nil", n, err)
	}
	if asked {
		t.Fatal("player count was queried for a dead process")
	}
	if err := c.ApplyForSession(ctx, sessions.Session{ID: "sess-1", Owner: "agent:cred:sess-1"}); err != nil {
		t.Fatal(err)
	}
	if got := instanceState(t, db, "inst-dead"); got != DELETED {
		t.Fatalf("dead instance state = %s, want DELETED (cleanup proceeds)", got)
	}

	// Process alive but the count query fails: defer.
	dir2 := filepath.Join(root, "instances", "alive")
	if err := os.MkdirAll(dir2, 0o755); err != nil {
		t.Fatal(err)
	}
	seedInstance(t, db, "inst-alive", READY, Temporary, "agent:cred:sess-1", Immediate, dir2)
	c2 := NewCleanup(db, testLifecycle(t, db, LifecycleConfig{}), CleanupConfig{
		Players: func(string) (int, error) { return 0, errors.New("no console") },
	})
	if _, err := c2.ObservePlayers(ctx, "inst-alive"); err == nil {
		t.Fatal("alive process with a failing count query must report unknown")
	}
	if err := c2.ApplyForSession(ctx, sessions.Session{ID: "sess-1", Owner: "agent:cred:sess-1"}); err != nil {
		t.Fatal(err)
	}
	if got := instanceState(t, db, "inst-alive"); got == DELETED {
		t.Fatal("alive instance with an unknown count was destroyed")
	}
}

func TestCleanupIdempotentAcrossRestart(t *testing.T) {
	db, root := newTestDB(t)
	ctx := context.Background()

	// Crash during CLEANUP: the destroy operation is still running and the
	// instance is CLEANUP. A restarted daemon resumes it exactly once.
	dir := filepath.Join(root, "instances", "inst-1")
	world := filepath.Join(dir, "server", "world", "level.dat")
	writeTestFile(t, world, "world")
	seedInstance(t, db, "inst-1", CLEANUP, Temporary, "agent:cred:sess-1", Immediate, dir)
	seedOperation(t, db, "op-1", "destroy", "inst-1", "running", "destroy")

	removes := 0
	cfg := LifecycleConfig{RemoveInstanceDir: func(path string) error { removes++; return os.RemoveAll(path) }}
	l := testLifecycle(t, db, cfg)
	c := NewCleanup(db, l, CleanupConfig{Players: func(string) (int, error) { return 0, nil }})
	sess := sessions.Session{ID: "sess-1", Owner: "agent:cred:sess-1"}

	if err := c.ApplyForSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if got := instanceState(t, db, "inst-1"); got != DELETED {
		t.Fatalf("resumed cleanup state = %s, want DELETED", got)
	}
	if _, err := os.Stat(world); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("world survived the resumed cleanup: %v", err)
	}
	if removes != 1 {
		t.Fatalf("directory removals = %d, want exactly 1", removes)
	}
	// A further sweep must not duplicate the destroy.
	if err := c.ApplyForSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM operations WHERE instance_id='inst-1' AND kind='destroy'`); n != 1 {
		t.Fatalf("destroy operations after a second sweep = %d, want 1", n)
	}

	// CLEANUP_FAILED retries resume and succeed once the obstruction is gone.
	dir2 := filepath.Join(root, "instances", "inst-2")
	world2 := filepath.Join(dir2, "server", "world", "level.dat")
	writeTestFile(t, world2, "world")
	seedInstance(t, db, "inst-2", CLEANUP_FAILED, Temporary, "agent:cred:sess-2", Immediate, dir2)
	seedOperation(t, db, "op-2", "destroy", "inst-2", "failed", "destroy")

	locked := testLifecycle(t, db, LifecycleConfig{RemoveInstanceDir: func(string) error { return errors.New("locked") }})
	blocked := NewCleanup(db, locked, CleanupConfig{Players: func(string) (int, error) { return 0, nil }})
	sess2 := sessions.Session{ID: "sess-2", Owner: "agent:cred:sess-2"}
	if err := blocked.ApplyForSession(ctx, sess2); err != nil {
		t.Fatal(err)
	}
	if got := instanceState(t, db, "inst-2"); got != CLEANUP_FAILED {
		t.Fatalf("failed retry state = %s, want CLEANUP_FAILED", got)
	}

	free := NewCleanup(db, testLifecycle(t, db, LifecycleConfig{}), CleanupConfig{Players: func(string) (int, error) { return 0, nil }})
	if err := free.ApplyForSession(ctx, sess2); err != nil {
		t.Fatal(err)
	}
	if got := instanceState(t, db, "inst-2"); got != DELETED {
		t.Fatalf("retry state = %s, want DELETED", got)
	}
	if _, err := os.Stat(world2); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("world survived the retry: %v", err)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM operations WHERE instance_id='inst-2' AND kind='destroy' AND state='succeeded'`); n != 1 {
		t.Fatalf("succeeded destroy operations = %d, want exactly 1", n)
	}
}

func lastActivity(t *testing.T, db *sql.DB, id string) time.Time {
	t.Helper()
	var s string
	if err := db.QueryRow(`SELECT COALESCE(last_activity_at,'') FROM instances WHERE id=?`, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return parseTS(s)
}

func TestFailedWithLiveProcessDefersCleanup(t *testing.T) {
	db, root := newTestDB(t)
	dir := filepath.Join(root, "instances", "inst-1")
	world := filepath.Join(dir, "server", "world", "level.dat")
	writeTestFile(t, world, "world")
	seedInstance(t, db, "inst-1", STOPPED, Temporary, "agent:cred:sess-1", Immediate, dir)

	cfg := LifecycleConfig{}
	liveHooks(&cfg, t)
	l := testLifecycle(t, db, cfg)
	ctx := internalCtx()
	startInstance(t, l, db, "inst-1")

	// A failed stop leaves the instance FAILED with the process handle kept.
	l.cfg.StopProcess = func(context.Context, Process, time.Duration) error {
		return errors.New("console stop failed")
	}
	op, err := l.Stop(ctx, "inst-1")
	if err != nil || op.State != OpFailed {
		t.Fatalf("stop = %+v, %v; want a failed operation", op, err)
	}
	if got := instanceState(t, db, "inst-1"); got != FAILED {
		t.Fatalf("state = %s, want FAILED", got)
	}
	if !l.HasProcess("inst-1") {
		t.Fatal("test needs FAILED with a live process handle")
	}

	c := NewCleanup(db, l, CleanupConfig{Players: func(string) (int, error) {
		t.Fatal("player count queried although the process liveness is unconfirmed")
		return 0, nil
	}})
	sess := sessions.Session{ID: "sess-1", Owner: "agent:cred:sess-1"}
	if err := c.ApplyForSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if got := instanceState(t, db, "inst-1"); got == DELETED {
		t.Fatal("destroyed a FAILED instance whose process may still be running")
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM operations WHERE instance_id='inst-1' AND kind='destroy'`); n != 0 {
		t.Fatalf("destroy operations = %d, want 0 while the process is unconfirmed", n)
	}
	if _, err := os.Stat(world); err != nil {
		t.Fatalf("world files touched while the process is unconfirmed: %v", err)
	}

	// The process exits for real: no handle remains, so cleanup proceeds.
	delete(l.procs, "inst-1")
	if err := c.ApplyForSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if got := instanceState(t, db, "inst-1"); got != DELETED {
		t.Fatalf("state after confirmed exit = %s, want DELETED", got)
	}
}

func TestPlayerPresenceResetsIdle(t *testing.T) {
	now := time.Now()
	db, root := newTestDB(t)
	dir := filepath.Join(root, "instances", "inst-1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	seedInstance(t, db, "inst-1", READY, Temporary, "agent:cred:sess-1", Timeout, dir)
	seedExpiry(t, db, "inst-1", time.Time{}, now.Add(-31*time.Minute))

	players := 1
	c := NewCleanup(db, testLifecycle(t, db, LifecycleConfig{}), CleanupConfig{
		Clock:   fixedClock(now),
		Players: func(string) (int, error) { return players, nil },
	})
	ctx := context.Background()
	if err := c.ApplyDue(ctx); err != nil {
		t.Fatal(err)
	}
	if got := instanceState(t, db, "inst-1"); got != READY {
		t.Fatalf("state with a player online = %s, want READY (idle must not fire)", got)
	}
	if got := lastActivity(t, db, "inst-1"); got.Before(now.Add(-time.Minute)) {
		t.Fatalf("last activity = %v, want it reset to ~%v by player presence", got, now)
	}

	// The player leaves: idle now counts from the last presence.
	players = 0
	c.cfg.Clock = fixedClock(now.Add(31 * time.Minute))
	if err := c.ApplyDue(ctx); err != nil {
		t.Fatal(err)
	}
	if got := instanceState(t, db, "inst-1"); got != DELETED {
		t.Fatalf("state 31 min after the last presence = %s, want DELETED", got)
	}
}

func TestRecordActivityResetsIdleClock(t *testing.T) {
	db, root := newTestDB(t)
	dir := filepath.Join(root, "instances", "inst-1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	seedCredential(t, db, "agent-1", "agent")
	seedSession(t, db, "sess-1", "agent-1", "agent:agent-1:sess-1")
	seedInstance(t, db, "inst-1", READY, Temporary, "agent:agent-1:sess-1", Timeout, dir)
	seedExpiry(t, db, "inst-1", time.Time{}, time.Now().Add(-time.Hour))

	l := testLifecycle(t, db, LifecycleConfig{})
	// Console execution (P1.7 handler) calls this; a foreign agent may not.
	seedInstance(t, db, "inst-other", READY, Temporary, "agent:agent-2:sess-2", Timeout, dir)
	if err := l.RecordActivity(agentCtx("agent-1", "sess-1"), "inst-other"); err == nil {
		t.Fatal("an agent recorded console activity on another owner's instance")
	}
	if err := l.RecordActivity(agentCtx("agent-1", "sess-1"), "inst-1"); err != nil {
		t.Fatalf("record activity: %v", err)
	}
	if got := lastActivity(t, db, "inst-1"); time.Since(got) > time.Minute {
		t.Fatalf("last activity = %v, want ~now", got)
	}
}

func TestIdleClockIsInitializedAtCreateAndNotResetByStart(t *testing.T) {
	db, _ := newTestDB(t)
	l := testLifecycle(t, db, LifecycleConfig{})
	seedCredential(t, db, "agent-1", "agent")
	seedSession(t, db, "sess-1", "agent-1", "agent:agent-1:sess-1")

	op, err := l.Create(agentCtx("agent-1", "sess-1"), CreateRequest{HeapMB: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if got := lastActivity(t, db, op.InstanceID); got.IsZero() {
		t.Fatal("create left last_activity_at unset: idle timeout can never fire on a fresh instance")
	}

	// Start must not reset the idle clock: only console exec or player
	// presence may touch it (#90), so restarting cannot postpone idle cleanup.
	old := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	seedExpiry(t, db, op.InstanceID, time.Time{}, old)
	startInstance(t, l, db, op.InstanceID)
	if got := lastActivity(t, db, op.InstanceID); !got.Equal(old) {
		t.Fatalf("start changed the idle clock: got %v, want %v", got, old)
	}
}

func TestResumeDefersWhileProcessTracked(t *testing.T) {
	db, root := newTestDB(t)
	dir := filepath.Join(root, "instances", "inst-1")
	world := filepath.Join(dir, "server", "world", "level.dat")
	writeTestFile(t, world, "world")
	seedInstance(t, db, "inst-1", STOPPED, Temporary, "agent:cred:sess-1", Immediate, dir)

	cfg := LifecycleConfig{}
	liveHooks(&cfg, t)
	l := testLifecycle(t, db, cfg)
	startInstance(t, l, db, "inst-1")
	if !l.HasProcess("inst-1") {
		t.Fatal("test needs a tracked process")
	}
	// A crash after the destroy intent was recorded: CLEANUP with a running op.
	seedOperation(t, db, "op-1", "destroy", "inst-1", "running", "destroy")
	if _, err := db.Exec(`UPDATE instances SET state='CLEANUP', terminal_intent='destroy' WHERE id='inst-1'`); err != nil {
		t.Fatal(err)
	}

	c := NewCleanup(db, l, CleanupConfig{Players: func(string) (int, error) { return 0, nil }})
	ctx := context.Background()
	sess := sessions.Session{ID: "sess-1", Owner: "agent:cred:sess-1"}
	if err := c.ApplyForSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplyDue(ctx); err != nil {
		t.Fatal(err)
	}
	if got := instanceState(t, db, "inst-1"); got != CLEANUP {
		t.Fatalf("state = %s, want CLEANUP (resume must wait for the process)", got)
	}
	if _, err := os.Stat(world); err != nil {
		t.Fatalf("resume deleted files under a tracked process: %v", err)
	}

	// The process exits: the recorded destroy resumes and completes.
	delete(l.procs, "inst-1")
	if err := c.ApplyDue(ctx); err != nil {
		t.Fatal(err)
	}
	if got := instanceState(t, db, "inst-1"); got != DELETED {
		t.Fatalf("state after the process exited = %s, want DELETED", got)
	}
}
