//go:build windows

package winproc

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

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

// jobPIDs lists the processes currently assigned to the job.
func jobPIDs(job windows.Handle) ([]uint32, error) {
	var buf [4096]byte
	if err := windows.QueryInformationJobObject(job, windows.JobObjectBasicProcessIdList,
		uintptr(unsafe.Pointer(&buf[0])), uint32(len(buf)), nil); err != nil {
		return nil, err
	}
	le := func(off int) uint32 {
		return uint32(buf[off]) | uint32(buf[off+1])<<8 | uint32(buf[off+2])<<16 | uint32(buf[off+3])<<24
	}
	inList := le(4)
	pids := make([]uint32, 0, inList)
	for i := uint32(0); i < inList; i++ {
		pids = append(pids, le(8+int(i)*8))
	}
	return pids, nil
}
