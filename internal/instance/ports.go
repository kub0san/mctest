// Package instance owns managed Minecraft server instances: ports, process
// supervision, lifecycle and configuration generation.
package instance

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
)

// Slot is one row of the port table: slot k maps to a fixed offset from each
// service base. Slot 0 is reserved for the global instance.
type Slot struct {
	Index      int
	InstanceID string
	Game       int
	DevMCP     int
	PaperWS    int
}

const (
	gameBase    = 25566
	devMCPBase  = 25374
	paperWSBase = 25575
)

// PortManager hands out slots. Pool size counts TOTAL slots including slot 0
// (default 8 = slot 0 global + slots 1-7 ephemeral).
type PortManager struct {
	size int
	// bind is the advisory availability check; nil means BindTest. Tests
	// inject a no-op so fake-process lifecycles never depend on host ports.
	bind func(int) error

	mu   sync.Mutex
	byID map[string]Slot // reservations seen by this manager (OccupyStart uses it)
}

// NewPorts validates the pool size: the game range must never reach the
// Paper WS base (25575, also RCON's default port).
func NewPorts(size int) (*PortManager, error) {
	if size < 1 {
		return nil, fmt.Errorf("port pool size %d must be >= 1", size)
	}
	if gameBase+size-1 >= paperWSBase {
		return nil, fmt.Errorf("port pool size %d too large: game range would reach the Paper WS base %d", size, paperWSBase)
	}
	return &PortManager{size: size, byID: map[string]Slot{}}, nil
}

// Size is the total slot count (including slot 0).
func (pm *PortManager) Size() int { return pm.size }

// SetBindCheckForTest replaces the advisory availability check; production
// code never sets it. Tests in other packages inject a no-op or a fake so
// fake-process lifecycles never depend on real host ports.
func (pm *PortManager) SetBindCheckForTest(f func(int) error) { pm.bind = f }

// AllocateTx reserves the lowest free slot for instanceID inside the caller's
// transaction. Idempotent: an existing reservation is returned as-is. Unique
// constraints on every port column make concurrent duplicates impossible.
func (pm *PortManager) AllocateTx(ctx context.Context, tx *sql.Tx, instanceID string) (Slot, error) {
	var existing Slot
	err := tx.QueryRowContext(ctx,
		`SELECT slot, game, devmcp, paperws FROM ports WHERE instance_id = ?`, instanceID).
		Scan(&existing.Index, &existing.Game, &existing.DevMCP, &existing.PaperWS)
	if err == nil {
		existing.InstanceID = instanceID
		pm.remember(existing)
		return existing, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Slot{}, err
	}

	used := map[int]bool{}
	rows, err := tx.QueryContext(ctx, `SELECT slot FROM ports`)
	if err != nil {
		return Slot{}, err
	}
	for rows.Next() {
		var k int
		if err := rows.Scan(&k); err != nil {
			rows.Close()
			return Slot{}, err
		}
		used[k] = true
	}
	rows.Close()

	slot := -1
	if instanceID == "global" {
		if used[0] {
			return Slot{}, fmt.Errorf("PORT_UNAVAILABLE: slot 0 is reserved for the global instance and already taken")
		}
		slot = 0
	} else {
		for k := 1; k < pm.size; k++ {
			if !used[k] {
				slot = k
				break
			}
		}
	}
	if slot == -1 {
		return Slot{}, fmt.Errorf("PORT_UNAVAILABLE: no free slot in pool of %d", pm.size)
	}

	s := Slot{Index: slot, InstanceID: instanceID, Game: gameBase + slot, DevMCP: devMCPBase + slot, PaperWS: paperWSBase + slot}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO ports(instance_id, slot, game, devmcp, paperws) VALUES (?,?,?,?,?)`,
		s.InstanceID, s.Index, s.Game, s.DevMCP, s.PaperWS); err != nil {
		return Slot{}, err
	}
	pm.remember(s)
	return s, nil
}

// ReleaseTx frees the reservation. Called only on confirmed instance deletion.
func (pm *PortManager) ReleaseTx(ctx context.Context, tx *sql.Tx, instanceID string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM ports WHERE instance_id = ?`, instanceID); err != nil {
		return err
	}
	pm.mu.Lock()
	delete(pm.byID, instanceID)
	pm.mu.Unlock()
	return nil
}

// ReassignGlobalTx moves instanceID onto slot 0 in one transaction, freeing
// its old slot and replacing any previous global row (migration cutover). The
// reservation stays keyed to instanceID: the instance keeps its id, and
// loadInstance/RecheckStartTx look the row up by that id.
func (pm *PortManager) ReassignGlobalTx(ctx context.Context, tx *sql.Tx, instanceID string) (Slot, error) {
	var oldIndex int
	err := tx.QueryRowContext(ctx, `SELECT slot FROM ports WHERE instance_id = ?`, instanceID).Scan(&oldIndex)
	if errors.Is(err, sql.ErrNoRows) {
		return Slot{}, fmt.Errorf("INVALID_STATE: %s has no reservation", instanceID)
	}
	if err != nil {
		return Slot{}, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM ports WHERE instance_id IN (?, 'global')`, instanceID); err != nil {
		return Slot{}, err
	}
	s := Slot{Index: 0, InstanceID: instanceID, Game: gameBase, DevMCP: devMCPBase, PaperWS: paperWSBase}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO ports(instance_id, slot, game, devmcp, paperws) VALUES (?,?,?,?,?)`,
		s.InstanceID, s.Index, s.Game, s.DevMCP, s.PaperWS); err != nil {
		return Slot{}, err
	}
	pm.remember(s)
	return s, nil
}

// OccupyStart re-bind-tests every port of the reservation right before the
// server process starts. It consults this manager's reservations; the daemon
// rehydrates them at startup by calling AllocateTx (idempotent) per instance.
func (pm *PortManager) OccupyStart(ctx context.Context, instanceID string) error {
	pm.mu.Lock()
	s, ok := pm.byID[instanceID]
	pm.mu.Unlock()
	if !ok {
		return fmt.Errorf("INVALID_STATE: no reservation for %s in this manager", instanceID)
	}
	bind := pm.bind
	if bind == nil {
		bind = BindTest
	}
	for _, pp := range []struct {
		port int
		role string
	}{{s.Game, "game"}, {s.DevMCP, "DeveloperMCP"}, {s.PaperWS, "PaperWS"}} {
		if err := bind(pp.port); err != nil {
			return fmt.Errorf("PORT_UNAVAILABLE: %s port %d held by %s", pp.role, pp.port, describePortOwner(pp.port))
		}
	}
	return nil
}

func (pm *PortManager) remember(s Slot) {
	pm.mu.Lock()
	pm.byID[s.InstanceID] = s
	pm.mu.Unlock()
}
