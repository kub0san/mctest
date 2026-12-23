package migration

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Fakes: the chat bridge is never touched for real here. The process table,
// the process starter/stopper and the clock are all injected, so a test can
// model a crash, a reused PID or a bridge that never reaches the inbox.
// ---------------------------------------------------------------------------

type fakeClock struct {
	now     time.Time
	sleeps  int
	onSleep func(n int)
}

func (c *fakeClock) Now() time.Time { return c.now }

func (c *fakeClock) Sleep(d time.Duration) {
	c.sleeps++
	c.now = c.now.Add(d)
	if c.onSleep != nil {
		c.onSleep(c.sleeps)
	}
}

// procTable is the injected process table. Every mutation checks the "never
// both bridges running" invariant, so a violation at any instant is recorded
// instead of being hidden by the final state.
type procTable struct {
	procs      []BridgeProcess
	violations []string
}

func (p *procTable) snapshot() []BridgeProcess {
	return append([]BridgeProcess(nil), p.procs...)
}

func isBridgeProc(proc BridgeProcess) bool {
	switch strings.ToLower(filepath.Base(proc.Exe)) {
	case "watch_chat.py", "launch.ps1":
		return true
	}
	return false
}

func (p *procTable) add(proc BridgeProcess) {
	p.procs = append(p.procs, proc)
	n := 0
	for _, x := range p.procs {
		if isBridgeProc(x) {
			n++
		}
	}
	if n > 1 {
		p.violations = append(p.violations, fmt.Sprintf("%d bridge processes running at once after starting pid %d", n, proc.PID))
	}
}

func (p *procTable) remove(pid int) bool {
	for i, x := range p.procs {
		if x.PID == pid {
			p.procs = append(p.procs[:i], p.procs[i+1:]...)
			return true
		}
	}
	return false
}

type bridgeEnv struct {
	t      *testing.T
	dir    string
	record string
	legacy string
	canon  string
	inbox  string
	log    string
	clock  *fakeClock
	table  *procTable

	starts  []string
	stops   []BridgeProcess
	nextPID int
	// startAdds models a launch that really shows up in the process table;
	// false is a launch that "returns" but never runs.
	startAdds bool
	startErr  error
}

