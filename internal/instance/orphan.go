//go:build windows

package instance

import (
	"fmt"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ProcRecord is what the daemon persisted about a server process.
type ProcRecord struct {
	PID        uint32
	ExePath    string
	CreateTime time.Time
	Cmdline    string // expected command-line substring (e.g. the instance jar)
}

// OrphanVerdict is the result of the PID-reuse-safe orphan check.
type OrphanVerdict string

const (
	OrphanNo      OrphanVerdict = "NOT_ORPHANED"
	OrphanYes     OrphanVerdict = "ORPHANED"
	OrphanUnknown OrphanVerdict = "UNKNOWN"
)

var (
	ntdll                     = windows.NewLazySystemDLL("ntdll.dll")
	procNtQueryInformation    = ntdll.NewProc("NtQueryInformationProcess")
)

// CheckOrphan decides whether a recorded process still exists with the SAME
// identity (PID + exe path + creation time + command line). A PID that was
// reused by an unrelated process is NOT an orphan. It never kills or adopts;
// the caller (admin) decides what happens to an ORPHANED process.
func CheckOrphan(rec ProcRecord) (OrphanVerdict, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, rec.PID)
	if err != nil {
		return OrphanNo, nil // process is gone
	}
	defer windows.CloseHandle(h)

	var buf [windows.MAX_PATH]uint16
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &size); err != nil {
		return OrphanUnknown, err
	}
	if !strings.EqualFold(windows.UTF16ToString(buf[:size]), rec.ExePath) {
		return OrphanNo, nil // PID reused by another exe
	}

	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return OrphanUnknown, err
	}
	created := time.Unix(0, creation.Nanoseconds())
	if rec.CreateTime.IsZero() || absDuration(created.Sub(rec.CreateTime)) > 2*time.Second {
		return OrphanNo, nil // PID reused by a newer process
	}

	cmdline, err := processCommandLine(h)
	if err != nil {
		return OrphanUnknown, err
	}
	if rec.Cmdline != "" && !strings.Contains(cmdline, rec.Cmdline) {
		return OrphanNo, nil
	}
	return OrphanYes, nil
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

type unicodeString struct {
	Length        uint16
	MaximumLength uint16
	Buffer        *uint16
}

// processCommandLine reads the live command line via
// NtQueryInformationProcess(ProcessCommandLineInformation).
func processCommandLine(h windows.Handle) (string, error) {
	buf := make([]byte, 8192)
	us := (*unicodeString)(unsafe.Pointer(&buf[0]))
	var written uint32
	r, _, _ := procNtQueryInformation.Call(uintptr(h), 60,
		uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(unsafe.Pointer(&written)))
	if r != 0 {
		return "", fmt.Errorf("NtQueryInformationProcess: status 0x%x", r)
	}
	if us.Buffer == nil || us.Length == 0 {
		return "", nil
	}
	return windows.UTF16PtrToString(us.Buffer), nil
}
