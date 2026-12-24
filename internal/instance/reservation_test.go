package instance

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"mctest/internal/daemon/auth"
	"mctest/internal/store"
)

// openImmediate opens an independent connection whose transactions BEGIN
// IMMEDIATE, so concurrent reservers serialize on the SQLite write lock.
func openImmediate(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", store.SQLiteDSN(path)+"&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

func adminPrincipal() auth.Principal {
	return auth.Principal{CredentialID: "admin-1", Class: "admin"}
}

// raceCreate runs one ReserveCreateTx per goroutine on its own connection and
// returns each result error.
func raceCreate(t *testing.T, path string, l *Lifecycle, req CreateRequest, n int) []error {
	t.Helper()
	results := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			db := openImmediate(t, path)
			tx, err := db.BeginTx(context.Background(), nil)
			if err != nil {
				results[i] = err
				return
			}
			if _, err := l.ReserveCreateTx(context.Background(), tx, req, adminPrincipal()); err != nil {
				tx.Rollback()
				results[i] = err
				return
			}
			results[i] = tx.Commit()
		}(i)
	}
	wg.Wait()
	return results
}

func TestReserveCreateTxEnforcesGlobalRAM(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "db.sqlite")
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	l := testLifecycle(t, s.DB(), LifecycleConfig{
		RAMBudgetMB:            2048,
		MaxConcurrentInstances: 8,
		DiskBudgetBytes:        100 << 30,
		PortPoolSize:           8,
	})

	req := CreateRequest{HeapMB: 1024, Autostart: true, Category: Temporary}
	results := raceCreate(t, path, l, req, 2)

	ok, quota := 0, 0
	for _, err := range results {
		switch {
		case err == nil:
			ok++
		case auth.CodeOf(err) == "QUOTA_EXCEEDED":
			quota++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if ok != 1 || quota != 1 {
		t.Fatalf("ok=%d quota=%d, want exactly one of each", ok, quota)
	}

	var heap, nonheap int
	if err := s.DB().QueryRow(`SELECT COALESCE(SUM(heap_mb),0), COALESCE(SUM(non_heap_mb),0)
		FROM reservations WHERE released_at IS NULL`).Scan(&heap, &nonheap); err != nil {
		t.Fatal(err)
	}
	if total := heap + nonheap + DaemonReserveMB; total > 2048 {
		t.Fatalf("reserved RAM %d MB exceeds the 2048 MB budget", total)
	}
}

func TestReserveCreateTxEnforcesDiskAndSlots(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "db.sqlite")
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Room for exactly one 1 GiB instance estimate.
	l := testLifecycle(t, s.DB(), LifecycleConfig{
		RAMBudgetMB:            8192,
		MaxConcurrentInstances: 8,
		DiskBudgetBytes:        DiskEstimatePerInstanceBytes + (256 << 20),
		PortPoolSize:           8,
	})

	req := CreateRequest{HeapMB: 1024, Autostart: false, Category: Temporary}
	results := raceCreate(t, path, l, req, 2)

	ok := 0
	for _, err := range results {
		if err == nil {
			ok++
			continue
		}
		if code := auth.CodeOf(err); code != "QUOTA_EXCEEDED" && !strings.Contains(err.Error(), "PORT_UNAVAILABLE") {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if ok != 1 {
		t.Fatalf("succeeded creates = %d, want exactly 1 within the disk budget", ok)
	}
	if n := countRows(t, s.DB(), `SELECT COUNT(*) FROM reservations WHERE released_at IS NULL`); n != 1 {
		t.Fatalf("held reservations = %d, want 1", n)
	}
	if n := countRows(t, s.DB(), `SELECT COUNT(*) FROM ports`); n != 1 {
		t.Fatalf("port rows = %d, want 1 (the loser leaves no port row)", n)
	}
	if n := countRows(t, s.DB(), `SELECT COUNT(*) FROM instances WHERE state <> 'DELETED'`); n != 1 {
		t.Fatalf("active instances = %d, want 1", n)
	}
}

// TestReserveCreateTxCountsDataRootFootprint: with a data root, cached jars and
// other managed data count against the same budget as reservations, so a
// create is refused once they fill it.
func TestReserveCreateTxCountsDataRootFootprint(t *testing.T) {
	dir := t.TempDir()
	s, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	dataRoot := t.TempDir()
	cache := filepath.Join(dataRoot, "cache")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	const cached = 2 << 20
	if err := os.WriteFile(filepath.Join(cache, "paper.jar"), make([]byte, cached), 0o644); err != nil {
		t.Fatal(err)
	}
	// Room for one estimate, but not for the estimate plus the cached jar.
	l := testLifecycle(t, s.DB(), LifecycleConfig{
		RAMBudgetMB:            8192,
		MaxConcurrentInstances: 8,
		DiskBudgetBytes:        DiskEstimatePerInstanceBytes + (1 << 20),
		PortPoolSize:           8,
		DataRoot:               dataRoot,
	})

	tx, err := s.DB().BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, err = l.ReserveCreateTx(context.Background(), tx, CreateRequest{HeapMB: 1024, Autostart: false, Category: Temporary}, adminPrincipal())
	if auth.CodeOf(err) != "QUOTA_EXCEEDED" {
		t.Fatalf("reserve with a full cache = %v, want QUOTA_EXCEEDED", err)
	}
}

func TestActiveCountIncludesGlobal(t *testing.T) {
	db, _ := newTestDB(t)
	l := testLifecycle(t, db, LifecycleConfig{MaxConcurrentInstances: 1})
	ctx := internalCtx()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.ports.AllocateTx(ctx, tx, "global"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	tx, err = db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, err = l.ReserveCreateTx(ctx, tx, CreateRequest{HeapMB: 1024, Autostart: false}, adminPrincipal())
	if auth.CodeOf(err) != "QUOTA_EXCEEDED" {
		t.Fatalf("reserve with global running = %v, want QUOTA_EXCEEDED (global counts toward the cap)", err)
	}
}

func TestProductionCreateUsesImmediateTransaction(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "db.sqlite")
	dsn := store.SQLiteDSN(path)
	if !strings.Contains(dsn, "_txlock=immediate") {
		t.Fatalf("production DSN %q must BEGIN IMMEDIATE", dsn)
	}

	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()

	// A production transaction must hold the write lock from BEGIN: an idle
	// deferred transaction would let the second writer in.
	tx, err := s.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	other, err := sql.Open("sqlite", strings.Split(dsn, "?")[0]+"?_pragma=busy_timeout(100)")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	other.SetMaxOpenConns(1)
	if _, err := other.ExecContext(ctx, `INSERT INTO app_meta(key, value) VALUES ('race', 'loser')`); err == nil {
		t.Fatal("production BeginTx did not take the write lock at BEGIN: the second writer got in")
	}
}

// A stopped or failed instance holds no process, so it must not consume the
// concurrency cap; a running one still does (#97).
func TestCapCountsOnlyRunningInstances(t *testing.T) {
	db, _ := newTestDB(t)
	l := testLifecycle(t, db, LifecycleConfig{MaxConcurrentInstances: 1})
	ctx := internalCtx()
	req := CreateRequest{HeapMB: 1024, Autostart: false, Category: Temporary}

	create := func() string {
		t.Helper()
		op, err := l.Create(ctx, req)
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		return op.InstanceID
	}
	setState := func(id string, st State) {
		t.Helper()
		if _, err := db.Exec(`UPDATE instances SET state = ? WHERE id = ?`, string(st), id); err != nil {
			t.Fatal(err)
		}
	}

	stopped := create()
	setState(stopped, STOPPED)
	failed := create() // a STOPPED instance must not block this
	setState(failed, FAILED)
	running := create() // nor a FAILED one (its reservation is still held)
	setState(running, READY)
	if _, err := l.Create(ctx, req); auth.CodeOf(err) != "QUOTA_EXCEEDED" {
		t.Fatalf("create with a running instance = %v, want QUOTA_EXCEEDED", err)
	}
}

func TestReleaseReservationIdempotent(t *testing.T) {
	db, _ := newTestDB(t)
	l := testLifecycle(t, db, LifecycleConfig{})
	ctx := internalCtx()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := l.ReserveCreateTx(ctx, tx, CreateRequest{HeapMB: 1024, Autostart: false, Category: Temporary}, adminPrincipal())
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	tx, err = db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.ReleaseReservationTx(ctx, tx, res.ID); err != nil {
		t.Fatalf("first release: %v", err)
	}
	if err := l.ReleaseReservationTx(ctx, tx, res.ID); err != nil {
		t.Fatalf("second release must be a no-op, got %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM ports WHERE instance_id=?`, res.InstanceID); n != 0 {
		t.Fatalf("port row left after release: %d", n)
	}

	// The freed slot is reusable by the next create.
	tx, err = db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	next, err := l.ReserveCreateTx(ctx, tx, CreateRequest{HeapMB: 1024, Autostart: false, Category: Temporary}, adminPrincipal())
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if next.Slot != res.Slot {
		t.Fatalf("reused slot = %d, want the released slot %d", next.Slot, res.Slot)
	}
}