func setupBridgeEnv(t *testing.T) *bridgeEnv {
	t.Helper()
	dir := t.TempDir()
	e := &bridgeEnv{
		t:         t,
		dir:       dir,
		record:    filepath.Join(dir, "qcart-bridge-switch.json"),
		legacy:    filepath.Join(dir, "legacy-bridge"),
		canon:     filepath.Join(dir, "canonical", "launch.ps1"),
		inbox:     filepath.Join(dir, "qcart-inbox.jsonl"),
		log:       filepath.Join(dir, "latest.log"),
		clock:     &fakeClock{now: time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)},
		table:     &procTable{},
		nextPID:   100,
		startAdds: true,
	}
	for _, d := range []string{e.legacy, filepath.Dir(e.canon)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(e.log, []byte("[09:59:59] [Server thread/INFO]: server ready\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *bridgeEnv) addLegacy(pid int) BridgeProcess {
	p := BridgeProcess{PID: pid, Exe: filepath.Join(e.legacy, "watch_chat.py"), CreateTime: e.clock.Now()}
	e.table.add(p)
	return p
}

func (e *bridgeEnv) start(path string) (BridgeProcess, error) {
	e.starts = append(e.starts, path)
	if e.startErr != nil {
		return BridgeProcess{}, e.startErr
	}
	e.nextPID++
	p := BridgeProcess{PID: e.nextPID, Exe: path, CreateTime: e.clock.Now()}
	if e.startAdds {
		e.table.add(p)
	}
	return p, nil
}

func (e *bridgeEnv) stop(p BridgeProcess) error {
	e.stops = append(e.stops, p)
	if !e.table.remove(p.PID) {
		return fmt.Errorf("stop: pid %d is not running", p.PID)
	}
	return nil
}

func (e *bridgeEnv) bridge() *ChatBridge {
	return &ChatBridge{
		RecordPath:          e.record,
		LegacyRoot:          e.legacy,
		CanonicalLaunchPath: e.canon,
		InboxPath:           e.inbox,
		LogPath:             e.log,
		Clock:               e.clock,
		ProcessLookup:       e.table.snapshot,
		Start:               e.start,
		Stop:                e.stop,
	}
}

// echoProbeToInbox models the running bridge: a chat line appended to the
// watched log is tailed and appended to the inbox. It runs on clock sleeps so
// the bounded wait is deterministic.
func (e *bridgeEnv) echoProbeToInbox() {
	e.clock.onSleep = func(n int) {
		b, err := os.ReadFile(e.log)
		if err != nil {
			return
		}
		lines := strings.Split(strings.TrimRight(string(b), "\r\n"), "\n")
		last := lines[len(lines)-1]
		if last == "" {
			return
		}
		entry, _ := json.Marshal(map[string]string{"ts": "2026-12-17T10:00:00", "kind": "chat", "text": last})
		f, err := os.OpenFile(e.inbox, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return
		}
		defer f.Close()
		_, _ = f.Write(append(entry, '\n'))
	}
}

func (e *bridgeEnv) readRecord() bridgeRecord {
	e.t.Helper()
	b, err := os.ReadFile(e.record)
	if err != nil {
		e.t.Fatalf("read the switch record: %v", err)
	}
	var rec bridgeRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		e.t.Fatalf("parse the switch record: %v", err)
	}
	return rec
}

func (e *bridgeEnv) writeRecord(rec bridgeRecord) {
	e.t.Helper()
	b, err := json.Marshal(rec)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(e.record, b, 0o644); err != nil {
		e.t.Fatal(err)
	}
}

// TestSwitchPersistsRecordAndIdentity covers H22: the record is durable before
// any action, the old process is stopped only on a full identity match, and the
// new process is started and verified.
func TestSwitchPersistsRecordAndIdentity(t *testing.T) {
	e := setupBridgeEnv(t)
	old := e.addLegacy(100)
	e.echoProbeToInbox()

	var recordAtStop *bridgeRecord
	b := e.bridge()
	b.Stop = func(p BridgeProcess) error {
		raw, err := os.ReadFile(e.record)
		if err != nil {
			t.Fatalf("the switch record was not persisted before the old bridge was stopped: %v", err)
		}
		var rec bridgeRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			t.Fatalf("parse the switch record: %v", err)
		}
		recordAtStop = &rec
		return e.stop(p)
	}

	res, err := b.Switch(context.Background())
	if err != nil {
		t.Fatalf("Switch: %v", err)
	}
	if !res.Verified || filepath.Clean(res.InboxPath) != filepath.Clean(e.inbox) {
		t.Fatalf("Switch result = %+v, want verified against %s", res, e.inbox)
	}
	if recordAtStop == nil || recordAtStop.Phase != bridgePhasePlanned {
		t.Fatalf("record at stop = %+v, want phase %q persisted before the stop", recordAtStop, bridgePhasePlanned)
	}
	if len(e.stops) != 1 || e.stops[0].PID != old.PID {
		t.Fatalf("stops = %+v, want exactly the legacy pid %d", e.stops, old.PID)
	}
	if len(e.starts) != 1 || filepath.Clean(e.starts[0]) != filepath.Clean(e.canon) {
		t.Fatalf("starts = %v, want the canonical launch %s", e.starts, e.canon)
	}

	rec := e.readRecord()
	if rec.Phase != bridgePhaseVerified {
		t.Fatalf("record phase = %q, want %q", rec.Phase, bridgePhaseVerified)
	}
	if rec.OldIdentity == nil || rec.OldIdentity.PID != old.PID || !rec.OldIdentity.CreateTime.Equal(old.CreateTime) {
		t.Fatalf("record old identity = %+v, want pid %d at %s", rec.OldIdentity, old.PID, old.CreateTime)
	}
	if rec.NewIdentity == nil || rec.NewIdentity.PID != 101 {
		t.Fatalf("record new identity = %+v, want the started pid 101", rec.NewIdentity)
	}
	if rec.VerifiedAt == nil {
		t.Fatal("record has no verifiedAt timestamp")
	}

	// Idempotent re-drive after a crash between the switch and recording it:
	// nothing is started or stopped a second time.
	res, err = b.Switch(context.Background())
	if err != nil || !res.Verified {
		t.Fatalf("second Switch = %+v, %v; want verified", res, err)
	}
	if len(e.starts) != 1 || len(e.stops) != 1 {
		t.Fatalf("second Switch acted again: starts=%d stops=%d, want 1/1", len(e.starts), len(e.stops))
	}
}

