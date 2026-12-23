package instance

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// MirrorName is the write-through metadata mirror kept at every instance root
// (outside server\). SQLite is authoritative; this file is rewritten after DB
// commits and is only read back when the database had to be rebuilt.
const MirrorName = "instance.json"

// Mirror is the on-disk shape of instance.json.
type Mirror struct {
	ID                  string    `json:"id"`
	State               State     `json:"state"`
	Category            Category  `json:"category"`
	Owner               string    `json:"owner"`
	CleanupPolicy       Policy    `json:"cleanup_policy,omitempty"`
	TTLHours            int       `json:"ttl_hours,omitempty"`
	ExpiresAt           time.Time `json:"expires_at"`
	LastActivity        time.Time `json:"last_activity_at"`
	Dir                 string    `json:"dir,omitempty"`
	HeapMB              int       `json:"heap_mb"`
	Slot                int       `json:"slot"`
	GamePort            int       `json:"game_port"`
	DevMCPPort          int       `json:"devmcp_port"`
	PaperWSPort         int       `json:"paperws_port"`
	CredentialID        string    `json:"credential_id,omitempty"`
	SessionID           string    `json:"session_id,omitempty"`
	ProtectedPersistent bool      `json:"protected_persistent,omitempty"`
	TerminalIntent      string    `json:"terminal_intent,omitempty"`
	// RecoveredMode marks an instance re-added from this mirror during a
	// RECOVERED_REBUILD ("RECOVERED_REBUILD") instead of a normal row.
	RecoveredMode string `json:"recovered_mode,omitempty"`
	// BaselineID / ArtifactPath are references the rebuild reports when the
	// files they name are gone.
	BaselineID   string    `json:"baseline_id,omitempty"`
	ArtifactPath string    `json:"artifact_path,omitempty"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// MirrorFrom projects an instance row (and its reserved slot) into the mirror.
func MirrorFrom(inst Instance, slot Slot) Mirror {
	return Mirror{
		ID:                  inst.ID,
		State:               inst.State,
		Category:            inst.Category,
		Owner:               inst.Owner,
		CleanupPolicy:       inst.CleanupPolicy,
		TTLHours:            inst.TTLHours,
		ExpiresAt:           inst.ExpiresAt,
		LastActivity:        inst.LastActivity,
		Dir:                 inst.Dir,
		HeapMB:              inst.HeapMB,
		Slot:                slot.Index,
		GamePort:            slot.Game,
		DevMCPPort:          slot.DevMCP,
		PaperWSPort:         slot.PaperWS,
		CredentialID:        inst.CredentialID,
		SessionID:           inst.SessionID,
		ProtectedPersistent: inst.ProtectedPersistent,
		TerminalIntent:      inst.TerminalIntent,
		UpdatedAt:           time.Now().UTC(),
	}
}

// mirrorMu serializes mirror writes. Callers run on unlocked goroutines (the
// create flow, recovery), so two writes to the same root must not interleave.
var mirrorMu sync.Mutex

// WriteMirror atomically writes instance.json under instanceRoot. Each writer
// gets its own temp file, so a concurrent write can never truncate another's.
func WriteMirror(instanceRoot string, m Mirror) error {
	if err := os.MkdirAll(instanceRoot, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	mirrorMu.Lock()
	defer mirrorMu.Unlock()
	f, err := os.CreateTemp(instanceRoot, MirrorName+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(b); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, filepath.Join(instanceRoot, MirrorName)); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// ReadMirror reads instance.json from an instance root.
func ReadMirror(instanceRoot string) (Mirror, error) {
	b, err := os.ReadFile(filepath.Join(instanceRoot, MirrorName))
	if err != nil {
		return Mirror{}, err
	}
	var m Mirror
	if err := json.Unmarshal(b, &m); err != nil {
		return Mirror{}, err
	}
	return m, nil
}

// InstanceRoot is the instance directory: the recorded Dir, else the canonical
// data-root layout.
func InstanceRoot(dataRoot, id, dir string) string {
	if dir != "" {
		return dir
	}
	return filepath.Join(dataRoot, "instances", id)
}

// writeMirror refreshes instance.json after the DB commit: the DB always wins,
// so a mirror failure is a lost convenience, never a rollback. It takes the
// lifecycle lock so a mirror write can never recreate an instance directory
// that a concurrent destroy just removed.
func (l *Lifecycle) writeMirror(ctx context.Context, instanceID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.writeMirrorLocked(ctx, instanceID)
}

// writeMirrorLocked is writeMirror for callers already holding l.mu (taking it
// there would deadlock).
func (l *Lifecycle) writeMirrorLocked(ctx context.Context, instanceID string) {
	if l.cfg.DataRoot == "" {
		return
	}
	inst, err := loadInstance(ctx, l.db, instanceID)
	if err != nil {
		return
	}
	root := InstanceRoot(l.cfg.DataRoot, instanceID, inst.Dir)
	if inst.State == DELETED {
		// A mirror must never outlive its instance: a later rebuild would
		// resurrect a row that was deliberately destroyed.
		_ = os.Remove(filepath.Join(root, MirrorName))
		return
	}
	var s Slot
	err = l.db.QueryRowContext(ctx,
		`SELECT slot, game, devmcp, paperws FROM ports WHERE instance_id = ?`, instanceID).
		Scan(&s.Index, &s.Game, &s.DevMCP, &s.PaperWS)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return
	}
	s.InstanceID = instanceID
	_ = WriteMirror(root, MirrorFrom(inst, s))
}
