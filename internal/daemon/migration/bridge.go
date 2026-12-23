package migration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// This file is the sole owner of the chat-bridge switch (P6.5, H22). The bridge
// writes chat lines from the Paper log to qcart-inbox.jsonl; switching it from
// the legacy copy to the canonical one is only "done" when a test message sent
// through the running bridge is observed in that inbox. Process identity is
// PID + exe + creation time, so a reused PID is never mistaken for the bridge.

const (
	// DefaultCanonicalLaunch is the canonical chat-bridge launcher (A8).
	DefaultCanonicalLaunch = `C:\Projects\chat-bridge\launch.ps1`

	bridgePhasePlanned    = "planned"     // record persisted, nothing acted on yet
	bridgePhaseOldStopped = "old_stopped" // legacy bridge stopped
	bridgePhaseNewStarted = "new_started" // canonical bridge running, inbox unproven
	bridgePhaseVerified   = "verified"    // test message observed in the inbox
	bridgePhaseRolledBack = "rolled_back"

	bridgeProbeTimeout = 30 * time.Second
	bridgeProbePoll    = 250 * time.Millisecond
	bridgeProbePlayer  = "qcart"
)

// BridgeProcess is one running chat-bridge process as the process table sees
// it. Exe identifies the bridge (its executable or script path); CreateTime
// makes a reused PID distinguishable.
type BridgeProcess struct {
	PID        int
	Exe        string
	CreateTime time.Time
}

// BridgeIdentity is the persisted identity of a bridge process.
type BridgeIdentity struct {
	PID        int       `json:"pid"`
	Exe        string    `json:"exe"`
	CreateTime time.Time `json:"createTime"`
}

func identityOf(p BridgeProcess) BridgeIdentity {
	return BridgeIdentity{PID: p.PID, Exe: p.Exe, CreateTime: p.CreateTime}
}

// matches is the whole identity check: a different exe or creation time under
// the same PID is a different process and must never be stopped.
func (id BridgeIdentity) matches(p BridgeProcess) bool {
	return id.PID == p.PID && samePath(id.Exe, p.Exe) && id.CreateTime.Equal(p.CreateTime)
}

