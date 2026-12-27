//go:build windows

package ws

import (
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// FileID returns a stable identity for an open log file on Windows (volume
// serial + file index). A rotated latest.log gets a different identity even
// when its size happens to exceed the old cursor (#112).
func FileID(f *os.File) string {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info); err != nil {
		return ""
	}
	return fmt.Sprintf("%x-%x-%x", info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow)
}
