//go:build windows

package winproc

import (
	"os"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Launch creates the process suspended, assigns it to a kill-on-close Job
// Object (no breakaway), resumes the primary thread and returns retained
// handles. Any failure terminates the child and fails closed.
func Launch(o LaunchOpts) (*Proc, error) {
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		stdinR.Close()
		stdinW.Close()
		return nil, err
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		stdinR.Close()
		stdinW.Close()
		stdoutR.Close()
		stdoutW.Close()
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
		unsafe.Pointer(&handles[0]), uintptr(len(handles))*unsafe.Sizeof(handles[0])); err != nil {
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
	failClosed := func(err error) (*Proc, error) {
		windows.TerminateProcess(pi.Process, 1)
		windows.CloseHandle(pi.Process)
		windows.CloseHandle(pi.Thread)
		closeAll()
		return nil, err
	}

	job, err := createJob()
	if err != nil {
		return failClosed(err)
	}
	if err := windows.AssignProcessToJobObject(job, pi.Process); err != nil {
		windows.CloseHandle(job)
		return failClosed(err)
	}
	if _, err := windows.ResumeThread(pi.Thread); err != nil {
		windows.TerminateJobObject(job, 1)
		windows.CloseHandle(job)
		return failClosed(err)
	}
	windows.CloseHandle(pi.Thread) // process + job handles retained

	stdinR.Close()
	stdoutW.Close()
	stderrW.Close()

	// Record the spawn evidence so a later orphan check can decide
	// PID-reuse-safely whether a running process is still "our" server.
	var creation, exit, kernel, user windows.Filetime
	created := time.Time{}
	if err := windows.GetProcessTimes(pi.Process, &creation, &exit, &kernel, &user); err == nil {
		created = FiletimeToTime(creation)
	}

	return &Proc{
		process: pi.Process,
		job:     job,
		pid:     pi.ProcessId,
		exe:     o.Exe,
		cmdline: cmdline,
		created: created,
		stdin:   stdinW,
		stdout:  stdoutR,
		stderr:  stderrR,
	}, nil
}
