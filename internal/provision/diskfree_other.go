//go:build !windows

package provision

import "syscall"

// defaultDiskFree reports free bytes on the volume holding dir.
func defaultDiskFree(dir string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}
