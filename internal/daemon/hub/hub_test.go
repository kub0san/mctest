package hub

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeClock makes the bounded startup wait deterministic: sleeping advances
// time instead of blocking.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fakeClock) Sleep(d time.Duration) {
	f.mu.Lock()
	f.now = f.now.Add(d)
	f.mu.Unlock()
}

type fakeProc struct {
	code int
	done bool
}

func (p *fakeProc) Exited() (int, bool) { return p.code, p.done }

func newTestHub() *Hub {
	clk := &fakeClock{now: time.Unix(0, 0)}
	return &Hub{
		Port:         1, // never dialed: the probe is always faked
		Version:      "0.11.2",
		Clock:        clk.Now,
		Sleep:        clk.Sleep,
		StartTimeout: time.Second,
		PollInterval: time.Millisecond,
		Lookup:       func(int) (ProcessInfo, bool) { return ProcessInfo{}, false },
	}
}

// TestWaitLockKeepsItsOwnDeadline: a cold-start wait holds the state lock, but
// a concurrent Status and a second Ensure still return when their own contexts
// end instead of blocking for the whole start budget.
func TestWaitLockKeepsItsOwnDeadline(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{})
	h := newTestHub()
	h.StartTimeout = time.Hour
	h.Clock = time.Now
	h.Sleep = func(time.Duration) {
		select {
		case <-entered:
		default:
			close(entered)
		}
		<-release
	}
	h.Probe = func(context.Context, string) (Health, error) { return Health{}, ErrNotListening }
	h.Spawn = func(context.Context) (Process, error) { return &fakeProc{}, nil }

	ensureCtx, ensureCancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := h.Ensure(ensureCtx)
		done <- err
	}()
	<-entered // Ensure is inside its wait, holding the lock

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	st := h.Status(ctx)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Status blocked %s behind Ensure's wait, want its own deadline", elapsed)
	}
	if !strings.Contains(st.Detail, "hub busy") {
		t.Fatalf("status = %+v, want the busy detail", st)
	}

	if _, err := h.Ensure(ctx); err == nil || !strings.Contains(err.Error(), "CRAFTWIRE_HUB_STARTUP") {
		t.Fatalf("second Ensure = %v, want a startup error at its own deadline", err)
	}

	ensureCancel()
	close(release)
	if err := <-done; err == nil {
		t.Fatal("the first Ensure must end with an error")
	}
}

// TestEnsureIsSerialized: many concurrent Ensure calls spawn exactly one hub;
// the rest observe the healthy one (mutex plus a re-check under the lock).
func TestEnsureIsSerialized(t *testing.T) {
	var spawns, healthy int32
	h := newTestHub()
	h.Probe = func(context.Context, string) (Health, error) {
		if atomic.LoadInt32(&healthy) == 0 {
			return Health{}, ErrNotListening
		}
		return Health{Version: "0.11.2", Instances: []string{"1-abc"}}, nil
	}
	h.Spawn = func(context.Context) (Process, error) {
		atomic.AddInt32(&spawns, 1)
		atomic.StoreInt32(&healthy, 1)
		return &fakeProc{}, nil // stays alive
	}

	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	statuses := make([]Status, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			statuses[i], errs[i] = h.Ensure(context.Background())
		}(i)
	}
	wg.Wait()

	if got := atomic.LoadInt32(&spawns); got != 1 {
		t.Fatalf("spawns = %d, want exactly 1", got)
	}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("Ensure[%d] = %v, want the shared healthy hub", i, err)
		}
		if !statuses[i].Compatible {
			t.Fatalf("Ensure[%d] status = %+v, want a compatible hub", i, statuses[i])
		}
	}
}

