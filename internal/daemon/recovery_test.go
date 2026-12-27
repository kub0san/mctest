package daemon_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"mctest/internal/daemon"
	"mctest/internal/daemon/api"
	"mctest/internal/daemon/auth"
	"mctest/internal/daemon/sessions"
	"mctest/internal/instance"
	"mctest/internal/store"
)

// fixedNow makes the recovery report path deterministic.
var fixedNow = time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)

type fakeProc struct {
	mu   sync.Mutex
	pids []uint32
}

func (p *fakeProc) PID() uint32 { return 4242 }

// WaitExit models the job: it reports the process as running while the job has
// pids (zero timeout = alive, negative = block) and exited once the job is
// empty. The recovery liveness check uses JobPIDs, so the watcher and recovery
// must agree on what "live" means.
func (p *fakeProc) WaitExit(timeout time.Duration) error {
	p.mu.Lock()
	live := len(p.pids) > 0
	p.mu.Unlock()
	if !live {
		return nil
	}
	if timeout == 0 {
		return errors.New("running")
	}
	infinite := timeout < 0
	deadline := time.Now().Add(timeout)
	for {
		p.mu.Lock()
		live = len(p.pids) > 0
		p.mu.Unlock()
		if !live {
			return nil
		}
		if !infinite && time.Now().After(deadline) {
			return errors.New("timeout")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
func (p *fakeProc) KillJob() error             { return nil }
func (p *fakeProc) Close()                     {}
func (p *fakeProc) JobPIDs() ([]uint32, error) { p.mu.Lock(); defer p.mu.Unlock(); return p.pids, nil }

type harness struct {
	t   *testing.T
	dir string
	ctx context.Context

	rec  *daemon.Recovery
	lc   *instance.Lifecycle
	sm   *sessions.SessionManager
	st   *store.Store
	proc *fakeProc
	// heldPorts models foreign listeners for the injected BindTest.
	heldPorts map[int]bool
	// players is the injected player-presence view (cleanup deferral).
	players map[string]int
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{t: t, dir: t.TempDir(), ctx: auth.WithInternalPrincipal(context.Background(), "test"),
		heldPorts: map[int]bool{}, players: map[string]int{}}
	h.proc = &fakeProc{pids: []uint32{4242}}
	h.restart()
	// Wake any crash watcher blocked on the live job when the subtest ends.
	t.Cleanup(func() {
		h.proc.mu.Lock()
		h.proc.pids = nil
		h.proc.mu.Unlock()
	})
	t.Cleanup(h.crash)
	return h
}

func (h *harness) dbPath() string { return filepath.Join(h.dir, "db.sqlite") }

// bindCheck models foreign listeners for the injected BindTest.
func (h *harness) bindCheck(port int) error {
	if h.heldPorts[port] {
		return fmt.Errorf("port %d held by a foreign listener", port)
	}
	return nil
}

func (h *harness) newRecovery() *daemon.Recovery {
	h.t.Helper()
	rec, err := daemon.NewRecovery(daemon.RecoveryConfig{
		DataRoot:     h.dir,
		PortPoolSize: 8,
		LifecycleConfig: instance.LifecycleConfig{
			MaxConcurrentInstances: 10,
			RAMBudgetMB:            64 * 1024,
			DiskBudgetBytes:        1 << 40,
			DefaultHeapMB:          1024,
			MinHeapMB:              512,
			TempTTLHours:           8,
			StartProcess: func(context.Context, instance.Instance) (instance.Process, error) {
				return h.proc, nil
			},
		},
		SessionLeaseMinutes: 10,
		Clock:               func() time.Time { return fixedNow },
		CleanupConfig: instance.CleanupConfig{
			Players: func(id string) (int, error) { return h.players[id], nil },
		},
		BindTest: h.bindCheck,
	})
	if err != nil {
		h.t.Fatalf("NewRecovery: %v", err)
	}
	return rec
}

// crash simulates the daemon dying: the database handle is closed and the
// in-process services are dropped.
func (h *harness) crash() {
	if h.st != nil {
		h.st.Close()
		h.st = nil
	}
	h.lc, h.sm = nil, nil
}

// restart builds a fresh Recovery over the same data root and reconciles.
func (h *harness) restart() daemon.RecoveryResult {
	h.t.Helper()
	h.crash()
	h.rec = h.newRecovery()
	res, err := h.rec.Reconcile(h.ctx)
	if err != nil {
		h.t.Fatalf("Reconcile: %v", err)
	}
	h.st = h.rec.Store()
	h.lc = h.rec.Lifecycle()
	h.sm = h.rec.Sessions()
	// The lifecycle's OccupyStart must see the same fake bind as recovery, or
	// a real listener on a pool port (a leftover server on 25567) decides
	// whether a fake-process start succeeds.
	h.rec.Ports().SetBindCheckForTest(h.bindCheck)
	return res
}

func (h *harness) create(req instance.CreateRequest) string {
	h.t.Helper()
	op, err := h.lc.Create(h.ctx, req)
	if err != nil {
		h.t.Fatalf("create: %v", err)
	}
	return op.InstanceID
}

func (h *harness) count(query string, args ...any) int {
	h.t.Helper()
	var n int
	if err := h.st.DB().QueryRow(query, args...).Scan(&n); err != nil {
		h.t.Fatalf("count %q: %v", query, err)
	}
	return n
}

func (h *harness) instanceExists(id string) bool {
	return h.count(`SELECT COUNT(*) FROM instances WHERE id = ?`, id) == 1
}

// instanceLive is true while the row is not DELETED (destroy keeps the row).
func (h *harness) instanceLive(id string) bool {
	return h.count(`SELECT COUNT(*) FROM instances WHERE id = ? AND state <> 'DELETED'`, id) == 1
}

func (h *harness) instanceState(id string) (string, string) {
	h.t.Helper()
	var state, reason string
	if err := h.st.DB().QueryRow(`SELECT state, failure_reason FROM instances WHERE id = ?`, id).
		Scan(&state, &reason); err != nil {
		h.t.Fatalf("instance %s: %v", id, err)
	}
	return state, reason
}

func (h *harness) corruptDB() {
	h.t.Helper()
	if err := os.WriteFile(h.dbPath(), []byte("garbage, not a database"), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

// authenticator builds an Authenticator over the current DB (the token files
// on disk survive a restore, the DB handle does not).
func (h *harness) authenticator() *auth.Authenticator {
	h.t.Helper()
	a, err := auth.NewAuthenticator(h.st.DB(), filepath.Join(h.dir, "credentials"))
	if err != nil {
		h.t.Fatalf("NewAuthenticator: %v", err)
	}
	return a
}

func (h *harness) adminToken() string {
	h.t.Helper()
	b, err := os.ReadFile(filepath.Join(h.dir, "credentials", "ui.token"))
	if err != nil {
		h.t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

func (h *harness) apiHandler() http.Handler {
	h.t.Helper()
	mux := http.NewServeMux()
	(&api.LifecycleAPI{Lifecycle: h.lc}).RegisterRoutes(mux)
	(&api.RecoveryAPI{Recovery: h.rec}).RegisterRoutes(mux)
	return auth.Middleware(h.authenticator(), 24817)(mux)
}

func doAPI(t *testing.T, h http.Handler, method, path, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://127.0.0.1:24817"+path, &bytes.Buffer{})
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func adminCred() auth.Credential { return auth.Credential{ID: "ui", Class: "admin"} }

// ---------------------------------------------------------------------------
// T15 / IMPL-11

func TestCorruptDBRestoresBackupAndBlocksStart(t *testing.T) {
	h := newHarness(t)
	id := h.create(instance.CreateRequest{Category: instance.Temporary})

	// A real session exists before the crash.
	a := h.authenticator()
	agentTok, err := a.MintAgent("opencode", false)
	if err != nil {
		t.Fatal(err)
	}
	agentCred, err := a.Verify(agentTok)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := h.sm.Register(agentCred, "ext-1")
	if err != nil {
		t.Fatal(err)
	}

	// The backup comes from the timer path.
	if _, err := h.st.RunBackupTimerOnce(); err != nil {
		t.Fatalf("timer backup: %v", err)
	}

	h.crash()
	h.corruptDB()

	res := h.restart()
	if res.Mode != daemon.ModeRecovered {
		t.Fatalf("mode = %q, want %q", res.Mode, daemon.ModeRecovered)
	}
	if res.RestoredFrom == "" {
		t.Fatal("restored_from is empty")
	}

	// All sessions are invalidated: agents must re-register.
	if _, err := h.sm.Validate(sess.ID); err == nil {
		t.Fatal("session survived recovery")
	}

	// start is blocked until an admin confirms.
	if _, err := h.lc.Start(h.ctx, id); auth.CodeOf(err) != "RECOVERY_UNCONFIRMED" {
		t.Fatalf("start before confirmation = %v, want RECOVERY_UNCONFIRMED", err)
	}
	if err := h.rec.Confirm(h.ctx, adminCred()); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if _, err := h.lc.Start(h.ctx, id); err != nil {
		t.Fatalf("start after confirmation: %v", err)
	}
}

// ---------------------------------------------------------------------------
// IMPL-12

func TestMissingExistingDBDoesNotBecomeFirstRun(t *testing.T) {
	h := newHarness(t)
	id := h.create(instance.CreateRequest{Category: instance.Temporary})

	h.crash()
	for _, f := range []string{h.dbPath(), h.dbPath() + "-wal", h.dbPath() + "-shm"} {
		os.Remove(f)
	}

	res := h.restart()
	if res.Mode != daemon.ModeRebuild {
		t.Fatalf("mode = %q, want %q", res.Mode, daemon.ModeRebuild)
	}
	// Never a silent empty DB: the instance came back from its mirror.
	if !h.instanceExists(id) {
		t.Fatalf("instance %s was not re-added from its mirror", id)
	}
	if got := h.count(`SELECT COUNT(*) FROM instances`); got != 1 {
		t.Fatalf("instances = %d, want 1 (rebuilt, not empty)", got)
	}
	var recovered string
	if err := h.st.DB().QueryRow(`SELECT recovered_mode FROM instances WHERE id = ?`, id).Scan(&recovered); err != nil {
		t.Fatal(err)
	}
	if recovered != string(daemon.ModeRebuild) {
		t.Fatalf("recovered_mode = %q, want %q", recovered, daemon.ModeRebuild)
	}
	m, err := instance.ReadMirror(filepath.Join(h.dir, "instances", id))
	if err != nil || m.ID != id {
		t.Fatalf("mirror after rebuild = %+v, %v", m, err)
	}
}

// ---------------------------------------------------------------------------
// IMPL-13

func TestRecoveredOccupiedPortBlocksStart(t *testing.T) {
	h := newHarness(t)
	id := h.create(instance.CreateRequest{Category: instance.Temporary})
	h.authenticator() // token files + credential rows exist in the backup

	var gamePort int
	if err := h.st.DB().QueryRow(`SELECT game FROM ports WHERE instance_id = ?`, id).Scan(&gamePort); err != nil {
		t.Fatal(err)
	}
	if _, err := h.st.RunBackupTimerOnce(); err != nil {
		t.Fatal(err)
	}

	h.crash()
	h.corruptDB()

	// A foreign process holds the instance's game port through the restart.
	h.heldPorts[gamePort] = true

	res := h.restart()
	if res.Mode != daemon.ModeRecovered {
		t.Fatalf("mode = %q", res.Mode)
	}
	found := false
	for _, c := range res.Conflicts {
		if c.InstanceID == id && c.Port == gamePort {
			found = true
		}
	}
	if !found {
		t.Fatalf("conflict %d/%s not in report %+v", gamePort, id, res.Conflicts)
	}

	handler := h.apiHandler()
	token := h.adminToken()

	rr := doAPI(t, handler, http.MethodPost, "/api/v1/instances/"+id+"/start", token)
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "PORT_UNAVAILABLE") {
		t.Fatalf("start with held port: %d %s, want 409 PORT_UNAVAILABLE", rr.Code, rr.Body)
	}

	// Confirm refuses while the conflict is unresolved.
	rr = doAPI(t, handler, http.MethodPost, "/api/v1/recovery/confirm", token)
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "CONFLICT") {
		t.Fatalf("confirm with conflict: %d %s, want 409 CONFLICT", rr.Code, rr.Body)
	}

	// GET /recovery exposes the mode, report path and the exact conflict.
	rr = doAPI(t, handler, http.MethodGet, "/api/v1/recovery", token)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /recovery: %d %s", rr.Code, rr.Body)
	}
	var status daemon.RecoveryResult
	if err := json.Unmarshal(rr.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if status.Mode != daemon.ModeRecovered || status.ReportPath == "" || status.Confirmed {
		t.Fatalf("status = %+v", status)
	}
	if len(status.BlockedInstances) != 1 || status.BlockedInstances[0] != id {
		t.Fatalf("blocked instances = %v, want [%s]", status.BlockedInstances, id)
	}
	if _, err := os.Stat(status.ReportPath); err != nil {
		t.Fatalf("report file %s: %v", status.ReportPath, err)
	}

	// Once the port is free the conflict resolves and confirmation succeeds.
	delete(h.heldPorts, gamePort)
	rr = doAPI(t, handler, http.MethodPost, "/api/v1/recovery/confirm", token)
	if rr.Code != http.StatusOK {
		t.Fatalf("confirm after the port freed: %d %s", rr.Code, rr.Body)
	}
}

// ---------------------------------------------------------------------------
// Recovery matrix

func TestRecoveryMatrix(t *testing.T) {
	t.Run("invalid backup is skipped and the newest valid one wins", func(t *testing.T) {
		h := newHarness(t)
		h.create(instance.CreateRequest{Category: instance.Temporary})
		first, err := h.st.RunBackupTimerOnce()
		if err != nil {
			t.Fatal(err)
		}
		newer := h.create(instance.CreateRequest{Category: instance.Temporary})
		second, err := h.st.RunBackupTimerOnce()
		if err != nil {
			t.Fatal(err)
		}
		garbage := filepath.Join(filepath.Dir(first.Path), "db-99999999T999999-deadbeef.sqlite")
		if err := os.WriteFile(garbage, []byte("not a backup"), 0o644); err != nil {
			t.Fatal(err)
		}
		base := time.Now().Add(-3 * time.Hour)
		for i, p := range []string{first.Path, second.Path, garbage} {
			ts := base.Add(time.Duration(i) * time.Hour)
			if err := os.Chtimes(p, ts, ts); err != nil {
				t.Fatal(err)
			}
		}

		h.crash()
		h.corruptDB()
		res := h.restart()
		if res.Mode != daemon.ModeRecovered {
			t.Fatalf("mode = %q, want RECOVERED", res.Mode)
		}
		if !h.instanceExists(newer) {
			t.Fatal("restored the oldest valid backup instead of the newest")
		}
	})

	t.Run("stale mirror: DB wins for agreeing rows, mirror-only re-added", func(t *testing.T) {
		h := newHarness(t)
		a := h.create(instance.CreateRequest{Category: instance.Temporary})
		b := h.create(instance.CreateRequest{Category: instance.Temporary})
		h.st.RunBackupTimerOnce()

		// Stale mirror for a row the backup also has.
		rootA := filepath.Join(h.dir, "instances", a)
		ma, err := instance.ReadMirror(rootA)
		if err != nil {
			t.Fatal(err)
		}
		ma.State = instance.FAILED
		ma.Owner = "ghost"
		ma.BaselineID = "keep-baseline"
		ma.ArtifactPath = "server/keep.jar"
		if err := instance.WriteMirror(rootA, ma); err != nil {
			t.Fatal(err)
		}
		// A DB-backed instance whose directory vanished before the crash.
		rootB := filepath.Join(h.dir, "instances", b)
		if err := os.RemoveAll(rootB); err != nil {
			t.Fatal(err)
		}

		// Mirror-only instance with references nothing on disk satisfies.
		cDir := filepath.Join(h.dir, "instances", "mirror-only-c")
		if err := instance.WriteMirror(cDir, instance.Mirror{
			ID: "mirror-only-c", State: instance.STOPPED, Category: instance.Temporary, Owner: "user",
			HeapMB: 1024, Dir: cDir, GamePort: 25600, DevMCPPort: 25400, PaperWSPort: 25610, Slot: 6,
			BaselineID: "gone-baseline", ArtifactPath: "server/server.jar",
		}); err != nil {
			t.Fatal(err)
		}

		h.crash()
		h.corruptDB()
		res := h.restart()

		if state, _ := h.instanceState(a); state != string(instance.STOPPED) {
			t.Fatalf("DB row for %s = %s, want STOPPED (DB wins)", a, state)
		}
		rewritten, err := instance.ReadMirror(rootA)
		if err != nil {
			t.Fatal(err)
		}
		if rewritten.State != instance.STOPPED || rewritten.Owner != "user" {
			t.Fatalf("mirror not rewritten from DB: %+v", rewritten)
		}
		if rewritten.BaselineID != "keep-baseline" || rewritten.ArtifactPath != "server/keep.jar" {
			t.Fatalf("baseline/artifact references dropped on rewrite: %+v", rewritten)
		}
		var recovered string
		if err := h.st.DB().QueryRow(`SELECT recovered_mode FROM instances WHERE id = 'mirror-only-c'`).Scan(&recovered); err != nil {
			t.Fatalf("mirror-only instance not re-added: %v", err)
		}
		if recovered != string(daemon.ModeRebuild) {
			t.Fatalf("recovered_mode = %q", recovered)
		}
		if !contains(res.MissingDirs, rootB) {
			t.Fatalf("missing dir %s not reported: %v", rootB, res.MissingDirs)
		}
		joined := strings.Join(res.MissingReferences, "\n")
		if !strings.Contains(joined, "baseline:gone-baseline") || !strings.Contains(joined, "artifact:server/server.jar") {
			t.Fatalf("missing references = %v", res.MissingReferences)
		}
	})

	t.Run("stale -wal/-shm removed and the restored DB answers queries", func(t *testing.T) {
		h := newHarness(t)
		id := h.create(instance.CreateRequest{Category: instance.Temporary})
		h.st.RunBackupTimerOnce()

		h.crash()
		h.corruptDB()
		for _, side := range []string{h.dbPath() + "-wal", h.dbPath() + "-shm"} {
			if err := os.WriteFile(side, []byte("stale wal content"), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		res := h.restart()
		if res.Mode != daemon.ModeRecovered {
			t.Fatalf("mode = %q", res.Mode)
		}
		for _, side := range []string{h.dbPath() + "-wal", h.dbPath() + "-shm"} {
			b, err := os.ReadFile(side)
			if err == nil && strings.Contains(string(b), "stale wal content") {
				t.Fatalf("stale sidecar %s survived recovery", side)
			}
		}
		// Reconcile only returns after integrity_check passed, so the
		// restored row must be queryable and the garbage WAL must not be.
		if !h.instanceExists(id) {
			t.Fatal("restored instance not queryable")
		}
		if err := h.st.IntegrityCheck(); err != nil {
			t.Fatalf("integrity after recovery: %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// T7 and RF1

func TestDeadReadyBecomesFailed(t *testing.T) {
	t.Run("no tracked process after restart", func(t *testing.T) {
		h := newHarness(t)
		id := h.create(instance.CreateRequest{Category: instance.Temporary})
		if _, err := h.lc.Start(h.ctx, id); err != nil {
			t.Fatalf("start: %v", err)
		}
		if state, _ := h.instanceState(id); state != string(instance.READY) {
			t.Fatalf("state = %s, want READY", state)
		}
		h.restart()
		state, reason := h.instanceState(id)
		if state != string(instance.FAILED) || reason != "daemon_restarted" {
			t.Fatalf("after restart = %s/%s, want FAILED/daemon_restarted", state, reason)
		}
	})

	t.Run("tracked process with an empty job", func(t *testing.T) {
		h := newHarness(t)
		id := h.create(instance.CreateRequest{Category: instance.Temporary})
		if _, err := h.lc.Start(h.ctx, id); err != nil {
			t.Fatalf("start: %v", err)
		}
		h.proc.pids = nil
		// Reconcile may run before the start watcher records the death; either
		// way the instance must be FAILED and must not come back. The watcher
		// records it with an empty reason (the process exited in-session); the
		// recovery path records daemon_restarted (covered by the restart tests).
		if _, err := h.rec.Reconcile(h.ctx); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			state, reason := h.instanceState(id)
			if state == string(instance.FAILED) {
				if reason != "" && reason != "daemon_restarted" {
					t.Fatalf("empty job = %s/%s, want FAILED", state, reason)
				}
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("empty job = %s/%s, want FAILED", state, reason)
			}
			time.Sleep(5 * time.Millisecond)
		}
	})

	t.Run("tracked process with a live job stays READY", func(t *testing.T) {
		h := newHarness(t)
		id := h.create(instance.CreateRequest{Category: instance.Temporary})
		h.proc.pids = []uint32{4242}
		if _, err := h.lc.Start(h.ctx, id); err != nil {
			t.Fatalf("start: %v", err)
		}
		if _, err := h.rec.Reconcile(h.ctx); err != nil {
			t.Fatal(err)
		}
		if state, _ := h.instanceState(id); state != string(instance.READY) {
			t.Fatalf("live job = %s, want READY", state)
		}
	})
}

// TestTemporaryInstancesSurviveRestart: a temporary instance left in the
// stop-hang aftermath (STOPPING with an interrupted stop operation) must not be
// deleted on daemon restart. Its directory and mirror survive; the instance is
// marked FAILED for operator attention instead of being destroyed (#3).
func TestTemporaryInstancesSurviveRestart(t *testing.T) {
	h := newHarness(t)
	id := h.create(instance.CreateRequest{Category: instance.Temporary})
	if _, err := h.lc.Start(h.ctx, id); err != nil {
		t.Fatalf("start: %v", err)
	}
	if state, _ := h.instanceState(id); state != string(instance.READY) {
		t.Fatalf("state = %s, want READY", state)
	}
	mirror := filepath.Join(h.dir, "instances", id, instance.MirrorName)

	db := h.st.DB()
	// Simulate the stop-hang aftermath: the stop never completed, the instance
	// is STOPPING with a running stop operation and an orphaned process.
	if _, err := db.Exec(`UPDATE instances SET state='STOPPING' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO operations(id,kind,instance_id,state)
		VALUES ('op-stop','stop',?,'running')`, id); err != nil {
		t.Fatal(err)
	}

	h.restart()

	if state, _ := h.instanceState(id); state == string(instance.DELETED) {
		t.Fatalf("temporary instance was deleted on restart: state=%s", state)
	}
	if _, err := os.Stat(mirror); err != nil {
		t.Fatalf("temporary instance directory/mirror deleted on restart: %v", err)
	}
}

// TestInterruptedProvisioningReleasesQuota (#42): a create interrupted by a
// daemon crash leaves the instance PROVISIONING; startup reconciliation fails
// it and frees its port slot and held reservation, otherwise repeated crashes
// exhaust the pool and the RAM budget.
func TestInterruptedProvisioningReleasesQuota(t *testing.T) {
	h := newHarness(t)
	id := h.create(instance.CreateRequest{Category: instance.Temporary, Autostart: false, HeapMB: 512})

	// The create reserved a slot and a held reservation; the provisioner died
	// before finishing, so the row is still PROVISIONING.
	if held := h.count(`SELECT COUNT(*) FROM reservations WHERE instance_id = ? AND released_at IS NULL`, id); held != 1 {
		t.Fatalf("held reservations before crash = %d, want 1", held)
	}
	if slots := h.count(`SELECT COUNT(*) FROM ports WHERE instance_id = ?`, id); slots != 1 {
		t.Fatalf("port slots before crash = %d, want 1", slots)
	}
	if _, err := h.st.DB().Exec(`UPDATE instances SET state = 'PROVISIONING' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}

	h.restart()

	if state, _ := h.instanceState(id); state != string(instance.FAILED) {
		t.Fatalf("interrupted PROVISIONING = %s, want FAILED", state)
	}
	if held := h.count(`SELECT COUNT(*) FROM reservations WHERE instance_id = ? AND released_at IS NULL`, id); held != 0 {
		t.Fatalf("held reservations after recovery = %d, want 0 (quota leaked)", held)
	}
	if slots := h.count(`SELECT COUNT(*) FROM ports WHERE instance_id = ?`, id); slots != 0 {
		t.Fatalf("port slots after recovery = %d, want 0 (slot leaked)", slots)
	}
	// Releasing is idempotent: the instance stays usable for inspection.
	if _, err := h.lc.Destroy(h.ctx, id); err != nil {
		t.Fatalf("destroy after recovered FAILED: %v", err)
	}
	if held := h.count(`SELECT COUNT(*) FROM reservations WHERE instance_id = ? AND released_at IS NULL`, id); held != 0 {
		t.Fatalf("held reservations after destroy = %d, want 0", held)
	}
}

func TestInterruptedOperationsReconciled(t *testing.T) {
	h := newHarness(t)
	provisioning := h.create(instance.CreateRequest{Category: instance.Temporary})
	cleanup := h.create(instance.CreateRequest{Category: instance.Temporary})
	destroyIntent := h.create(instance.CreateRequest{Category: instance.Temporary})
	destroyReady := h.create(instance.CreateRequest{Category: instance.Temporary})
	if _, err := h.lc.Start(h.ctx, destroyReady); err != nil {
		t.Fatal(err)
	}

	db := h.st.DB()
	if _, err := db.Exec(`INSERT INTO operations(id, kind, instance_id, state) VALUES ('op-crash', 'start', ?, 'running')`, provisioning); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE instances SET state = 'PROVISIONING' WHERE id = ?`, provisioning); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE instances SET state = 'CLEANUP' WHERE id = ?`, cleanup); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE instances SET state = 'STOPPED', terminal_intent = 'destroy' WHERE id = ?`, destroyIntent); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE instances SET terminal_intent = 'destroy' WHERE id = ?`, destroyReady); err != nil {
		t.Fatal(err)
	}

	res := h.restart()

	// The interrupted operation is failed with diagnostics.
	var state, errJSON string
	if err := h.st.DB().QueryRow(`SELECT state, COALESCE(error_json,'') FROM operations WHERE id = 'op-crash'`).Scan(&state, &errJSON); err != nil {
		t.Fatal(err)
	}
	if state != "failed" || !strings.Contains(errJSON, "daemon_restarted") || !strings.Contains(errJSON, "Diagnostics") {
		t.Fatalf("interrupted op = %s %s, want failed with daemon_restarted diagnostics", state, errJSON)
	}
	// Interrupted PROVISIONING is failed and its directory flagged.
	if state, _ := h.instanceState(provisioning); state != string(instance.FAILED) {
		t.Fatalf("provisioning instance = %s, want FAILED", state)
	}
	wantDir := filepath.Join(h.dir, "instances", provisioning)
	if !contains(res.OrphanDirs, wantDir) {
		t.Fatalf("orphan dir %s not flagged: %v", wantDir, res.OrphanDirs)
	}
	// Interrupted CLEANUP without a destroy intent becomes CLEANUP_FAILED.
	if state, _ := h.instanceState(cleanup); state != string(instance.CLEANUP_FAILED) {
		t.Fatalf("cleanup instance = %s, want CLEANUP_FAILED", state)
	}
	// Persisted destroy intents resume (both from STOPPED and from READY).
	for _, id := range []string{destroyIntent, destroyReady} {
		if state, _ := h.instanceState(id); state != string(instance.DELETED) {
			t.Fatalf("destroy intent %s = %s, want DELETED", id, state)
		}
		if _, err := os.Stat(filepath.Join(h.dir, "instances", id, instance.MirrorName)); !os.IsNotExist(err) {
			t.Fatalf("mirror of destroyed instance %s survived", id)
		}
	}
}

// ---------------------------------------------------------------------------
// Fix round 1

// Finding 1: a marker-present but empty (truncated) db.sqlite must enter
// recovery, never open as a fresh empty DB.
func TestEmptyExistingDBEntersRecovery(t *testing.T) {
	t.Run("restores a backup", func(t *testing.T) {
		h := newHarness(t)
		id := h.create(instance.CreateRequest{Category: instance.Temporary})
		h.st.RunBackupTimerOnce()

		h.crash()
		if err := os.WriteFile(h.dbPath(), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		res := h.restart()
		if res.Mode != daemon.ModeRecovered {
			t.Fatalf("mode = %q, want RECOVERED (an empty DB is not a first run)", res.Mode)
		}
		if !h.instanceExists(id) {
			t.Fatal("the restored backup lost the instance")
		}
	})

	t.Run("rebuilds from mirrors without a backup", func(t *testing.T) {
		h := newHarness(t)
		id := h.create(instance.CreateRequest{Category: instance.Temporary})

		h.crash()
		if err := os.WriteFile(h.dbPath(), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		res := h.restart()
		if res.Mode != daemon.ModeRebuild {
			t.Fatalf("mode = %q, want RECOVERED_REBUILD", res.Mode)
		}
		if !h.instanceExists(id) {
			t.Fatal("the mirror rebuild did not re-add the instance")
		}
	})
}

// Finding 2: rewriting the mirror must never recreate a missing instance dir,
// and an unreadable old mirror is reported as lost instead of silently
// forgotten.
func TestMissingInstanceDirNotRecreated(t *testing.T) {
	h := newHarness(t)
	id := h.create(instance.CreateRequest{Category: instance.Temporary})
	root := filepath.Join(h.dir, "instances", id)
	m, err := instance.ReadMirror(root)
	if err != nil {
		t.Fatal(err)
	}
	m.BaselineID = "base-1"
	m.ArtifactPath = "server/server.jar"
	if err := instance.WriteMirror(root, m); err != nil {
		t.Fatal(err)
	}
	h.st.RunBackupTimerOnce()

	// The instance directory (and with it the mirror) vanished while the DB
	// still knows the instance.
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	h.crash()
	h.corruptDB()
	res := h.restart()

	if !contains(res.MissingDirs, root) {
		t.Fatalf("missing dir %s not reported: %v", root, res.MissingDirs)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("recovery recreated %s just to write a mirror", root)
	}
	if !strings.Contains(strings.Join(res.LostMirrorData, "\n"), id) {
		t.Fatalf("lost mirror data for %s not reported: %v", id, res.LostMirrorData)
	}
}

// Finding 3: a salvaged instance keeps its mirror's credential/session link,
// so an ended session's cleanup policy reaches it - and the destroy is still
// player-deferred.
func TestSalvagedInstanceGetsEndedSessionCleanup(t *testing.T) {
	h := newHarness(t)
	a := h.authenticator()
	agentTok, err := a.MintAgent("opencode", false)
	if err != nil {
		t.Fatal(err)
	}
	cred, err := a.Verify(agentTok)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := h.sm.Register(cred, "ext-salvage")
	if err != nil {
		t.Fatal(err)
	}
	h.st.RunBackupTimerOnce()

	// Mirrors written after the backup: only salvage can bring these rows back.
	salvage := func(id string, policy instance.Policy) string {
		dir := filepath.Join(h.dir, "instances", id)
		if err := instance.WriteMirror(dir, instance.Mirror{
			ID: id, State: instance.STOPPED, Category: instance.Temporary, Owner: "user",
			HeapMB: 1024, Dir: dir, CleanupPolicy: policy,
			CredentialID: cred.ID, SessionID: sess.ID,
		}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	immediate := salvage("salvage-immediate", instance.Immediate)
	deferred := salvage("salvage-timeout", instance.Timeout)

	h.crash()
	h.corruptDB()
	res := h.restart()
	if res.Mode != daemon.ModeRecovered {
		t.Fatalf("mode = %q", res.Mode)
	}

	// The immediate instance's ended session ran its cleanup policy.
	if h.instanceLive(immediate) {
		state, reason := h.instanceState(immediate)
		var policy string
		h.st.DB().QueryRow(`SELECT cleanup_policy FROM instances WHERE id = ?`, immediate).Scan(&policy)
		t.Fatalf("immediate-policy salvaged instance was not cleaned up on session end (state %s/%s policy %s errors %v)",
			state, reason, policy, res.Errors)
	}
	// The other one kept the session link from its mirror.
	var sessionID, credentialID sql.NullString
	if err := h.st.DB().QueryRow(`SELECT session_id, credential_id FROM instances WHERE id = ?`, deferred).
		Scan(&sessionID, &credentialID); err != nil {
		t.Fatalf("salvaged instance not re-added: %v", err)
	}
	if sessionID.String != sess.ID || credentialID.String != cred.ID {
		t.Fatalf("salvaged links = session %q credential %q, want %q/%q",
			sessionID.String, credentialID.String, sess.ID, cred.ID)
	}

	// Player deferral: while a player is online the ended session's destroy is
	// deferred; once the server is empty it runs.
	h.st.DB().Exec(`UPDATE instances SET state = 'READY', cleanup_policy = 'immediate' WHERE id = ?`, deferred)
	ended := sessions.Session{ID: sess.ID, CredentialID: cred.ID, Owner: "someone-else"}
	h.players[deferred] = 1
	if err := h.rec.Cleanup().ApplyForSession(h.ctx, ended); err != nil {
		t.Fatal(err)
	}
	if !h.instanceLive(deferred) {
		t.Fatal("destroyed while a player was online")
	}
	h.players[deferred] = 0
	if err := h.rec.Cleanup().ApplyForSession(h.ctx, ended); err != nil {
		t.Fatal(err)
	}
	if h.instanceLive(deferred) {
		t.Fatal("not destroyed after the players left")
	}
}

// A salvage whose port allocation fails must not commit the instance row: an
// instance without ports is unusable, and the report must not call it salvaged.
func TestSalvageRollsBackWhenPortAllocationFails(t *testing.T) {
	h := newHarness(t)
	// Fill every ephemeral slot so the mirror-only instance cannot get one.
	for slot := 1; slot < 8; slot++ {
		if _, err := h.st.DB().Exec(`INSERT INTO ports(instance_id, slot, game, devmcp, paperws) VALUES (?,?,?,?,?)`,
			fmt.Sprintf("filler-%d", slot), slot, 25566+slot, 25374+slot, 25575+slot); err != nil {
			t.Fatal(err)
		}
	}
	h.st.RunBackupTimerOnce()

	// Mirror written after the backup, without mirrored ports (GamePort 0).
	id := "salvage-no-ports"
	dir := filepath.Join(h.dir, "instances", id)
	if err := instance.WriteMirror(dir, instance.Mirror{
		ID: id, State: instance.STOPPED, Category: instance.Temporary, Owner: "user",
		HeapMB: 1024, Dir: dir,
	}); err != nil {
		t.Fatal(err)
	}

	h.crash()
	h.corruptDB()
	res := h.restart()
	if res.Mode != daemon.ModeRecovered {
		t.Fatalf("mode = %q", res.Mode)
	}
	if h.instanceExists(id) {
		t.Fatal("salvage committed an instance row without ports")
	}
	for _, s := range res.SalvagedInstances {
		if s == id {
			t.Fatalf("failed salvage reported as salvaged: %v", res.SalvagedInstances)
		}
	}
	if !strings.Contains(strings.Join(res.Errors, "\n"), id) {
		t.Fatalf("failed salvage not reported: %v", res.Errors)
	}
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
