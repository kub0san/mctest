//go:build windows

package winlaunch_test

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"mctest/docs/probes/winlaunch"
)

func buildHelper(t *testing.T) string {
	t.Helper()
	exe := filepath.Join(t.TempDir(), "helper.exe")
	cmd := exec.Command("go", "build", "-o", exe, "./helper")
	out, err := cmd.CombinedOutput()
	if err != nil {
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
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for child output")
		return ""
	}
}

func launchHelper(t *testing.T, exe string, args ...string) *winlaunch.Proc {
	t.Helper()
	p, err := winlaunch.Launch(winlaunch.LaunchOpts{Exe: exe, Args: args})
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	t.Cleanup(p.Close)
	return p
}

func childPID(t *testing.T, line string) uint32 {
	t.Helper()
	v, ok := strings.CutPrefix(line, "child=")
	if !ok {
		t.Fatalf("expected child=<pid>, got %q", line)
	}
	pid, err := strconv.ParseUint(v, 10, 32)
	if err != nil {
		t.Fatalf("bad child pid %q: %v", v, err)
	}
	return uint32(pid)
}

func contains(pids []uint32, want uint32) bool {
	for _, p := range pids {
		if p == want {
			return true
		}
	}
	return false
}

func processExists(pid uint32) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return false
	}
	windows.CloseHandle(h)
	return true
}

func TestImmediateDescendantInJobBeforeResume(t *testing.T) {
	// IMPL-01: the descendant spawned immediately at startup is already in the
	// Job Object because assignment happened while the parent was suspended.
	exe := buildHelper(t)
	marker := filepath.Join(t.TempDir(), "marker.txt")
	p := launchHelper(t, exe, "--marker="+marker)

	descendant := childPID(t, readLine(t, bufio.NewReader(p.Stdout)))

	// The helper prints the child pid before writing the marker; wait for it.
	markerDeadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(markerDeadline) {
			t.Fatalf("helper user code did not run (no marker)")
		}
		time.Sleep(20 * time.Millisecond)
	}
	pids, err := p.JobPIDs()
	if err != nil {
		t.Fatalf("job pid list: %v", err)
	}
	if !contains(pids, p.PID) {
		t.Errorf("parent %d not in job %v", p.PID, pids)
	}
	if !contains(pids, descendant) {
		t.Errorf("descendant %d not in job %v (a post-start assignment would miss it)", descendant, pids)
	}
}

func TestStdioInheritanceAndHandleList(t *testing.T) {
	// Stdio round-trips, and an inheritable handle NOT in the attribute list is
	// not inherited.
	exe := buildHelper(t)
	event, err := windows.CreateEvent(nil, 0, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(event)
	if err := windows.SetHandleInformation(event, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
		t.Fatal(err)
	}

	p := launchHelper(t, exe, fmt.Sprintf("--probe-handle=%d", uint64(event)))
	out := bufio.NewReader(p.Stdout)
	readLine(t, out) // child=<pid>

	if got := readLine(t, out); got != "handle-not-inherited" {
		t.Fatalf("unrelated inheritable handle leaked into the child: %q", got)
	}

	if _, err := io.WriteString(p.Stdin, "ping\n"); err != nil {
		t.Fatal(err)
	}
	if got := readLine(t, out); got != "echo:ping" {
		t.Fatalf("stdout round trip: %q", got)
	}
	if got := readLine(t, bufio.NewReader(p.Stderr)); got != "err:ping" {
		t.Fatalf("stderr round trip: %q", got)
	}
}

func TestTreeKill(t *testing.T) {
	exe := buildHelper(t)
	p := launchHelper(t, exe)

	descendant := childPID(t, readLine(t, bufio.NewReader(p.Stdout)))

	if err := p.KillTree(); err != nil {
		t.Fatalf("terminate job: %v", err)
	}
	if err := p.Wait(); err != nil {
		t.Fatalf("wait: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for processExists(descendant) {
		if time.Now().After(deadline) {
			t.Fatalf("descendant %d survived TerminateJobObject", descendant)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
