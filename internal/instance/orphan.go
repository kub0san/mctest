//go:build windows

// Package-level orphan check: given spawn evidence (PID, exe path, creation
// time, command line), decide whether a running process is still "our" server
// instance. The PID alone is never trusted (PID-reuse-safe).
package instance

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

// OrphanVerdict is the result of checking whether a recorded process is still
// the same server instance (not a PID reuse or an unrelated process).
type OrphanVerdict int

const (
	// OrphanNo means the process is gone or differs from the recorded one.
	OrphanNo OrphanVerdict = iota
	// OrphanYes means all evidence matches: this is our orphaned process.
	OrphanYes
	// OrphanUnknown means the evidence could not be read (e.g. access denied).
	OrphanUnknown
)

func (v OrphanVerdict) String() string {
	switch v {
	case OrphanNo:
		return "not_orphaned"
	case OrphanYes:
		return "orphaned"
	case OrphanUnknown:
		return "unknown"
	}
	return fmt.Sprintf("verdict(%d)", int(v))
}

// OrphanRecord is the spawn evidence used to decide whether a running process
// is still "our" server instance. The PID alone is never trusted: exe path,
// creation time and command line must also match.
type OrphanRecord struct {
	// PID is the recorded process id.
	PID uint32
	// Exe is the recorded executable path.
	Exe string
	// Created is the recorded process creation time.
	Created time.Time
	// Cmdline is the substring the live command line must contain (the
	// instance's server jar). Empty skips the command-line check.
	Cmdline string
}

// CheckOrphan reports whether the process named by rec.PID is still the same
// server process recorded in rec. It is PID-reuse-safe: the pid, exe path,
// creation time and command line must all match for OrphanYes.
// ERROR_ACCESS_DENIED returns OrphanUnknown, never OrphanYes: a server run
// elevated or protected cannot be confirmed, so it is not treated as gone.
// CheckOrphan never kills or adopts: an admin decides.
func CheckOrphan(rec OrphanRecord) (OrphanVerdict, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, rec.PID)
	if err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return OrphanUnknown, nil
		}
		// ERROR_INVALID_PARAMETER / ERROR_NOT_FOUND: no such process.
		return OrphanNo, nil
	}
	defer windows.CloseHandle(h)

	// Creation time: the PID-reuse guard. A reused pid has a different
	// creation time, so it cannot be "our" process.
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return OrphanUnknown, err
	}
	if !FiletimeEqual(creation, rec.Created) {
		return OrphanNo, nil
	}

	// Exe path (case-insensitive on Windows).
	exe, err := processImageName(h)
	if err != nil {
		return OrphanUnknown, err
	}
	if !strings.EqualFold(exe, rec.Exe) {
		return OrphanNo, nil
	}

	// Command line via NtQueryInformationProcess. The kernel returns a counted
	// UNICODE_STRING (Length bytes, not NUL-terminated): copy exactly Length
	// bytes and never call UTF16PtrToString on it.
	if rec.Cmdline != "" {
		cmdline, err := processCommandLine(h)
		if err != nil {
			return OrphanUnknown, err
		}
		if !strings.Contains(cmdline, rec.Cmdline) {
			return OrphanNo, nil
		}
	}

	return OrphanYes, nil
}

// FiletimeEqual reports whether a Windows FILETIME equals a time.Time.
func FiletimeEqual(ft windows.Filetime, t time.Time) bool {
	return FiletimeToTime(ft).Equal(t)
}

const filetimeEpochSeconds = 11644473600 // seconds from 1601-01-01 to 1970-01-01
const hundredsNanosPerSecond = 10000000  // 100-ns intervals in one second