// TestSwitchNeverStopsAReusedPID: a process that inherited the recorded PID but
// has a different creation time is not the bridge. It is never stopped, and a
// second bridge is never started beside it.
func TestSwitchNeverStopsAReusedPID(t *testing.T) {
	e := setupBridgeEnv(t)
	oldExe := filepath.Join(e.legacy, "watch_chat.py")
	e.writeRecord(bridgeRecord{
		OldIdentity: &BridgeIdentity{PID: 100, Exe: oldExe, CreateTime: e.clock.Now()},
		Phase:       bridgePhasePlanned,
		StartedAt:   e.clock.Now(),
	})
	// Same PID, different creation time (PID reuse): not the recorded process.
	e.table.add(BridgeProcess{PID: 100, Exe: oldExe, CreateTime: e.clock.Now().Add(time.Hour)})
	e.echoProbeToInbox()

	if _, err := e.bridge().Switch(context.Background()); err == nil {
		t.Fatal("Switch succeeded while an unidentified bridge process holds the legacy home")
	}
	if len(e.stops) != 0 {
		t.Fatalf("stopped %+v, want nothing: the identity did not match", e.stops)
	}
	if len(e.starts) != 0 {
		t.Fatalf("started %v, want nothing: a second bridge must never run beside an existing one", e.starts)
	}
}

// TestSwitchProvesInboxAppend: a started process is not success. Only an
// observed test message in qcart-inbox.jsonl verifies the switch (H22).
func TestSwitchProvesInboxAppend(t *testing.T) {
	t.Run("no inbox append is a failure", func(t *testing.T) {
		e := setupBridgeEnv(t)
		e.addLegacy(100)
		// onSleep does nothing: the bridge process is up but never writes.
		_, err := e.bridge().Switch(context.Background())
		if err == nil {
			t.Fatal("Switch succeeded although no test message reached the inbox")
		}
		if !strings.Contains(err.Error(), "inbox") {
			t.Fatalf("error = %v, want it to name the unproven inbox flow", err)
		}
		if rec := e.readRecord(); rec.Phase == bridgePhaseVerified {
			t.Fatalf("record phase = %q after an unproven inbox; must not be verified", rec.Phase)
		}
	})

	t.Run("observed append verifies", func(t *testing.T) {
		e := setupBridgeEnv(t)
		e.addLegacy(100)
		e.echoProbeToInbox()
		res, err := e.bridge().Switch(context.Background())
		if err != nil {
			t.Fatalf("Switch: %v", err)
		}
		if !res.Verified {
			t.Fatal("Switch result is not verified")
		}
		if rec := e.readRecord(); rec.Phase != bridgePhaseVerified || rec.Probe == "" {
			t.Fatalf("record = %+v, want a verified phase and the probe that was proven", rec)
		}
	})
}

// TestNewBridgeFailureRestoresOld (IMPL-29): when the new bridge cannot be
// verified, rollback stops it (identity-checked), restarts the legacy bridge
// and verifies it. The injected process table asserts at every stage that both
// bridges are never running at the same instant.
func TestNewBridgeFailureRestoresOld(t *testing.T) {
	e := setupBridgeEnv(t)
	old := e.addLegacy(100)
	// No onSleep: the started canonical bridge never proves the inbox flow.

	b := e.bridge()
	if _, err := b.Switch(context.Background()); err == nil {
		t.Fatal("Switch succeeded without a proven inbox flow")
	}
	if len(e.starts) != 1 || filepath.Clean(e.starts[0]) != filepath.Clean(e.canon) {
		t.Fatalf("starts = %v, want the canonical launch first", e.starts)
	}

	if err := b.Rollback(context.Background()); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if len(e.starts) != 2 || filepath.Clean(e.starts[1]) != filepath.Clean(filepath.Join(e.legacy, "launch.ps1")) {
		t.Fatalf("starts = %v, want the legacy launch restarted second", e.starts)
	}
	procs := e.table.snapshot()
	if len(procs) != 1 || filepath.Base(procs[0].Exe) != "launch.ps1" {
		t.Fatalf("process table = %+v, want exactly the restarted legacy bridge", procs)
	}
	if len(e.table.violations) != 0 {
		t.Fatalf("both bridges ran at once: %v", e.table.violations)
	}
	rec := e.readRecord()
	if rec.Phase != bridgePhaseRolledBack {
		t.Fatalf("record phase = %q, want %q", rec.Phase, bridgePhaseRolledBack)
	}
	if rec.OldIdentity == nil || rec.OldIdentity.PID != procs[0].PID {
		t.Fatalf("record old identity = %+v, want the restarted pid %d", rec.OldIdentity, procs[0].PID)
	}
	if rec.OldIdentity.PID == old.PID {
		t.Fatalf("record still points at the dead pid %d", old.PID)
	}
}

