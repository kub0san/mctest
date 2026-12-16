//go:build windows

package fsutil

import (
	"strings"

	"golang.org/x/sys/windows"
)

// resolveExisting returns the canonical final path of an existing entry using
// GetFinalPathNameByHandle - this resolves junctions/symlinks reliably, unlike
// filepath.EvalSymlinks which can fail on paths through junctions.
func resolveExisting(path string) (string, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	h, err := windows.CreateFile(p, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
	if err != nil {
		return "", err
	}
	final := windows.UTF16ToString(buf[:n])
	if strings.HasPrefix(final, `\\?\UNC\`) {
		final = `\\` + final[len(`\\?\UNC\`):]
	} else {
		final = strings.TrimPrefix(final, `\\?\`)
	}
	return final, nil
}