// FiletimeToTime converts a Windows FILETIME (100-ns intervals since 1601)
// to a time.Time. The epoch subtraction happens in seconds before scaling to
// nanoseconds, so present dates do not overflow int64.
func FiletimeToTime(ft windows.Filetime) time.Time {
	intervals := int64(ft.HighDateTime)<<32 | int64(ft.LowDateTime) // 100-ns since 1601
	sec := intervals / hundredsNanosPerSecond                        // seconds since 1601
	nsec := (intervals % hundredsNanosPerSecond) * 100               // ns within the second
	sec -= filetimeEpochSeconds                                      // seconds since 1970
	return time.Unix(sec, nsec).UTC()
}

// processImageName returns the full path of the process's executable.
func processImageName(h windows.Handle) (string, error) {
	size := uint32(32 << 10) // 32 KiB of UTF-16 code units; grows if needed
	buf := make([]uint16, size)
	for {
		err := windows.QueryFullProcessImageName(h, 0, &buf[0], &size)
		if err == nil {
			return windows.UTF16ToString(buf[:size]), nil
		}
		if err != windows.ERROR_INSUFFICIENT_BUFFER {
			return "", err
		}
		if size == 0 {
			return "", errors.New("query full process image name: zero size")
		}
		buf = make([]uint16, size)
	}
}

// unicodeStringHeader is the kernel-written UNICODE_STRING prefix of
// ProcessCommandLineInformation: the two lengths, then the Buffer pointer at
// the pointer-aligned offset (8 on 64-bit, 4 on 32-bit).
type unicodeStringHeader struct {
	Length        uint16
	MaximumLength uint16
	Buffer        *uint16
}

// processCommandLine reads the process command line via
// NtQueryInformationProcess(ProcessCommandLineInformation). The kernel writes
// a UNICODE_STRING header followed by the UTF-16 string data into the supplied
// buffer. A real JVM command line is hundreds of bytes, so the buffer starts
// large and grows with the size the kernel reports on STATUS_INFO_LENGTH_MISMATCH
// instead of assuming a fixed small size.
func processCommandLine(h windows.Handle) (string, error) {
	bufSize := uint32(32 << 10)
	const maxBufSize = 1 << 20 // a command line larger than this is not a server
	for {
		buf := make([]byte, bufSize)
		var retLen uint32
		err := windows.NtQueryInformationProcess(
			h, windows.ProcessCommandLineInformation,
			unsafe.Pointer(&buf[0]), bufSize, &retLen)
		if err != nil {
			// On STATUS_INFO_LENGTH_MISMATCH retLen is the required size;
			// double when the kernel did not report one.
			next := retLen
			if next <= bufSize {
				next = bufSize * 2
			}
			if next > maxBufSize {
				return "", fmt.Errorf("ntquery information process: %v", err)
			}
			bufSize = next
			continue
		}
		return parseCommandLine(buf, retLen), nil
	}
}

// parseCommandLine copies the length-counted UTF-16 string out of the
// UNICODE_STRING the kernel wrote at the start of buf. It is not
// NUL-terminated, so it never calls UTF16PtrToString.
func parseCommandLine(buf []byte, retLen uint32) string {
	headerSize := uint32(unsafe.Sizeof(unicodeStringHeader{}))
	if retLen < headerSize || uint32(len(buf)) < retLen {
		return ""
	}
	us := (*unicodeStringHeader)(unsafe.Pointer(&buf[0]))
	if us.Length == 0 {
		return ""
	}
	// The Buffer pointer points into buf itself: compute the offset and slice
	// the byte buffer directly (avoiding a uintptr -> unsafe.Pointer
	// conversion that vet rejects).
	base := uintptr(unsafe.Pointer(&buf[0]))
	offset := uintptr(unsafe.Pointer(us.Buffer)) - base
	if offset < uintptr(headerSize) || offset+uintptr(us.Length) > uintptr(retLen) {
		return ""
	}
	units := make([]uint16, us.Length/2)
	for i := range units {
		ui := uintptr(i)
		units[i] = uint16(buf[offset+2*ui]) | uint16(buf[offset+2*ui+1])<<8
	}
	return string(utf16.Decode(units))
}
