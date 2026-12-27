// Package migration provisions the new global instance on a locked migration
// slot and drives the cutover saga (§18).
package migration

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"mctest/internal/daemon/auth"
	"mctest/internal/instance"
)

const (
	// MigrationLockID is the reserved instance id that holds the migration
	// slot. It is a normal ports row, so ordinary creates are allocated around
	// it by the same pool allocator and can never take its slot.
	MigrationLockID = "migration-lock"

	// DefaultOldServerDir is the legacy global test server the migration reads
	// its profile and ops from.
	DefaultOldServerDir = `C:\Tools\global-test-server-26.3`

	// DefaultOldServerParent is the trusted parent the old folder is deleted
	// from. It is fixed, never derived from the target.
	DefaultOldServerParent = `C:\Tools`

	// PaperVersion and RequiredJavaMajor are the new global's software floor
	// (A1: Paper 26.3 STABLE, Zulu 25).
	PaperVersion      = "26.3"
	RequiredJavaMajor = 25
	// MigrationHeapMB is the global instance's heap.
	MigrationHeapMB = 1024
)

// DefaultOps is the ops.json identity allowlist when none is configured.
var DefaultOps = []string{"AgentView", "qcart"}

// Config wires the migrator's services. Provision supplies the provisioning
// seams (Fill, Java, catalog, EULA); ProvisionGlobal overrides its profile, ops,
// heap and Java floor.
type Config struct {
	DB        *sql.DB
	Ports     *instance.PortManager
	Lifecycle *instance.Lifecycle
	Provision instance.ProvisionConfig

	// OldServerDir is the legacy server folder (server.properties, ops.json)
	// and the folder DeleteOld removes.
	OldServerDir string
	// OldServerParent is the trusted parent the deletion is confined to. In
	// production it is exactly C:\Tools.
	OldServerParent string
	// AllowedOps lists the identities kept in the generated ops.json.
	AllowedOps []string
}

// Migrator provisions the new global instance while the old server keeps
// 25566.
type Migrator struct {
	cfg Config
}

// New builds a migrator, applying the migration defaults.
func New(cfg Config) *Migrator {
	if cfg.OldServerDir == "" {
		cfg.OldServerDir = DefaultOldServerDir
	}
	if cfg.OldServerParent == "" {
		cfg.OldServerParent = DefaultOldServerParent
	}
	if len(cfg.AllowedOps) == 0 {
		cfg.AllowedOps = append([]string(nil), DefaultOps...)
	}
	if cfg.Provision.Profile == (instance.Profile{}) {
		cfg.Provision.Profile = instance.DefaultProfile()
	}
	return &Migrator{cfg: cfg}
}

// ProvisionGlobal locks the migration slot and provisions the new global
// instance on it (Paper 26.3 latest-stable, Java 25, bridges+utility sets, the
// old server's profile, whitelist off, trimmed ops). The create adopts the
// reserved slot itself instead of allocating a second one (#37), so during
// the migration the pool holds exactly one slot for the new global, owned by
// the instance and freed by the cutover. On failure the slot is released and
// safe to retry.
func (m *Migrator) ProvisionGlobal(ctx context.Context) (instance.Instance, error) {
	if m.cfg.DB == nil || m.cfg.Ports == nil || m.cfg.Lifecycle == nil {
		return instance.Instance{}, fmt.Errorf("migration: database, port manager and lifecycle are required")
	}
	profile, err := m.oldProfile()
	if err != nil {
		return instance.Instance{}, err
	}
	// Read and trim the ops source before reserving anything: a missing or
	// unreadable legacy ops.json must fail the provision before it creates an
	// instance, not after.
	oldOps, err := m.readOldOps()
	if err != nil {
		return instance.Instance{}, err
	}

	pcfg := m.cfg.Provision
	pcfg.Profile = profile
	pcfg.Ops = m.cfg.AllowedOps
	pcfg.JavaMinMajor = RequiredJavaMajor
	prov := instance.NewProvisioner(m.cfg.Lifecycle, pcfg)

	if _, err := m.lockSlot(ctx); err != nil {
		return instance.Instance{}, err
	}
	locked := true
	defer func() {
		if locked {
			_ = m.ReleaseSlot(ctx)
		}
	}()

	// Migration is only reachable through the daemon's own principal; an agent
	// request can never set it (normalizeCreate rejects that).
	ctx = auth.WithInternalPrincipal(ctx, "migration")
	op, err := prov.Create(ctx, instance.CreateRequest{
		Software:   "paper",
		Version:    PaperVersion,
		Channel:    "latest-stable",
		HeapMB:     MigrationHeapMB,
		Autostart:  false, // cutover controls the start
		Category:   instance.Persistent,
		PluginSets: []string{"bridges", "utility"},
		Migration:  true,
		SlotHolder: MigrationLockID,
	})
	if err != nil {
		return instance.Instance{}, err
	}
	if op.State != instance.OpSucceeded {
		if op.Error != nil {
			return instance.Instance{}, fmt.Errorf("%s: %s", op.Error.Code, op.Error.Message)
		}
		return instance.Instance{}, fmt.Errorf("migration create ended %s", op.State)
	}

	inst, err := m.cfg.Lifecycle.Get(ctx, op.InstanceID)
	if err != nil {
		// The instance exists (the create succeeded); a failed read must not
		// release a slot the instance now owns. Leave it in place for the
		// operator to inspect or destroy.
		locked = false
		return instance.Instance{}, err
	}
	if err := m.writeOps(inst, oldOps); err != nil {
		// The provisioned instance is now the migration's new global and owns
		// the migration slot, so the reservation is no longer a separate row:
		// keep the instance (and its slot) rather than releasing the slot out
		// from under it. The error tells the operator the tree is incomplete.
		locked = false
		return instance.Instance{}, err
	}
	locked = false
	return inst, nil
}

