//go:build windows

package hub

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

// isConnRefused: Winsock reports WSAECONNREFUSED (10061), not the POSIX value.
func isConnRefused(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, windows.WSAECONNREFUSED)
}
