//go:build windows

// Package winlaunch proves the Windows launch sequence mctest's process
// supervisor will reuse: create SUSPENDED, assign to a Job Object, resume the
// retained primary thread, close the thread handle, keep process+job handles.
//
// Why not os/exec: exec.Cmd does not expose the primary thread handle returned
// by CreateProcess, so a CREATE_SUSPENDED child started through it cannot be
// resumed after job assignment (documented Go limitation). Assigning after
// cmd.Start() instead is racy: the child may already have spawned descendants.
package winlaunch

import (
	"io"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// LaunchOpts configures one contained launch.
type LaunchOpts struct {
	Exe  string
	Args []string
	Dir  string // optional working directory
}

// Proc is a launched, job-contained process with its stdio pipes.
type Proc struct {
	Process windows.Handle
	Job     windows.Handle
	PID     uint32
	Stdin   io.WriteCloser
	Stdout  io.ReadCloser
	Stderr  io.ReadCloser
}

// Launch creates the process suspended, assigns it to a kill-on-close Job
// Object, resumes its primary thread, and returns retained handles.
func Launch(o LaunchOpts) (*Proc, error) {
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	closeAll := func() {
		stdinR.Close()
		stdinW.Close()
		stdoutR.Close()
		stdoutW.Close()
		stderrR.Close()
		stderrW.Close()
	}

	// Only the child-side ends are inheritable; the explicit handle list below
	// then guarantees nothing else leaks into the child.
	handles := []windows.Handle{windows.Handle(stdinR.Fd()), windows.Handle(stdoutW.Fd()), windows.Handle(stderrW.Fd())}
	for _, h := range handles {
		if err := windows.SetHandleInformation(h, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
			closeAll()
			return nil, err
		}
	}

	al, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		closeAll()
		return nil, err
	}
	defer al.Delete()
	if err := al.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST,
		unsafe.Pointer(&handles[0]),
		uintptr(len(handles))*unsafe.Sizeof(handles[0])); err != nil {
		closeAll()
		return nil, err
	}

	si := windows.StartupInfoEx{
		StartupInfo: windows.StartupInfo{
			Cb:       uint32(unsafe.Sizeof(windows.StartupInfoEx{})),
			Flags:    windows.STARTF_USESTDHANDLES,
			StdInput: handles[0], StdOutput: handles[1], StdErr: handles[2],
		},
	}
	si.ProcThreadAttributeList = al.List()

	cmdline := windows.ComposeCommandLine(append([]string{o.Exe}, o.Args...))
	var dirPtr *uint16
	if o.Dir != "" {
		if dirPtr, err = windows.UTF16PtrFromString(o.Dir); err != nil {
			closeAll()
			return nil, err
		}
	}

	var pi windows.ProcessInformation
	flags := uint32(windows.CREATE_SUSPENDED | windows.CREATE_UNICODE_ENVIRONMENT | windows.EXTENDED_STARTUPINFO_PRESENT)
	if err := windows.CreateProcess(nil, windows.StringToUTF16Ptr(cmdline), nil, nil,
		true, flags, nil, dirPtr, &si.StartupInfo, &pi); err != nil {
		closeAll()
		return nil, err
	}

	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		windows.TerminateProcess(pi.Process, 1)
		windows.CloseHandle(pi.Process)
		windows.CloseHandle(pi.Thread)
		closeAll()
		return nil, err
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		return nil, err
	}
	if err := windows.AssignProcessToJobObject(job, pi.Process); err != nil {
		return nil, err
	}
	if _, err := windows.ResumeThread(pi.Thread); err != nil {
		return nil, err
	}
	windows.CloseHandle(pi.Thread) // process + job handles retained

	stdinR.Close()
	stdoutW.Close()
	stderrW.Close()

	return &Proc{
		Process: pi.Process,
		Job:     job,
		PID:     pi.ProcessId,
		Stdin:   stdinW,
		Stdout:  stdoutR,
		Stderr:  stderrR,
	}, nil
}

// JobPIDs lists the process ids currently assigned to the job.
func (p *Proc) JobPIDs() ([]uint32, error) {
	var buf [4096]byte
	if err := windows.QueryInformationJobObject(p.Job, windows.JobObjectBasicProcessIdList,
		uintptr(unsafe.Pointer(&buf[0])), uint32(len(buf)), nil); err != nil {
		return nil, err
	}
	le := func(off int) uint32 { return uint32(buf[off]) | uint32(buf[off+1])<<8 | uint32(buf[off+2])<<16 | uint32(buf[off+3])<<24 }
	inList := le(4)
	pids := make([]uint32, 0, inList)
	for i := uint32(0); i < inList; i++ {
		off := 8 + int(i)*8
		pids = append(pids, le(off))
	}
	return pids, nil
}

// KillTree terminates every process in the job.
func (p *Proc) KillTree() error { return windows.TerminateJobObject(p.Job, 1) }

// Wait blocks until the launched process exits.
func (p *Proc) Wait() error {
	_, err := windows.WaitForSingleObject(p.Process, windows.INFINITE)
	return err
}

// Close releases all retained handles and pipes.
func (p *Proc) Close() {
	windows.CloseHandle(p.Process)
	windows.CloseHandle(p.Job)
	p.Stdin.Close()
	p.Stdout.Close()
	p.Stderr.Close()
}
