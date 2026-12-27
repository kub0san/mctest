//go:build !windows

package hub

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// errSingletonBusy reports that another process currently holds the hub
// singleton lock.
var errSingletonBusy = errSingletonBusyError{}

type errSingletonBusyError struct{}

func (errSingletonBusyError) Error() string { return "hub singleton lock busy" }

// lockHubFile tries to take an exclusive advisory lock on path, creating the
// file if needed. The lock is released when the returned function runs or
// when the process exits. A busy lock yields errSingletonBusy: the caller
// then observes and adopts the hub the other process is starting instead of
// spawning a second one.
func lockHubFile(path string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, errSingletonBusy
		}
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}
