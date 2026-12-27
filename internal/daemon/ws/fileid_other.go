//go:build !windows

package ws

import (
	"fmt"
	"os"
	"syscall"
)

// FileID returns a stable identity for an open log file on POSIX systems.
func FileID(f *os.File) string {
	st, err := f.Stat()
	if err != nil {
		return ""
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok {
		return fmt.Sprintf("%x-%x", sys.Dev, sys.Ino)
	}
	return ""
}