// lockSlot persists the migration reservation in a transaction. It is
// idempotent: an existing reservation is returned as-is.
func (m *Migrator) lockSlot(ctx context.Context) (instance.Slot, error) {
	tx, err := m.cfg.DB.BeginTx(ctx, nil)
	if err != nil {
		return instance.Slot{}, err
	}
	defer tx.Rollback()
	slot, err := m.cfg.Ports.AllocateTx(ctx, tx, MigrationLockID)
	if err != nil {
		return instance.Slot{}, err
	}
	if err := tx.Commit(); err != nil {
		return instance.Slot{}, err
	}
	return slot, nil
}

// ReleaseSlot frees the migration reservation (abort, or after cutover). It is
// idempotent and only ever deletes the migration-lock row itself, so a second
// call can never free a slot another create now holds.
func (m *Migrator) ReleaseSlot(ctx context.Context) error {
	tx, err := m.cfg.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := m.cfg.Ports.ReleaseTx(ctx, tx, MigrationLockID); err != nil {
		return err
	}
	return tx.Commit()
}

// oldProfile maps the legacy server.properties onto the instance profile. It
// reads only the keys the migration carries over and always disables
// whitelist enforcement.
func (m *Migrator) oldProfile() (instance.Profile, error) {
	path := filepath.Join(m.cfg.OldServerDir, "server.properties")
	b, err := os.ReadFile(path)
	if err != nil {
		return instance.Profile{}, fmt.Errorf("read old server profile %s: %w", path, err)
	}
	return ProfileFromProperties(m.cfg.Provision.Profile, b), nil
}

// ProfileFromProperties applies the old server's profile keys over base.
// Whitelist enforcement is always off; unparsable numeric values are ignored.
func ProfileFromProperties(base instance.Profile, data []byte) instance.Profile {
	p := base
	p.Whitelist = false
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimRight(v, "\r")
		switch k {
		case "motd":
			p.Motd = v
		case "gamemode":
			p.Gamemode = v
		case "difficulty":
			p.Difficulty = v
		case "view-distance":
			if n, err := strconv.Atoi(v); err == nil {
				p.ViewDistance = n
			}
		case "simulation-distance":
			if n, err := strconv.Atoi(v); err == nil {
				p.SimulationDistance = n
			}
		case "max-players":
			if n, err := strconv.Atoi(v); err == nil {
				p.MaxPlayers = n
			}
		case "level-name":
			p.LevelName = v
		}
	}
	return p
}

// readOldOps reads the legacy ops.json, if any. A missing file yields nil.
func (m *Migrator) readOldOps() ([]byte, error) {
	src, err := os.ReadFile(filepath.Join(m.cfg.OldServerDir, "ops.json"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return src, nil
}

// writeOps trims the legacy ops source to the configured identities. A missing
// old file yields the empty list, never the wholesale legacy file.
func (m *Migrator) writeOps(inst instance.Instance, src []byte) error {
	trimmed, err := instance.GenerateOpsJSON(m.cfg.AllowedOps, src)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(inst.WorkingDir(m.cfg.Provision.DataRoot), "ops.json"), trimmed, 0o644)
}
