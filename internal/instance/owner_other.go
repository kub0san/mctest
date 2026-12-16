//go:build !windows

package instance

// Owner identification is Windows-only; elsewhere the error falls back to an
// honest "unidentified process".
func portOwnerPID(port int) (uint32, bool) { return 0, false }

func processName(pid uint32) (string, bool) { return "", false }