// TestEnsureHubExitsImmediately: a spawned hub that dies is reported with its
// exit code, bounded - it is never respawned in a loop.
func TestEnsureHubExitsImmediately(t *testing.T) {
	var spawns, sleeps int32
	h := newTestHub()
	h.Probe = func(context.Context, string) (Health, error) { return Health{}, ErrNotListening }
	h.Spawn = func(context.Context) (Process, error) {
		atomic.AddInt32(&spawns, 1)
		return &fakeProc{code: 7, done: true}, nil
	}
	h.Sleep = func(time.Duration) { atomic.AddInt32(&sleeps, 1) }

	_, err := h.Ensure(context.Background())
	if err == nil {
		t.Fatal("Ensure succeeded although the spawned hub exited")
	}
	if !strings.Contains(err.Error(), "7") {
		t.Fatalf("error must name the exit code, got %v", err)
	}
	if got := atomic.LoadInt32(&spawns); got != 1 {
		t.Fatalf("spawns = %d, want 1 (no respawn)", got)
	}
	if got := atomic.LoadInt32(&sleeps); got != 0 {
		t.Fatalf("sleeps = %d, want 0: an exited hub is detected before waiting", got)
	}
}

// TestIncompatibleVersionOnPort: a hub of another version is never replaced.
func TestIncompatibleVersionOnPort(t *testing.T) {
	foreign := ProcessInfo{PID: 42, Exe: `C:\Program Files\nodejs\node.exe`, CreationTime: time.Unix(100, 0)}
	h := newTestHub()
	h.Probe = func(context.Context, string) (Health, error) { return Health{Version: "0.9.0"}, nil }
	h.Lookup = func(int) (ProcessInfo, bool) { return foreign, true }
	spawned := false
	h.Spawn = func(context.Context) (Process, error) { spawned = true; return &fakeProc{}, nil }

	_, err := h.Ensure(context.Background())
	if err == nil {
		t.Fatal("Ensure spawned over an incompatible hub")
	}
	if spawned {
		t.Fatal("Spawn was called: an incompatible hub must never be replaced")
	}
	if !strings.Contains(err.Error(), "0.9.0") {
		t.Fatalf("error must report the observed version, got %v", err)
	}
	st := h.Status(context.Background())
	if !st.Listening || st.Compatible {
		t.Fatalf("status = %+v, want listening and incompatible", st)
	}
	if st.Version != "0.9.0" {
		t.Fatalf("status version = %q, want the observed 0.9.0", st.Version)
	}
}

// TestUnownedListenerNeverKilled: a foreign process on the hub port is
// reported, refused and left alone - ownership is never "somebody listens".
func TestUnownedListenerNeverKilled(t *testing.T) {
	foreign := ProcessInfo{PID: 4242, Exe: `C:\Python\python.exe`, CreationTime: time.Unix(200, 0)}
	alive := true
	h := newTestHub()
	h.Probe = func(context.Context, string) (Health, error) {
		return Health{}, fmt.Errorf("%w: no MCP response", ErrNoHandshake)
	}
	h.Lookup = func(int) (ProcessInfo, bool) { return foreign, true }
	spawned := false
	h.Spawn = func(context.Context) (Process, error) { spawned = true; return &fakeProc{}, nil }

	_, err := h.Ensure(context.Background())
	if err == nil {
		t.Fatal("Ensure accepted a listener that does not speak the hub protocol")
	}
	if spawned {
		t.Fatal("Spawn was called while a foreign process holds the port")
	}
	for _, want := range []string{"4242", "python.exe"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q must name the gathered identity %q", err, want)
		}
	}
	st := h.Status(context.Background())
	if !st.Listening || st.Owned {
		t.Fatalf("status = %+v, want listening and not owned", st)
	}
	if st.Process.PID != foreign.PID {
		t.Fatalf("status process = %+v, want the foreign identity", st.Process)
	}
	if !alive {
		t.Fatal("the foreign process was terminated")
	}
}

