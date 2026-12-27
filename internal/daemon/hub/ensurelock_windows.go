//go:build windows

package hub

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// errSingletonBusy reports that another process currently holds the hub
// singleton lock.
var errSingletonBusy = errSingletonBusyError{}

type errSingletonBusyError struct{}

func (errSingletonBusyError) Error() string { return "hub singleton lock busy" }

// lockHubFile tries to take an exclusive OS byte-range lock on path, creating
// the file if needed. The lock is held until the returned release function
// runs or the process exits, so a crashed daemon never leaks it. A busy lock
// yields errSingletonBusy: the caller then observes and adopts the hub the
// other process is starting instead of spawning a second one.
func lockHubFile(path string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	h := windows.Handle(f.Fd())
	ol := new(windows.Overlapped)
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol); err != nil {
		f.Close()
		if err == windows.ERROR_LOCK_VIOLATION {
			return nil, errSingletonBusy
		}
		return nil, err
	}
	return func() {
		_ = windows.UnlockFileEx(h, 0, 1, 0, ol)
		f.Close()
	}, nil
}
