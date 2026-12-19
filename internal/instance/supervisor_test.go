//go:build windows

package instance

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// helperExe builds the shared probe helper (spawns a descendant immediately,
// echoes stdin, blocks).
func helperExe(t *testing.T) string {
	t.Helper()
	exe := filepath.Join(t.TempDir(), "helper.exe")
	cmd := exec.Command("go", "build", "-o", exe, "mctest/docs/probes/winlaunch/helper")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build helper: %v\n%s", err, out)
	}
	return exe
}

func readLine(t *testing.T, r *bufio.Reader) string {
	t.Helper()
	type res struct {
		s   string
		err error
	}
	ch := make(chan res, 1)
	go func() {
		s, err := r.ReadString('\n')
		ch <- res{s, err}
	}()
	select {
	case got := <-ch:
		if got.err != nil {
			t.Fatalf("read: %v", got.err)
		}
		return strings.TrimSpace(got.s)
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for child output")
		return ""
	}
}

func childPID(t *testing.T, line string) uint32 {
	t.Helper()
	v, ok := strings.CutPrefix(line, "child=")
	if !ok {
		t.Fatalf("expected child=<pid>, got %q", line)
	}
	pid, err := strconv.ParseUint(v, 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	return uint32(pid)
}

func containsPID(pids []uint32, want uint32) bool {
	for _, p := range pids {
		if p == want {
			return true
		}
	}
	return false
}

func TestImmediateDescendantIsInJob(t *testing.T) {
	exe := helperExe(t)
	marker := filepath.Join(t.TempDir(), "marker.txt")
	sup := NewSupervisor()
	p, err := sup.Start(context.Background(), SuperviseRequest{Exe: exe, Args: []string{"--marker=" + marker}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	descendant := childPID(t, readLine(t, bufio.NewReader(p.Stdout())))

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("helper must have spawned its descendant before this check")
		}
		time.Sleep(20 * time.Millisecond)
	}

	pids, err := p.JobPIDs()
	if err != nil {
		t.Fatal(err)
	}
	if len(pids) != 2 || !containsPID(pids, p.PID()) || !containsPID(pids, descendant) {
		t.Fatalf("parent+descendant must both be in the job, got %v (parent %d, descendant %d)", pids, p.PID(), descendant)
	}
}

func TestDaemonStopLeavesEmptyJob(t *testing.T) {
	exe := helperExe(t)
	sup := NewSupervisor()
	p, err := sup.Start(context.Background(), SuperviseRequest{Exe: exe})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	descendant := childPID(t, readLine(t, bufio.NewReader(p.Stdout())))

	// The helper ignores `stop`, so StopGraceful must escalate to terminate.
	if err := sup.StopGraceful(context.Background(), p, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	pids, err := p.JobPIDs()
	if err != nil {
		t.Fatal(err)
	}
	if len(pids) != 0 {
		t.Fatalf("job not empty after stop: %v", pids)
	}
	if h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, descendant); err == nil {
		defer windows.CloseHandle(h)
		// The process object may outlive termination briefly: it must be
		// signalled (exited), never still running.
		ev, err := windows.WaitForSingleObject(h, 5000)
		if err != nil || ev != uint32(windows.WAIT_OBJECT_0) {
			t.Fatalf("descendant %d survived (wait=%v err=%v)", descendant, ev, err)
		}
	}
}

func TestConsoleRoundTrip(t *testing.T) {
	exe := helperExe(t)
	sup := NewSupervisor()
	p, err := sup.Start(context.Background(), SuperviseRequest{Exe: exe})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	br := bufio.NewReader(p.Stdout())
	childPID(t, readLine(t, br))
	if err := p.ConsoleWrite("hello"); err != nil {
		t.Fatal(err)
	}
	if got := readLine(t, br); got != "echo:hello" {
		t.Fatalf("console round trip = %q", got)
	}
	p.KillJob()
	p.WaitExit(5 * time.Second)
}

// TestStopGracefulRespectsContext: a cancelled context aborts the post-termination
// poll so a client timeout does not leave StopGraceful blocked (#2).
func TestStopGracefulRespectsContext(t *testing.T) {
	exe := helperExe(t)
	sup := NewSupervisor()
	p, err := sup.Start(context.Background(), SuperviseRequest{Exe: exe})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately: StopGraceful must not wait out the full timeout

	err = sup.StopGraceful(ctx, p, 100*time.Millisecond)
	if err == nil {
		t.Fatal("StopGraceful with cancelled context should return an error")
	}
	if err != context.Canceled {
		t.Fatalf("StopGraceful error = %v, want context.Canceled", err)
	}
}

func TestBreakawayCannotEscape(t *testing.T) {
	exe := helperExe(t)
	sup := NewSupervisor()
	p, err := sup.Start(context.Background(), SuperviseRequest{Exe: exe, Args: []string{"--try-breakaway"}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	br := bufio.NewReader(p.Stdout())
	childPID(t, readLine(t, br)) // startup descendant
	if got := readLine(t, br); got != "breakaway-denied" {
		t.Fatalf("breakaway attempt = %q, want denied by the job (no BREAKAWAY_OK)", got)
	}
	pids, err := p.JobPIDs()
	if err != nil {
		t.Fatal(err)
	}
	if len(pids) != 2 {
		t.Fatalf("expected exactly parent+descendant in the job, got %v", pids)
	}
	_ = fmt.Sprint() // keep fmt if unused in some build config
}