// TestOwnershipCapturedDuringWait: the listener only becomes resolvable after
// it has bound the port, so ownership must be re-captured during the bounded
// wait - not looked up once right after spawn (where it always misses).
func TestOwnershipCapturedDuringWait(t *testing.T) {
	spawned := ProcessInfo{PID: 77, Exe: `C:\node.exe`, CreationTime: time.Unix(500, 0)}
	listening := false
	probes := 0
	h := newTestHub()
	h.Probe = func(context.Context, string) (Health, error) {
		probes++
		if probes < 2 { // the first check happens before the spawn
			return Health{}, ErrNotListening
		}
		listening = true
		return Health{Version: "0.11.2"}, nil
	}
	h.Lookup = func(int) (ProcessInfo, bool) {
		if !listening { // the process exists but has not bound the port yet
			return ProcessInfo{}, false
		}
		return spawned, true
	}
	h.Spawn = func(context.Context) (Process, error) { return &fakeProc{}, nil }

	if _, err := h.Ensure(context.Background()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	st := h.Status(context.Background())
	if !st.Owned {
		t.Fatalf("status = %+v, want Owned for the spawned pid after the wait", st)
	}
	if !st.Spawned {
		t.Fatalf("status = %+v, want Spawned to distinguish it from an adopted hub", st)
	}
}

// An adopted, pre-existing hub is compatible but not reported as owned or
// spawned: no process identity of it was ever established.
func TestAdoptedHubIsNotOwned(t *testing.T) {
	h := newTestHub()
	h.Probe = func(context.Context, string) (Health, error) { return Health{Version: "0.11.2"}, nil }
	h.Lookup = func(int) (ProcessInfo, bool) {
		return ProcessInfo{PID: 12, Exe: `C:\node.exe`, CreationTime: time.Unix(100, 0)}, true
	}
	h.Spawn = func(context.Context) (Process, error) {
		t.Fatal("adopted hub must not be spawned")
		return nil, nil
	}
	st, err := h.Ensure(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !st.Compatible || st.Owned || st.Spawned {
		t.Fatalf("status = %+v, want compatible but adopted (not owned/spawned)", st)
	}
}

// TestDefaultHandshakeClosedPortIsNotListening: a free port is reported as
// absent (so Ensure may spawn) instead of as a foreign listener. This pins the
// connection-refused mapping of the real HTTP handshake.
func TestDefaultHandshakeClosedPortIsNotListening(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()

	_, err = mcpHandshake(context.Background(), fmt.Sprintf("http://127.0.0.1:%d", port), "")
	if !errors.Is(err, ErrNotListening) {
		t.Fatalf("err = %v, want ErrNotListening", err)
	}
}

// A hub this daemon spawned is reported as owned only while PID, exe and
// creation time still match; a recycled PID is not the same process.
func TestOwnershipRequiresFullIdentity(t *testing.T) {
	spawned := ProcessInfo{PID: 99, Exe: `C:\node.exe`, CreationTime: time.Unix(300, 0)}
	current := spawned
	healthy := false
	h := newTestHub()
	h.Probe = func(context.Context, string) (Health, error) {
		if !healthy {
			return Health{}, ErrNotListening
		}
		return Health{Version: "0.11.2"}, nil
	}
	h.Lookup = func(int) (ProcessInfo, bool) { return current, true }
	h.Spawn = func(context.Context) (Process, error) { healthy = true; return &fakeProc{}, nil }

	if _, err := h.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := h.Status(context.Background()); !st.Owned {
		t.Fatalf("status = %+v, want owned after spawning", st)
	}

	current.CreationTime = time.Unix(400, 0) // same PID and exe, different process
	if st := h.Status(context.Background()); st.Owned {
		t.Fatalf("status = %+v, want not owned for a different creation time", st)
	}
}

// TestEnsureCrossProcessGuard: two daemons sharing a hub port serialize Ensure
// through the cross-process lock, so only one hub is ever spawned and the
// loser adopts the winner's compatible hub (#34).
func TestEnsureCrossProcessGuard(t *testing.T) {
	lock := filepath.Join(t.TempDir(), "hub-7777.ensure.lock")
	var healthy, spawns int32
	releaseSpawn := make(chan struct{})
	h := newTestHub()
	h.EnsureLockPath = lock
	h.Probe = func(context.Context, string) (Health, error) {
		if atomic.LoadInt32(&healthy) == 0 {
			return Health{}, ErrNotListening
		}
		return Health{Version: "0.11.2"}, nil
	}
	h.Spawn = func(context.Context) (Process, error) {
		atomic.AddInt32(&spawns, 1)
		<-releaseSpawn // hold the cross-process lock while "spawning"
		atomic.StoreInt32(&healthy, 1)
		return &fakeProc{}, nil
	}

	first := make(chan error, 1)
	go func() {
		_, err := h.Ensure(context.Background())
		first <- err
	}()
	// Wait until the first Ensure is holding the lock inside Spawn.
	deadline := time.Now().Add(2 * time.Second)
	for atomic.LoadInt32(&spawns) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("first Ensure never reached Spawn")
		}
		time.Sleep(time.Millisecond)
	}

	// A second Hub (what a second daemon would hold) races for the same lock.
	second := newTestHub()
	second.EnsureLockPath = lock
	second.Probe = h.Probe
	second.Spawn = func(context.Context) (Process, error) {
		t.Error("the loser of the cross-process lock must never spawn a hub")
		return &fakeProc{}, nil
	}
	secondDone := make(chan error, 1)
	go func() {
		_, err := second.Ensure(context.Background())
		secondDone <- err
	}()

	close(releaseSpawn)
	if err := <-first; err != nil {
		t.Fatalf("first Ensure: %v", err)
	}
	if err := <-secondDone; err != nil {
		t.Fatalf("second Ensure: %v", err)
	}
	if got := atomic.LoadInt32(&spawns); got != 1 {
		t.Fatalf("spawns = %d, want exactly 1 across both Ensures", got)
	}
}

