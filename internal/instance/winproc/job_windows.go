//go:build windows

package winproc

import (
	"encoding/binary"
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

// jobObjectBasicProcessIDList mirrors JOBOBJECT_BASIC_PROCESS_ID_LIST. The
// ULONG_PTR array's alignment (and offset) is 4 bytes on 32-bit Windows and
// 8 bytes on 64-bit Windows; deriving it with Offsetof avoids a hardcoded
// amd64 layout (#104).
type jobObjectBasicProcessIDList struct {
	NumberOfProcessIdsInList uint32
	ProcessIdList            [1]uintptr
}

// createJob makes a Job Object that kills its members when the last handle
// closes, and refuses breakaway children.
func createJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	// KILL_ON_JOB_CLOSE only: BREAKAWAY_OK is deliberately NOT set, so a child
	// asking CREATE_BREAKAWAY_FROM_JOB is denied by the kernel.
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

// jobPIDs lists the processes currently assigned to the job, growing the
// buffer until the whole PID list fits (#104).
func jobPIDs(job windows.Handle) ([]uint32, error) {
	off := int(unsafe.Offsetof(jobObjectBasicProcessIDList{}.ProcessIdList))
	step := int(unsafe.Sizeof(uintptr(0)))
	count := uint32(64)
	for attempt := 0; attempt < 8; attempt++ {
		size := uint32(off) + count*uint32(step)
		buf := make([]byte, size)
		err := windows.QueryInformationJobObject(job, windows.JobObjectBasicProcessIdList,
			uintptr(unsafe.Pointer(&buf[0])), size, nil)
		if errors.Is(err, windows.ERROR_MORE_DATA) {
			needed := binary.LittleEndian.Uint32(buf[:4])
			if needed > count {
				count = needed + 16
				continue
			}
			return nil, err
		}
		if err != nil {
			return nil, err
		}
		n := binary.LittleEndian.Uint32(buf[:4])
		if uint64(off)+uint64(n)*uint64(step) > uint64(len(buf)) {
			return nil, fmt.Errorf("job PID list truncated: %d entries in %d bytes", n, len(buf))
		}
		pids := make([]uint32, 0, n)
		for i := uint32(0); i < n; i++ {
			pids = append(pids, uint32(readUintptr(buf, off+int(i)*step)))
		}
		return pids, nil
	}
	return nil, windows.ERROR_MORE_DATA
}

func readUintptr(buf []byte, off int) uintptr {
	if step := unsafe.Sizeof(uintptr(0)); step == 8 {
		return uintptr(binary.LittleEndian.Uint64(buf[off : off+8]))
	}
	return uintptr(binary.LittleEndian.Uint32(buf[off : off+4]))
}
