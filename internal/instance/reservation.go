package instance

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"time"

	"mctest/internal/daemon/auth"
	"mctest/internal/fsutil"
)

// Reservation is one create's held quota: its slot, RAM and disk estimate.
// It stays counted by later creates until ReleaseReservationTx.
type Reservation struct {
	ID                string
	InstanceID        string
	OperationID       string
	HeapMB            int
	NonHeapMB         int
	DiskEstimateBytes int64
	Slot              int
}

// ReserveCreateTx performs the whole create admission inside the caller's
// transaction: quota check (instance cap, RAM, disk), slot allocation, and the
// instance, operation and reservation rows. Any failure leaves the caller's
// transaction clean; the caller rolls it back.
func (l *Lifecycle) ReserveCreateTx(ctx context.Context, tx *sql.Tx, req CreateRequest, p auth.Principal) (Reservation, error) {
	req, err := normalizeCreate(req, p)
	if err != nil {
		return Reservation{}, err
	}
	if req.HeapMB == 0 {
		req.HeapMB = l.cfg.DefaultHeapMB
	}
	// R29 defaults: agent temp -> timeout, admin temp -> preserve-manual,
	// persistent -> no automatic policy. A timeout instance always gets a TTL
	// deadline so the sweeper can honour it without guessing a creation time.
	if req.CleanupPolicy == "" {
		req.CleanupPolicy = DefaultPolicy(req.Category, req.Owner)
	}
	if req.CleanupPolicy == Timeout && req.TTLHours == 0 {
		req.TTLHours = l.cfg.TempTTLHours
	}
	if req.HeapMB < l.cfg.MinHeapMB {
		return Reservation{}, auth.Coded("INVALID_STATE", "heap_mb %d below min_heap_mb %d", req.HeapMB, l.cfg.MinHeapMB)
	}
	countsRAM := req.Autostart
	needRAM := 0
	if countsRAM {
		needRAM = req.HeapMB + l.nonHeapMB()
	}

	active, err := activeCountTx(ctx, tx)
	if err != nil {
		return Reservation{}, err
	}
	if active+1 > l.cfg.MaxConcurrentInstances {
		return Reservation{}, auth.Coded("QUOTA_EXCEEDED",
			"instance limit reached: %d active of %d", active, l.cfg.MaxConcurrentInstances)
	}

	ramUsed, err := l.ramUsedTx(ctx, tx, "")
	if err != nil {
		return Reservation{}, err
	}
	if ramUsed+needRAM > l.cfg.RAMBudgetMB {
		return Reservation{}, auth.Coded("QUOTA_EXCEEDED",
			"RAM quota exceeded: %d MB used + %d MB requested > %d MB budget",
			ramUsed, needRAM, l.cfg.RAMBudgetMB)
	}

	diskUsed, err := l.diskUsedTx(ctx, tx, "")
	if err != nil {
		return Reservation{}, err
	}
	if diskUsed+DiskEstimatePerInstanceBytes > l.cfg.DiskBudgetBytes {
		return Reservation{}, auth.Coded("QUOTA_EXCEEDED",
			"disk quota exceeded: %d bytes used + %d estimated > %d bytes budget",
			diskUsed, DiskEstimatePerInstanceBytes, l.cfg.DiskBudgetBytes)
	}

	instanceID, err := newID()
	if err != nil {
		return Reservation{}, err
	}
	opID, err := newID()
	if err != nil {
		return Reservation{}, err
	}
	resID, err := newID()
	if err != nil {
		return Reservation{}, err
	}

	slot, err := l.allocateCreateSlotTx(ctx, tx, req, instanceID)
	if err != nil {
		return Reservation{}, err
	}

	var expires any
	if req.TTLHours > 0 {
		expires = time.Now().Add(time.Duration(req.TTLHours) * time.Hour).UTC().Format(tsLayout)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO instances(id, state, category, owner, credential_id,
			session_id, cleanup_policy, ttl_hours, expires_at, heap_mb, slot, dir, last_activity_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?, '', ?)`,
		instanceID, string(CREATED), string(req.Category), req.Owner, nullStr(req.CredentialID),
		nullStr(req.SessionID), string(req.CleanupPolicy), req.TTLHours, expires, req.HeapMB, slot.Index, nowTS()); err != nil {
		return Reservation{}, err
	}
	if err := insertOperation(ctx, tx, Operation{
		ID: opID, Kind: "create", InstanceID: instanceID, State: OpQueued, TerminalIntent: "none",
	}); err != nil {
		return Reservation{}, err
	}
	counts := 0
	if countsRAM {
		counts = 1
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO reservations(id, instance_id, operation_id, heap_mb,
			non_heap_mb, disk_estimate_bytes, slot, counts_ram) VALUES (?,?,?,?,?,?,?,?)`,
		resID, instanceID, opID, req.HeapMB, l.nonHeapMB(), DiskEstimatePerInstanceBytes, slot.Index, counts); err != nil {
		return Reservation{}, err
	}
	return Reservation{
		ID:                resID,
		InstanceID:        instanceID,
		OperationID:       opID,
		HeapMB:            req.HeapMB,
		NonHeapMB:         l.nonHeapMB(),
		DiskEstimateBytes: DiskEstimatePerInstanceBytes,
		Slot:              slot.Index,
	}, nil
}

