//go:build windows

package instance

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestOrphanCheckRequiresFullEvidence(t *testing.T) {
	exe := helperExe(t)
	sup := NewSupervisor()
	p, err := sup.Start(context.Background(), SuperviseRequest{Exe: exe})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	defer p.KillJob()

	created := processCreationTime(t, p.PID())
	rec := ProcRecord{
		PID:        p.PID(),
		ExePath:    exe,
		CreateTime: created,
		Cmdline:    filepath.Base(exe),
	}

	if v, err := CheckOrphan(rec); err != nil || v != OrphanYes {
		t.Fatalf("full evidence: %v %v, want ORPHANED", v, err)
	}

	wrongTime := rec
	wrongTime.CreateTime = created.Add(time.Hour)
	if v, _ := CheckOrphan(wrongTime); v != OrphanNo {
		t.Fatalf("creation-time mismatch: %v, want NOT_ORPHANED (PID reuse)", v)
	}

	wrongExe := rec
	wrongExe.ExePath = `C:\definitely\not\helper.exe`
	if v, _ := CheckOrphan(wrongExe); v != OrphanNo {
		t.Fatalf("exe mismatch: %v, want NOT_ORPHANED", v)
	}

	wrongCmd := rec
	wrongCmd.Cmdline = "--jar some-other-instance.jar"
	if v, _ := CheckOrphan(wrongCmd); v != OrphanNo {
		t.Fatalf("cmdline mismatch: %v, want NOT_ORPHANED", v)
	}

	gone := ProcRecord{PID: 999999}
	if v, _ := CheckOrphan(gone); v != OrphanNo {
		t.Fatalf("dead pid: %v, want NOT_ORPHANED", v)
	}
}

func processCreationTime(t *testing.T, pid uint32) time.Time {
	t.Helper()
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		t.Fatal(err)
	}
	return time.Unix(0, creation.Nanoseconds())
}