// TestRollbackWithNothingToReverse: a rollback before any switch action leaves
// the running legacy bridge alone and finishes cleanly.
func TestRollbackWithNothingToReverse(t *testing.T) {
	e := setupBridgeEnv(t)
	old := e.addLegacy(100)
	b := e.bridge()

	if err := b.Rollback(context.Background()); err != nil {
		t.Fatalf("Rollback without a record: %v", err)
	}
	if len(e.stops) != 0 || len(e.starts) != 0 {
		t.Fatalf("Rollback acted without a record: stops=%d starts=%d", len(e.stops), len(e.starts))
	}

	e.writeRecord(bridgeRecord{
		OldIdentity: &BridgeIdentity{PID: old.PID, Exe: old.Exe, CreateTime: old.CreateTime},
		Phase:       bridgePhasePlanned,
		StartedAt:   e.clock.Now(),
	})
	if err := b.Rollback(context.Background()); err != nil {
		t.Fatalf("Rollback of a planned switch: %v", err)
	}
	if len(e.stops) != 0 {
		t.Fatalf("Rollback stopped the healthy legacy bridge: %+v", e.stops)
	}
	if rec := e.readRecord(); rec.Phase != bridgePhaseRolledBack {
		t.Fatalf("record phase = %q, want %q", rec.Phase, bridgePhaseRolledBack)
	}
}

// TestSwitchNeverVerifiesANonResumablePhase: only a verified record returns
// verified. An unknown phase must never fall through as success, which would
// let the saga delete the old folder with the legacy bridge still running from
// it. (A rolled_back record is reinitialized by #156, not treated as success.)
func TestSwitchNeverVerifiesANonResumablePhase(t *testing.T) {
	e := setupBridgeEnv(t)
	old := e.addLegacy(100)
	e.writeRecord(bridgeRecord{
		OldIdentity: &BridgeIdentity{PID: old.PID, Exe: old.Exe, CreateTime: old.CreateTime},
		Phase:       "mystery",
		StartedAt:   e.clock.Now(),
	})
	e.echoProbeToInbox()

	res, err := e.bridge().Switch(context.Background())
	if err == nil {
		t.Fatalf("Switch accepted an unknown phase and returned %+v", res)
	}
	if res.Verified {
		t.Fatal("Switch returned Verified:true for an unknown phase")
	}
}

// TestSwitchAfterRollback (#156): the switch record is per cutover. A rolled
// back switch is finished, so the next cutover must be able to switch again
// instead of wedging on the persisted rolled_back phase.
func TestSwitchAfterRollback(t *testing.T) {
	e := setupBridgeEnv(t)
	e.addLegacy(100)
	e.echoProbeToInbox()
	b := e.bridge()

	if _, err := b.Switch(context.Background()); err != nil {
		t.Fatalf("first Switch: %v", err)
	}
	if err := b.Rollback(context.Background()); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if rec := e.readRecord(); rec.Phase != bridgePhaseRolledBack {
		t.Fatalf("record phase after rollback = %q, want %q", rec.Phase, bridgePhaseRolledBack)
	}

	res, err := b.Switch(context.Background())
	if err != nil {
		t.Fatalf("second Switch after a rollback: %v", err)
	}
	if !res.Verified {
		t.Fatal("second Switch result is not verified")
	}
	if rec := e.readRecord(); rec.Phase != bridgePhaseVerified {
		t.Fatalf("record phase = %q, want %q", rec.Phase, bridgePhaseVerified)
	}
	if len(e.table.violations) != 0 {
		t.Fatalf("both bridges ran at once: %v", e.table.violations)
	}
}

