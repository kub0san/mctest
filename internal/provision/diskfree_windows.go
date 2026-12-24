//go:build windows

package provision

import "golang.org/x/sys/windows"

// defaultDiskFree reports free bytes on the volume holding dir.
func defaultDiskFree(dir string) (uint64, error) {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}
	var free, total, avail uint64
	if err := windows.GetDiskFreeSpaceEx(p, &free, &total, &avail); err != nil {
		return 0, err
	}
	return avail, nil
}
