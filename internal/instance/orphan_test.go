//go:build windows

package instance

import (
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"mctest/internal/instance/winproc"
)

// liveRecord opens pid and reads the live spawn evidence (exe, creation time,
// command line) so a CheckOrphan record can be built from the real process.
func liveRecord(t *testing.T, pid uint32) OrphanRecord {
	t.Helper()
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		t.Fatalf("open process %d: %v", pid, err)
	}
	defer windows.CloseHandle(h)

	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		t.Fatalf("get process times: %v", err)
	}
	exe, err := processImageName(h)
	if err != nil {
		t.Fatalf("process image name: %v", err)
	}
	cmdline, err := processCommandLine(h)
	if err != nil {
		t.Fatalf("process command line: %v", err)
	}
	return OrphanRecord{
		PID:     pid,
		Exe:     exe,
		Created: FiletimeToTime(creation),
		Cmdline: cmdline,
	}
}

func launchTimeout(t *testing.T) *winproc.Proc {
	t.Helper()
	p, err := winproc.Launch(winproc.LaunchOpts{Exe: "timeout", Args: []string{"/t", "30"}})
	if err != nil {
		t.Skipf("cannot launch test process: %v", err)
	}
	return p
}

func TestOrphanCheckRunningProcess(t *testing.T) {
	p := launchTimeout(t)
	defer p.Close()

	verdict, err := CheckOrphan(liveRecord(t, p.PID()))
	if err != nil {
		t.Fatalf("CheckOrphan: %v", err)
	}
	if verdict != OrphanYes {
		t.Fatalf("verdict = %s, want OrphanYes", verdict)
	}
}

// TestOrphanCheckLongCommandLine proves the command-line read is not capped at
// a small fixed buffer: a real server command line is hundreds of bytes, and a
// truncated read would make the orphan check silently "unknown" forever.
func TestOrphanCheckLongCommandLine(t *testing.T) {
	padding := strings.Repeat("x", 512)
	p, err := winproc.Launch(winproc.LaunchOpts{
		Exe:  "cmd",
		Args: []string{"/c", "rem " + padding + " & ping -n 31 127.0.0.1 >nul"},
	})
	if err != nil {
		t.Skipf("cannot launch test process: %v", err)
	}
	defer p.Close()

	rec := liveRecord(t, p.PID())
	if !strings.Contains(rec.Cmdline, padding) {
		t.Fatalf("command line truncated to %d bytes: padding missing", len(rec.Cmdline))
	}
	verdict, err := CheckOrphan(rec)
	if err != nil {
		t.Fatalf("CheckOrphan: %v", err)
	}
	if verdict != OrphanYes {
		t.Fatalf("verdict = %s, want OrphanYes", verdict)
	}
}

func TestOrphanCheckWrongCreationTime(t *testing.T) {
	p := launchTimeout(t)
	defer p.Close()

	rec := liveRecord(t, p.PID())
	rec.Created = p.Created().Add(time.Second) // wrong: simulates PID reuse
	verdict, err := CheckOrphan(rec)
	if err != nil {
		t.Fatalf("CheckOrphan: %v", err)
	}
	if verdict != OrphanNo {
		t.Fatalf("verdict = %s, want OrphanNo", verdict)
	}
}

func TestOrphanCheckWrongExe(t *testing.T) {
	p := launchTimeout(t)
	defer p.Close()

	rec := liveRecord(t, p.PID())
	rec.Exe = `C:\nonexistent\wrong.exe`
	verdict, err := CheckOrphan(rec)
	if err != nil {
		t.Fatalf("CheckOrphan: %v", err)
	}
	if verdict != OrphanNo {
		t.Fatalf("verdict = %s, want OrphanNo", verdict)
	}
}

func TestOrphanCheckWrongCmdline(t *testing.T) {
	p := launchTimeout(t)
	defer p.Close()

	rec := liveRecord(t, p.PID())
	rec.Cmdline = "nonexistent-jar.jar"
	verdict, err := CheckOrphan(rec)
	if err != nil {
		t.Fatalf("CheckOrphan: %v", err)
	}
	if verdict != OrphanNo {
		t.Fatalf("verdict = %s, want OrphanNo", verdict)
	}
}

func TestOrphanCheckUnknownPID(t *testing.T) {
	verdict, err := CheckOrphan(OrphanRecord{PID: 999999})
	if err != nil {
		t.Fatalf("CheckOrphan: %v", err)
	}
	if verdict != OrphanNo {
		t.Fatalf("verdict = %s, want OrphanNo", verdict)
	}
}

func TestFiletimeToTimeRoundTrip(t *testing.T) {
	h := windows.CurrentProcess()
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		t.Fatalf("get process times: %v", err)
	}
	// FiletimeEqual must agree with FiletimeToTime round-tripping.
	if !FiletimeEqual(creation, FiletimeToTime(creation)) {
		t.Fatalf("FiletimeEqual(creation, FiletimeToTime(creation)) = false, want true")
	}
	// Filetime zero is the 1601 epoch.
	got := FiletimeToTime(windows.Filetime{})
	want := time.Date(1601, 1, 1, 0, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Fatalf("FiletimeToTime(0) = %v, want %v", got, want)
	}
}

func TestOrphanRecordZeroValue(t *testing.T) {
	verdict, err := CheckOrphan(OrphanRecord{})
	if err != nil {
		t.Fatalf("CheckOrphan: %v", err)
	}
	if verdict != OrphanNo {
		t.Fatalf("verdict = %s, want OrphanNo", verdict)
	}
}