// allocateCreateSlotTx picks the slot of a new create. An ordinary create
// takes the lowest free pool slot. A migration create (req.SlotHolder) takes
// over the slot its holder already reserved instead of allocating a second
// one (#37); the holder is released only here, in the same transaction that
// creates the instance, so a failure leaves the migration reservation intact.
func (l *Lifecycle) allocateCreateSlotTx(ctx context.Context, tx *sql.Tx, req CreateRequest, instanceID string) (Slot, error) {
	if req.SlotHolder == "" {
		return l.ports.AllocateTx(ctx, tx, instanceID)
	}
	if !req.Migration {
		return Slot{}, auth.Coded("INVALID_REQUEST", "a slot reservation can only be adopted by a migration create")
	}
	var index int
	err := tx.QueryRowContext(ctx, `SELECT slot FROM ports WHERE instance_id = ?`, req.SlotHolder).Scan(&index)
	if errors.Is(err, sql.ErrNoRows) {
		return Slot{}, auth.Coded("PORT_UNAVAILABLE", "reserved slot for %s is not held", req.SlotHolder)
	}
	if err != nil {
		return Slot{}, err
	}
	return l.ports.ReserveTx(ctx, tx, instanceID, index, req.SlotHolder)
}

// ReleaseReservationTx frees a reservation and its port slot. It is
// idempotent: releasing twice (or an unknown id) is a no-op, never a double
// free.
func (l *Lifecycle) ReleaseReservationTx(ctx context.Context, tx *sql.Tx, reservationID string) error {
	var instanceID string
	var released sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT instance_id, released_at FROM reservations WHERE id = ?`,
		reservationID).Scan(&instanceID, &released)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if released.Valid {
		return nil // already released: never free the slot twice
	}
	if err := l.ports.ReleaseTx(ctx, tx, instanceID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE reservations SET state = 'released', released_at = ?
		WHERE id = ? AND released_at IS NULL`, nowTS(), reservationID)
	return err
}

// RecheckStartTx re-validates resources inside the start operation, after a
// reservation may have been made with autostart=false: RAM now counts for the
// process and the slot must still be held. Bind-testing the ports happens in
// OccupyStart immediately before the launch.
func (l *Lifecycle) RecheckStartTx(ctx context.Context, tx *sql.Tx, instanceID string) error {
	inst, err := loadInstance(ctx, tx, instanceID)
	if errors.Is(err, sql.ErrNoRows) {
		return notFound()
	}
	if err != nil {
		return err
	}
	if inst.State != STOPPED && inst.State != FAILED {
		return auth.Coded("INVALID_STATE", "cannot start instance in state %s", inst.State)
	}
	ramUsed, err := l.ramUsedTx(ctx, tx, instanceID)
	if err != nil {
		return err
	}
	if ramUsed+inst.HeapMB+l.nonHeapMB() > l.cfg.RAMBudgetMB {
		return auth.Coded("QUOTA_EXCEEDED",
			"RAM quota exceeded at start: %d MB used + %d MB requested > %d MB budget",
			ramUsed, inst.HeapMB+l.nonHeapMB(), l.cfg.RAMBudgetMB)
	}
	var slot int
	err = tx.QueryRowContext(ctx, `SELECT slot FROM ports WHERE instance_id = ?`, instanceID).Scan(&slot)
	if errors.Is(err, sql.ErrNoRows) {
		return auth.Coded("PORT_UNAVAILABLE", "no port reservation held for %s", instanceID)
	}
	if err != nil {
		return err
	}
	// Rehydrate the manager's in-memory reservation view: OccupyStart consults
	// it, and a fresh process (CLI, daemon restart) starts with an empty map.
	if l.ports != nil {
		if _, err := l.ports.AllocateTx(ctx, tx, instanceID); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE reservations SET counts_ram = 1
		WHERE instance_id = ? AND released_at IS NULL`, instanceID)
	return err
}

// activeCountTx counts distinct instances that hold or will hold a running
// server: STARTING/READY/STOPPING instances, pending create operations and
// held reservations. STOPPED and FAILED instances have no process, so they do
// not consume the concurrency cap (design 10.4/R14 counts running instances);
// their ports and RAM estimates are tracked and released separately.
func activeCountTx(ctx context.Context, tx *sql.Tx) (int, error) {
	var n int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM (
			SELECT id AS ref FROM instances WHERE state IN ('STARTING','READY','STOPPING')
			UNION
			SELECT 'global' FROM ports p WHERE p.slot = 0
				AND NOT EXISTS (SELECT 1 FROM instances i WHERE i.id = p.instance_id)
			UNION
			SELECT instance_id FROM operations WHERE kind = 'create' AND state IN ('queued','running')
			UNION
			SELECT r.instance_id FROM reservations r WHERE r.released_at IS NULL
				AND NOT EXISTS (SELECT 1 FROM instances i WHERE i.id = r.instance_id
					AND i.state IN ('STOPPED','FAILED','CLEANUP_FAILED')))`).Scan(&n)
	return n, err
}