// TestRollbackRefusesReusedCanonicalPID: a canonical-home process whose
// identity does not match the record is not ours to kill, so rollback refuses
// to restart the legacy bridge beside it (instead of starting both).
func TestRollbackRefusesReusedCanonicalPID(t *testing.T) {
	e := setupBridgeEnv(t)
	e.writeRecord(bridgeRecord{
		OldIdentity: &BridgeIdentity{PID: 100, Exe: filepath.Join(e.legacy, "watch_chat.py"), CreateTime: e.clock.Now()},
		NewIdentity: &BridgeIdentity{PID: 200, Exe: e.canon, CreateTime: e.clock.Now()},
		Phase:       bridgePhaseNewStarted,
		StartedAt:   e.clock.Now(),
	})
	// Same PID and exe, different creation time (PID reuse): not the recorded bridge.
	e.table.add(BridgeProcess{PID: 200, Exe: e.canon, CreateTime: e.clock.Now().Add(time.Hour)})

	if err := e.bridge().Rollback(context.Background()); err == nil {
		t.Fatal("Rollback succeeded while an unidentified canonical process was running")
	}
	if len(e.starts) != 0 {
		t.Fatalf("restarted %v, want nothing: the legacy bridge must not run beside the canonical process", e.starts)
	}
	if rec := e.readRecord(); rec.Phase == bridgePhaseRolledBack {
		t.Fatal("record was marked rolled_back although the canonical home was not empty")
	}
}

// TestResumeDoesNotStartASecondBridge: a crash between Start returning and its
// identity being recorded must be resumed by adopting the running process, not
// by starting another one.
func TestResumeDoesNotStartASecondBridge(t *testing.T) {
	e := setupBridgeEnv(t)
	e.writeRecord(bridgeRecord{Phase: bridgePhaseOldStopped, StartedAt: e.clock.Now()})
	// The process from the crashed attempt is running but not in the record.
	e.table.add(BridgeProcess{PID: 200, Exe: e.canon, CreateTime: e.clock.Now()})
	e.echoProbeToInbox()

	res, err := e.bridge().Switch(context.Background())
	if err != nil {
		t.Fatalf("Switch: %v", err)
	}
	if !res.Verified {
		t.Fatal("Switch result is not verified")
	}
	if len(e.starts) != 0 {
		t.Fatalf("started %v, want nothing: the running process must be adopted", e.starts)
	}
	if rec := e.readRecord(); rec.NewIdentity == nil || rec.NewIdentity.PID != 200 {
		t.Fatalf("record new identity = %+v, want the adopted pid 200", rec.NewIdentity)
	}
}

// TestRollbackResumeDoesNotRestartLegacy: the same crash window on the rollback
// side - an unrecorded restarted legacy process is adopted, never duplicated.
func TestRollbackResumeDoesNotRestartLegacy(t *testing.T) {
	e := setupBridgeEnv(t)
	running := BridgeProcess{PID: 100, Exe: filepath.Join(e.legacy, "launch.ps1"), CreateTime: e.clock.Now()}
	e.writeRecord(bridgeRecord{
		OldIdentity: &BridgeIdentity{PID: 99, Exe: running.Exe, CreateTime: e.clock.Now().Add(-time.Hour)},
		Phase:       bridgePhaseOldStopped,
		StartedAt:   e.clock.Now(),
	})
	e.table.add(running)

	if err := e.bridge().Rollback(context.Background()); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if len(e.starts) != 0 {
		t.Fatalf("restarted %v, want nothing: the running legacy process must be adopted", e.starts)
	}
	if rec := e.readRecord(); rec.OldIdentity == nil || rec.OldIdentity.PID != running.PID {
		t.Fatalf("record old identity = %+v, want the adopted pid %d", rec.OldIdentity, running.PID)
	}
	if rec := e.readRecord(); rec.Phase != bridgePhaseRolledBack {
		t.Fatalf("record phase = %q, want %q", rec.Phase, bridgePhaseRolledBack)
	}
}
