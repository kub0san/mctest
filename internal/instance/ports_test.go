package instance

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"mctest/internal/store"
)

func newTestStore(t *testing.T) *sql.DB {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s.DB()
}

func beginTx(t *testing.T, db *sql.DB) *sql.Tx {
	t.Helper()
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tx.Rollback() })
	return tx
}

func TestSlotLayoutAndBounds(t *testing.T) {
	pm, err := NewPorts(8)
	if err != nil {
		t.Fatal(err)
	}
	db := newTestStore(t)
	ctx := context.Background()

	tx := beginTx(t, db)
	s0, err := pm.AllocateTx(ctx, tx, "global")
	if err != nil {
		t.Fatal(err)
	}
	if s0.Game != 25566 || s0.DevMCP != 25374 || s0.PaperWS != 25575 {
		t.Fatalf("slot0=%+v", s0)
	}
	s1, err := pm.AllocateTx(ctx, tx, "temp-1")
	if err != nil {
		t.Fatal(err)
	}
	if s1.Index != 1 || s1.Game != 25567 || s1.DevMCP != 25375 || s1.PaperWS != 25576 {
		t.Fatalf("slot1=%+v", s1)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	if _, err := NewPorts(10); err == nil {
		t.Fatal("pool 10 must be rejected: 25566+10-1 >= 25575")
	}
}

func TestAllocateTxConcurrentConnections(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "db.sqlite")
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	pm, err := NewPorts(8)
	if err != nil {
		t.Fatal(err)
	}

	const workers = 8
	var wg sync.WaitGroup
	results := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			db, err := sql.Open("sqlite", store.SQLiteDSN(path)+"&_txlock=immediate")
			if err != nil {
				results[i] = err
				return
			}
			defer db.Close()
			db.SetMaxOpenConns(1)
			tx, err := db.BeginTx(context.Background(), nil)
			if err != nil {
				results[i] = err
				return
			}
			if _, err := pm.AllocateTx(context.Background(), tx, fmt.Sprintf("inst-%d", i)); err != nil {
				tx.Rollback()
				results[i] = err
				return
			}
			results[i] = tx.Commit()
		}(i)
	}
	wg.Wait()

	ok, unavailable := 0, 0
	for _, err := range results {
		switch {
		case err == nil:
			ok++
		case strings.Contains(err.Error(), "PORT_UNAVAILABLE"):
			unavailable++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if ok != 7 || unavailable != 1 {
		t.Fatalf("ok=%d unavailable=%d, want 7/1", ok, unavailable)
	}
	var rows int
	if err := s.DB().QueryRow("SELECT COUNT(*) FROM ports").Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 7 {
		t.Fatalf("ports rows = %d, want 7", rows)
	}
	var distinct int
	if err := s.DB().QueryRow("SELECT COUNT(DISTINCT game) FROM ports").Scan(&distinct); err != nil {
		t.Fatal(err)
	}
	if distinct != 7 {
		t.Fatalf("duplicate game ports: %d distinct", distinct)
	}
}

func TestReservationPersistsAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "db.sqlite")
	s1, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	pm, _ := NewPorts(8)
	tx := beginTx(t, s1.DB())
	if _, err := pm.AllocateTx(context.Background(), tx, "temp-keep"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	s1.Close()

	s2, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	var slot int
	if err := s2.DB().QueryRow("SELECT slot FROM ports WHERE instance_id='temp-keep'").Scan(&slot); err != nil {
		t.Fatalf("reservation lost across reopen: %v", err)
	}

	// Only ReleaseTx frees it.
	tx2 := beginTx(t, s2.DB())
	if err := pm.ReleaseTx(context.Background(), tx2, "temp-keep"); err != nil {
		t.Fatal(err)
	}
	if err := tx2.Commit(); err != nil {
		t.Fatal(err)
	}
	var n int
	s2.DB().QueryRow("SELECT COUNT(*) FROM ports WHERE instance_id='temp-keep'").Scan(&n)
	if n != 0 {
		t.Fatalf("release left %d rows", n)
	}
}

func TestForeignClaimPerPort(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	pm, _ := NewPorts(8)
	ctx := context.Background()

	tx := beginTx(t, s.DB())
	slot, err := pm.AllocateTx(ctx, tx, "temp-claim")
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	for _, port := range []int{slot.Game, slot.DevMCP, slot.PaperWS} {
		// OccupyStart must consult the bind check per port and name the one that
		// is taken. A fake check keeps the test off real host ports (a leftover
		// server on a slot port would otherwise fail the listener, not the test).
		pm.bind = func(p int) error {
			if p == port {
				return fmt.Errorf("address in use")
			}
			return nil
		}
		err = pm.OccupyStart(ctx, s.DB(), "temp-claim")
		if err == nil || !strings.Contains(err.Error(), "PORT_UNAVAILABLE") || !strings.Contains(err.Error(), fmt.Sprint(port)) {
			t.Fatalf("port %d: err = %v, want PORT_UNAVAILABLE naming it", port, err)
		}
	}
}

// A rolled-back AllocateTx or ReleaseTx must not desync OccupyStart from the
// ports table: the DB is the only authority.
func TestOccupyStartFollowsRolledBackTransactions(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	pm, _ := NewPorts(8)
	pm.bind = func(int) error { return nil } // host ports are irrelevant here
	ctx := context.Background()

	// Allocate in a transaction that rolls back: no ghost reservation.
	tx := beginTx(t, s.DB())
	if _, err := pm.AllocateTx(ctx, tx, "never-committed"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := pm.OccupyStart(ctx, s.DB(), "never-committed"); err == nil {
		t.Fatal("rolled-back allocation left a ghost reservation")
	}

	// Release in a transaction that rolls back: the DB row still holds it.
	tx = beginTx(t, s.DB())
	if _, err := pm.AllocateTx(ctx, tx, "still-held"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx = beginTx(t, s.DB())
	if err := pm.ReleaseTx(ctx, tx, "still-held"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := pm.OccupyStart(ctx, s.DB(), "still-held"); err != nil {
		t.Fatalf("rolled-back release hid a live reservation: %v", err)
	}
}

func TestReassignMovesAllThreePorts(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	pm, _ := NewPorts(8)
	ctx := context.Background()

	tx := beginTx(t, s.DB())
	if _, err := pm.AllocateTx(ctx, tx, "other"); err != nil { // occupies slot 1
		t.Fatal(err)
	}
	mig, err := pm.AllocateTx(ctx, tx, "migration-src") // slot 2
	if err != nil {
		t.Fatal(err)
	}
	slot, err := pm.ReassignGlobalTx(ctx, tx, "migration-src")
	if err != nil {
		t.Fatal(err)
	}
	if slot.Index != 0 || slot.Game != 25566 || slot.DevMCP != 25374 || slot.PaperWS != 25575 {
		t.Fatalf("reassigned slot = %+v, want slot 0", slot)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var n int
	s.DB().QueryRow("SELECT COUNT(*) FROM ports WHERE instance_id='migration-src'").Scan(&n)
	if n != 1 {
		t.Fatalf("migration-src row count = %d", n)
	}
	s.DB().QueryRow("SELECT COUNT(*) FROM ports WHERE slot=?", mig.Index).Scan(&n)
	if n != 0 {
		t.Fatalf("old slot %d not freed", mig.Index)
	}
}