func samePath(a, b string) bool {
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

// Clock is the injectable time source; the bounded inbox wait uses it so tests
// never sleep for real.
type Clock interface {
	Now() time.Time
	Sleep(time.Duration)
}

type realClock struct{}

func (realClock) Now() time.Time        { return time.Now() }
func (realClock) Sleep(d time.Duration) { time.Sleep(d) }

// bridgeRecord is the durable switch record {oldIdentity, newIdentity, phase}.
// It is written before every action so a crash resumes exactly where it was.
type bridgeRecord struct {
	OldIdentity *BridgeIdentity `json:"oldIdentity,omitempty"`
	NewIdentity *BridgeIdentity `json:"newIdentity,omitempty"`
	Phase       string          `json:"phase"`
	Probe       string          `json:"probe,omitempty"`
	StartedAt   time.Time       `json:"startedAt"`
	UpdatedAt   time.Time       `json:"updatedAt"`
	VerifiedAt  *time.Time      `json:"verifiedAt,omitempty"`
}

// ChatBridge is the real BridgeSwitcher. Every external effect is a seam:
// ProcessLookup, Start and Stop are injected, and tests always inject them so
// the real bridge on this machine is never started or stopped.
type ChatBridge struct {
	// RecordPath is the durable switch record (also read by
	// tools/check-chat-bridge.ps1).
	RecordPath string
	// LegacyRoot is the legacy bridge folder (the saga's old server tools
	// folder); its launch.ps1 is what rollback restarts.
	LegacyRoot string
	// CanonicalLaunchPath defaults to DefaultCanonicalLaunch.
	CanonicalLaunchPath string
	// InboxPath is qcart-inbox.jsonl, the proof of a working bridge.
	InboxPath string
	// LogPath is the Paper log the bridge tails. The test message is written
	// there as a real chat line; the running bridge is what must append it to
	// the inbox.
	LogPath string

	Clock         Clock
	ProcessLookup func() []BridgeProcess
	Start         func(path string) (BridgeProcess, error)
	Stop          func(BridgeProcess) error

	// mu serializes Switch and Rollback: two cutovers can never drive the
	// same bridge at once.
	mu sync.Mutex
}

var _ BridgeSwitcher = (*ChatBridge)(nil)

func (b *ChatBridge) clock() Clock {
	if b.Clock == nil {
		return realClock{}
	}
	return b.Clock
}

func (b *ChatBridge) canonicalPath() string {
	if b.CanonicalLaunchPath == "" {
		return DefaultCanonicalLaunch
	}
	return b.CanonicalLaunchPath
}

func (b *ChatBridge) canonicalDir() string { return filepath.Dir(b.canonicalPath()) }

func (b *ChatBridge) validate() error {
	var missing []string
	if b.RecordPath == "" {
		missing = append(missing, "RecordPath")
	}
	if b.LegacyRoot == "" {
		missing = append(missing, "LegacyRoot")
	}
	if b.InboxPath == "" {
		missing = append(missing, "InboxPath")
	}
	if b.LogPath == "" {
		missing = append(missing, "LogPath")
	}
	if b.ProcessLookup == nil {
		missing = append(missing, "ProcessLookup")
	}
	if b.Start == nil {
		missing = append(missing, "Start")
	}
	if b.Stop == nil {
		missing = append(missing, "Stop")
	}
	if len(missing) > 0 {
		return fmt.Errorf("chat bridge: missing %s", strings.Join(missing, ", "))
	}
	return nil
}

// Switch moves the bridge to the canonical home. It is IDEMPOTENT: the record's
// phase makes a re-drive after a crash a no-op or a precise continuation, never
// a second switch. A verified result requires an observed inbox append.
func (b *ChatBridge) Switch(ctx context.Context) (BridgeSwitchResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if err := b.validate(); err != nil {
		return BridgeSwitchResult{}, err
	}
	rec, err := b.loadRecord()
	if err != nil {
		return BridgeSwitchResult{}, err
	}
	if rec != nil {
		switch rec.Phase {
		case bridgePhaseVerified:
			return b.verified(), nil
		case bridgePhasePlanned, bridgePhaseOldStopped, bridgePhaseNewStarted:
			// Resumable: continue below.
		case bridgePhaseRolledBack:
			// A rolled-back saga is over: the next cutover starts a fresh
			// switch from the live process state instead of resuming a dead
			// record (which would wedge every later cutover).
			rec = nil
		default:
			// Never fall through as success: an unknown phase would let the
			// saga delete the old folder while the legacy bridge still runs
			// from it.
			return BridgeSwitchResult{}, fmt.Errorf("chat bridge: switch record phase %q is not resumable; only planned/old_stopped/new_started continue, and verified is already done", rec.Phase)
		}
	}

	procs := b.ProcessLookup()
	if err := b.assertAtMostOne(procs, "switch start"); err != nil {
		return BridgeSwitchResult{}, err
	}
	if rec == nil {
		// Intent first: the record exists before anything is stopped.
		rec = &bridgeRecord{Phase: bridgePhasePlanned, StartedAt: b.clock().Now()}
		if old := b.findUnder(procs, b.LegacyRoot); old != nil {
			id := identityOf(*old)
			rec.OldIdentity = &id
		}
		if nw := b.findUnder(procs, b.canonicalDir()); nw != nil {
			id := identityOf(*nw)
			rec.NewIdentity = &id
		}
		if rec.OldIdentity != nil && rec.NewIdentity != nil {
			return BridgeSwitchResult{}, errors.New("chat bridge: the legacy and canonical bridges are both running; stop one before switching")
		}
		if err := b.saveRecord(rec); err != nil {
			return BridgeSwitchResult{}, err
		}
	}

	if rec.Phase == bridgePhasePlanned {
		if rec.OldIdentity != nil {
			// Stop only the exact recorded process; absent means already
			// stopped (resume after a crash), a mismatch is a reused PID.
			if live := b.findIdentity(b.ProcessLookup(), *rec.OldIdentity); live != nil {
				if err := b.Stop(*live); err != nil {
					return BridgeSwitchResult{}, fmt.Errorf("chat bridge: stop the legacy bridge: %w", err)
				}
				if b.findIdentity(b.ProcessLookup(), *rec.OldIdentity) != nil {
					return BridgeSwitchResult{}, errors.New("chat bridge: the legacy bridge is still running after stop")
				}
			}
		}
		if err := b.assertAtMostOne(b.ProcessLookup(), "after stopping the legacy bridge"); err != nil {
			return BridgeSwitchResult{}, err
		}
		if err := b.assertLegacyGone(); err != nil {
			return BridgeSwitchResult{}, err
		}
		if err := b.setPhase(rec, bridgePhaseOldStopped); err != nil {
			return BridgeSwitchResult{}, err
		}
	}

	if rec.Phase == bridgePhaseOldStopped {
		// A process in the legacy home that is not the recorded identity (a
		// reused PID, or a second legacy daemon) blocks the start: the answer
		// is never to run two bridges, and never to kill an unidentified one.
		if err := b.assertLegacyGone(); err != nil {
			return BridgeSwitchResult{}, err
		}
		if rec.NewIdentity == nil {
			// A crash between Start returning and its identity being saved
			// must not start a second bridge: adopt what already runs in the
			// canonical home.
			if p := b.findUnder(b.ProcessLookup(), b.canonicalDir()); p != nil {
				id := identityOf(*p)
				rec.NewIdentity = &id
				if err := b.saveRecord(rec); err != nil {
					return BridgeSwitchResult{}, err
				}
			} else {
				proc, err := b.Start(b.canonicalPath())
				if err != nil {
					return BridgeSwitchResult{}, fmt.Errorf("chat bridge: start the canonical bridge: %w", err)
				}
				id := identityOf(proc)
				rec.NewIdentity = &id
				if err := b.saveRecord(rec); err != nil {
					return BridgeSwitchResult{}, err
				}
			}
		}
		// "Started" is not "running": the process table decides.
		if b.findIdentity(b.ProcessLookup(), *rec.NewIdentity) == nil {
			return BridgeSwitchResult{}, fmt.Errorf("chat bridge: the canonical bridge (pid %d) is not running after start", rec.NewIdentity.PID)
		}
		procs = b.ProcessLookup()
		if b.findUnder(procs, b.LegacyRoot) != nil {
			return BridgeSwitchResult{}, errors.New("chat bridge: the legacy bridge is running while the canonical one is up")
		}
		if err := b.assertAtMostOne(procs, "after starting the canonical bridge"); err != nil {
			return BridgeSwitchResult{}, err
		}
		if err := b.setPhase(rec, bridgePhaseNewStarted); err != nil {
			return BridgeSwitchResult{}, err
		}
	}

	if rec.Phase == bridgePhaseNewStarted {
		if rec.Probe == "" {
			rec.Probe = fmt.Sprintf("mctest bridge probe %d", b.clock().Now().UnixNano())
			if err := b.saveRecord(rec); err != nil {
				return BridgeSwitchResult{}, err
			}
		}
		// A resumed probe may already have reached the inbox: never send twice.
		if !b.probeInInbox(rec.Probe) {
			if err := b.appendProbe(rec.Probe); err != nil {
				return BridgeSwitchResult{}, err
			}
		}
		if err := b.waitForProbe(rec.Probe); err != nil {
			return BridgeSwitchResult{}, err
		}
		now := b.clock().Now()
		rec.VerifiedAt = &now
		if err := b.setPhase(rec, bridgePhaseVerified); err != nil {
			return BridgeSwitchResult{}, err
		}
	}

	if rec.Phase != bridgePhaseVerified {
		return BridgeSwitchResult{}, fmt.Errorf("chat bridge: the switch ended in phase %q, not verified", rec.Phase)
	}
	return b.verified(), nil
}

func (b *ChatBridge) verified() BridgeSwitchResult {
	return BridgeSwitchResult{InboxPath: b.InboxPath, Verified: true}
}

// Rollback reverses a partial or complete Switch: the canonical bridge is
// stopped (identity-checked) before the legacy one is restarted, so both are
// never running at once. With no record, or after a rollback, it does nothing.
func (b *ChatBridge) Rollback(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if err := b.validate(); err != nil {
		return err
	}
	rec, err := b.loadRecord()
	if err != nil {
		return err
	}
	if rec == nil || rec.Phase == bridgePhaseRolledBack {
		return nil
	}

	if rec.NewIdentity != nil {
		if live := b.findIdentity(b.ProcessLookup(), *rec.NewIdentity); live != nil {
			if err := b.Stop(*live); err != nil {
				return fmt.Errorf("chat bridge rollback: stop the canonical bridge: %w", err)
			}
			if b.findIdentity(b.ProcessLookup(), *rec.NewIdentity) != nil {
				return errors.New("chat bridge rollback: the canonical bridge is still running after stop")
			}
		}
	}
	if err := b.assertAtMostOne(b.ProcessLookup(), "before restarting the legacy bridge"); err != nil {
		return err
	}
	// A canonical-home process that is not the recorded identity (a reused
	// PID or a second daemon) is not ours to kill, but restarting the legacy
	// bridge beside it would run both: refuse instead.
	if err := b.assertCanonicalGone(); err != nil {
		return err
	}

	if rec.OldIdentity != nil {
		procs := b.ProcessLookup()
		if b.findIdentity(procs, *rec.OldIdentity) == nil {
			// Resume the crash window after Start returned but before its
			// identity was saved: adopt the running legacy process instead of
			// starting a second one.
			if p := b.findUnder(procs, b.LegacyRoot); p != nil {
				id := identityOf(*p)
				rec.OldIdentity = &id
				if err := b.saveRecord(rec); err != nil {
					return err
				}
			} else {
				proc, err := b.Start(filepath.Join(b.LegacyRoot, "launch.ps1"))
				if err != nil {
					return fmt.Errorf("chat bridge rollback: restart the legacy bridge: %w", err)
				}
				id := identityOf(proc)
				rec.OldIdentity = &id
				if err := b.saveRecord(rec); err != nil {
					return err
				}
			}
			if b.findIdentity(b.ProcessLookup(), *rec.OldIdentity) == nil {
				return fmt.Errorf("chat bridge rollback: the restarted legacy bridge (pid %d) is not running", rec.OldIdentity.PID)
			}
		}
	}
	if err := b.assertAtMostOne(b.ProcessLookup(), "after restarting the legacy bridge"); err != nil {
		return err
	}
	return b.setPhase(rec, bridgePhaseRolledBack)
}

// ---------------------------------------------------------------------------
// Record

func (b *ChatBridge) loadRecord() (*bridgeRecord, error) {
	data, err := os.ReadFile(b.RecordPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rec bridgeRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("chat bridge: read %s: %w", b.RecordPath, err)
	}
	if rec.Phase == "" {
		return nil, fmt.Errorf("chat bridge: %s has no phase", b.RecordPath)
	}
	return &rec, nil
}

// saveRecord writes the record atomically (temp + rename) so a crash never
// leaves a half-written phase.
func (b *ChatBridge) saveRecord(rec *bridgeRecord) error {
	rec.UpdatedAt = b.clock().Now()
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.MkdirAll(filepath.Dir(b.RecordPath), 0o755); err != nil {
		return err
	}
	tmp := b.RecordPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, b.RecordPath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (b *ChatBridge) setPhase(rec *bridgeRecord, phase string) error {
	rec.Phase = phase
	return b.saveRecord(rec)
}

// ---------------------------------------------------------------------------
// Process identity

func pathUnder(path, dir string) bool {
	if path == "" || dir == "" {
		return false
	}
	p := strings.ToLower(filepath.Clean(path))
	d := strings.ToLower(filepath.Clean(dir))
	return p == d || strings.HasPrefix(p, d+string(filepath.Separator))
}

// bridgeProcesses are the entries that belong to either bridge home.
func (b *ChatBridge) bridgeProcesses(procs []BridgeProcess) []BridgeProcess {
	var out []BridgeProcess
	for _, p := range procs {
		if pathUnder(p.Exe, b.LegacyRoot) || pathUnder(p.Exe, b.canonicalDir()) {
			out = append(out, p)
		}
	}
	return out
}

// assertAtMostOne enforces "never run both": at most one bridge process.
func (b *ChatBridge) assertAtMostOne(procs []BridgeProcess, stage string) error {
	if n := len(b.bridgeProcesses(procs)); n > 1 {
		return fmt.Errorf("chat bridge: %d bridge processes are running (%s); never run both", n, stage)
	}
	return nil
}

func (b *ChatBridge) findIdentity(procs []BridgeProcess, id BridgeIdentity) *BridgeProcess {
	for i := range procs {
		if id.matches(procs[i]) {
			return &procs[i]
		}
	}
	return nil
}

func (b *ChatBridge) findUnder(procs []BridgeProcess, dir string) *BridgeProcess {
	for i := range procs {
		if pathUnder(procs[i].Exe, dir) {
			return &procs[i]
		}
	}
	return nil
}

// assertLegacyGone refuses to start the canonical bridge while anything still
// runs from the legacy home.
func (b *ChatBridge) assertLegacyGone() error {
	if p := b.findUnder(b.ProcessLookup(), b.LegacyRoot); p != nil {
		return fmt.Errorf("chat bridge: a legacy bridge process (pid %d) is still running; refusing to run two bridges", p.PID)
	}
	return nil
}

// assertCanonicalGone refuses to restart the legacy bridge while anything
// still runs from the canonical home.
func (b *ChatBridge) assertCanonicalGone() error {
	if p := b.findUnder(b.ProcessLookup(), b.canonicalDir()); p != nil {
		return fmt.Errorf("chat bridge rollback: a canonical bridge process (pid %d) is still running; refusing to run two bridges", p.PID)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Inbox proof

func (b *ChatBridge) appendProbe(probe string) error {
	line := fmt.Sprintf("[%s] [Server thread/INFO] [Not Secure] <%s> %s\n",
		b.clock().Now().Format("15:04:05"), bridgeProbePlayer, probe)
	f, err := os.OpenFile(b.LogPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("chat bridge: append the test message to %s: %w", b.LogPath, err)
	}
	defer f.Close()
	if _, err := f.WriteString(line); err != nil {
		return err
	}
	return nil
}

func (b *ChatBridge) probeInInbox(probe string) bool {
	data, err := os.ReadFile(b.InboxPath)
	if err != nil {
		return false
	}
	return strings.Contains(string(data), probe)
}

// waitForProbe is the bounded wait: the bridge must append the test message to
// the inbox before the deadline, or the switch is not verified.
func (b *ChatBridge) waitForProbe(probe string) error {
	c := b.clock()
	deadline := c.Now().Add(bridgeProbeTimeout)
	for {
		if b.probeInInbox(probe) {
			return nil
		}
		if !c.Now().Before(deadline) {
			return fmt.Errorf("chat bridge: the test message did not appear in %s within %s; the process is running but the inbox flow is not proven",
				b.InboxPath, bridgeProbeTimeout)
		}
		c.Sleep(bridgeProbePoll)
	}
}