// ramUsedTx is the RAM already committed: the daemon reserve plus running
// instances plus held reservations that count RAM. A running instance is not
// double-counted with its own reservation. exclude drops one instance's
// reservation (used by RecheckStartTx).
func (l *Lifecycle) ramUsedTx(ctx context.Context, tx *sql.Tx, exclude string) (int, error) {
	var running int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(i.heap_mb + ?), 0) FROM instances i
			WHERE i.state IN ('STARTING','READY','STOPPING')
			  AND NOT EXISTS (SELECT 1 FROM reservations r WHERE r.instance_id = i.id AND r.released_at IS NULL)`,
		l.nonHeapMB()).Scan(&running); err != nil {
		return 0, err
	}
	var reserved int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(heap_mb + non_heap_mb), 0)
		FROM reservations WHERE released_at IS NULL AND counts_ram = 1 AND instance_id <> ?`,
		exclude).Scan(&reserved); err != nil {
		return 0, err
	}
	return l.daemonReserveMB() + running + reserved, nil
}

// diskUsedTx is the disk already committed. With a data root it is the actual
// footprint of the managed data set (fsutil.DataRootUsage, the same set
// baseline retention prunes) plus estimates for reservations whose instance
// directory is not on disk yet. Without one (unit tests, embedded use) it falls
// back to estimates only: held reservations plus one estimate per instance.
func (l *Lifecycle) diskUsedTx(ctx context.Context, tx *sql.Tx, exclude string) (int64, error) {
	var reserved int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(disk_estimate_bytes), 0)
		FROM reservations WHERE released_at IS NULL AND instance_id <> ?`, exclude).Scan(&reserved); err != nil {
		return 0, err
	}
	if l.cfg.DataRoot != "" {
		actual, err := fsutil.DataRootUsage(l.cfg.DataRoot)
		if err != nil {
			return 0, err
		}
		pending, err := pendingReservationBytesTx(ctx, tx, exclude)
		if err != nil {
			return 0, err
		}
		return actual + pending, nil
	}
	var instances int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM instances i
		WHERE i.state <> 'DELETED'
		  AND NOT EXISTS (SELECT 1 FROM reservations r WHERE r.instance_id = i.id AND r.released_at IS NULL)`).Scan(&instances); err != nil {
		return 0, err
	}
	return reserved + int64(instances)*DiskEstimatePerInstanceBytes, nil
}

// pendingReservationBytesTx sums reservation estimates whose instance
// directory does not exist yet, so an in-flight create is counted once: the
// estimate while its files are absent, the real files afterwards.
func pendingReservationBytesTx(ctx context.Context, tx *sql.Tx, exclude string) (int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT r.disk_estimate_bytes, COALESCE(i.dir, '')
		FROM reservations r LEFT JOIN instances i ON i.id = r.instance_id
		WHERE r.released_at IS NULL AND r.instance_id <> ?`, exclude)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var pending int64
	for rows.Next() {
		var estimate int64
		var dir string
		if err := rows.Scan(&estimate, &dir); err != nil {
			return 0, err
		}
		if dir == "" {
			pending += estimate
			continue
		}
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			pending += estimate
		}
	}
	return pending, rows.Err()
}
