//go:build !windows

package ws

import "os"

// openLog opens a log file for tailing.
func openLog(path string) (*os.File, error) { return os.Open(path) }
