//go:build windows

package winproc_test

import (
	"bufio"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"mctest/internal/instance/winproc"
)

func buildHelper(t *testing.T) string {
	t.Helper()
	exe := filepath.Join(t.TempDir(), "helper.exe")
	cmd := exec.Command("go", "build", "-o", exe, "mctest/docs/probes/winlaunch/helper")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build helper: %v\n%s", err, out)
	}
	return exe
}

func TestLaunchContainsAndKillsTree(t *testing.T) {
	exe := buildHelper(t)
	p, err := winproc.Launch(winproc.LaunchOpts{Exe: exe})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	br := bufio.NewReader(p.Stdout())
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(line, "child=") {
		t.Fatalf("first line = %q", line)
	}
	if err := p.ConsoleWrite("hi"); err != nil {
		t.Fatal(err)
	}
	echo, err := br.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(echo) != "echo:hi" {
		t.Fatalf("echo = %q", echo)
	}

	if err := p.KillJob(); err != nil {
		t.Fatal(err)
	}
	if err := p.WaitExit(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		pids, err := p.JobPIDs()
		if err != nil {
			t.Fatal(err)
		}
		if len(pids) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job not empty: %v", pids)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestCloseIsIdempotent: a second Close must be a no-op. Handles are allocated
// lowest-first, so the jobs created after the first Close fill the released
// slots; a double close would close one of them.
func TestCloseIsIdempotent(t *testing.T) {
	exe := buildHelper(t)
	p, err := winproc.Launch(winproc.LaunchOpts{Exe: exe})
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(p.Stdout())
	if _, err := br.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	if err := p.KillJob(); err != nil {
		t.Fatal(err)
	}
	if err := p.WaitExit(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	p.Close()

	jobs := make([]windows.Handle, 0, 64)
	defer func() {
		for _, h := range jobs {
			windows.CloseHandle(h)
		}
	}()
	for i := 0; i < 64; i++ {
		h, err := windows.CreateJobObject(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, h)
	}

	p.Close()

	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	for i, h := range jobs {
		if err := windows.QueryInformationJobObject(h, windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil); err != nil {
			t.Fatalf("second Close closed recycled handle %d: %v", i, err)
		}
	}
}

// TestCloseConcurrentWithWaitExit: repeated concurrent Close while WaitExit is
// blocked must not panic, and the wait must return.
func TestCloseConcurrentWithWaitExit(t *testing.T) {
	exe := buildHelper(t)
	p, err := winproc.Launch(winproc.LaunchOpts{Exe: exe})
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(p.Stdout())
	if _, err := br.ReadString('\n'); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- p.WaitExit(-1) }()
	time.Sleep(100 * time.Millisecond) // let the wait enter WaitForSingleObject

	if err := p.KillJob(); err != nil {
		t.Fatal(err)
	}
	// Wait for the process to be gone so the wait is already signalled.
	deadline := time.Now().Add(5 * time.Second)
	for {
		pids, err := p.JobPIDs()
		if err != nil {
			t.Fatal(err)
		}
		if len(pids) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job not empty: %v", pids)
		}
		time.Sleep(10 * time.Millisecond)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.Close()
		}()
	}
	wg.Wait()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("WaitExit after a signalled process: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("WaitExit did not return after concurrent Close")
	}
}