// TestEnsureLockRespectsContext: a daemon stuck behind another's Ensure (lock
// held) stops waiting at its own context deadline, never spawning a second
// hub.
func TestEnsureLockRespectsContext(t *testing.T) {
	lock := filepath.Join(t.TempDir(), "hub-7777.ensure.lock")
	// Simulate the winner holding the lock while it spawns and waits.
	release, err := lockHubFile(lock)
	if err != nil {
		t.Fatalf("take lock: %v", err)
	}
	defer release()

	h := newTestHub()
	h.EnsureLockPath = lock
	h.Sleep = func(d time.Duration) { time.Sleep(d) }
	h.Probe = func(context.Context, string) (Health, error) { return Health{}, ErrNotListening }
	spawned := false
	h.Spawn = func(context.Context) (Process, error) { spawned = true; return &fakeProc{}, nil }

	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = h.Ensure(ctx)
	if err == nil || !strings.Contains(err.Error(), "CRAFTWIRE_HUB_STARTUP") {
		t.Fatalf("Ensure = %v, want a startup error", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Ensure waited %s behind the lock, want its own deadline", elapsed)
	}
	if spawned {
		t.Fatal("Ensure spawned while another process held the singleton lock")
	}
}

// TestEnsureAdoptsHubStartedBehindLock: when the singleton lock is busy but
// the other process's hub comes up, the waiter adopts it (never spawns a
// second hub, never reports it as owned).
func TestEnsureAdoptsHubStartedBehindLock(t *testing.T) {
	lock := filepath.Join(t.TempDir(), "hub-7777.ensure.lock")
	release, err := lockHubFile(lock)
	if err != nil {
		t.Fatalf("take lock: %v", err)
	}

	h := newTestHub()
	h.EnsureLockPath = lock
	h.Sleep = func(d time.Duration) { time.Sleep(d) }
	var probes int32
	h.Probe = func(context.Context, string) (Health, error) {
		if atomic.AddInt32(&probes, 1) < 2 {
			return Health{}, ErrNotListening
		}
		return Health{Version: "0.11.2", Instances: []string{"1-abc"}}, nil
	}
	spawned := false
	h.Spawn = func(context.Context) (Process, error) { spawned = true; return &fakeProc{}, nil }

	done := make(chan struct{})
	go func() {
		time.Sleep(50 * time.Millisecond)
		release()
		close(done)
	}()
	st, err := h.Ensure(context.Background())
	<-done
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if spawned {
		t.Fatal("Ensure spawned although another process held the singleton lock")
	}
	if !st.Compatible || st.Owned || st.Spawned {
		t.Fatalf("status = %+v, want an adopted compatible hub", st)
	}
}
