//go:build windows

// Package winproc launches and contains child processes on Windows: the
// proven sequence is CreateProcess SUSPENDED -> assign to a kill-on-close Job
// Object -> resume the retained primary thread -> close the thread handle.
package winproc

import (
	"io"
	"sync"
	"time"

	"golang.org/x/sys/windows"
)

// LaunchOpts configures one contained launch.
type LaunchOpts struct {
	Exe  string
	Args []string
	Dir  string
}

// Proc is a launched, job-contained process with stdio pipes.
type Proc struct {
	process   windows.Handle
	job       windows.Handle
	pid       uint32
	stdin     io.WriteCloser
	stdout    io.ReadCloser
	stderr    io.ReadCloser
	jobOnce   sync.Once
	closeOnce sync.Once
}

// PID is the launched process id (diagnostics and ownership records).
func (p *Proc) PID() uint32 { return p.pid }

// Stdout/Stderr expose the captured streams.
func (p *Proc) Stdout() io.ReadCloser { return p.stdout }
func (p *Proc) Stderr() io.ReadCloser { return p.stderr }

// ConsoleWrite sends one line to the server console (stdin).
func (p *Proc) ConsoleWrite(line string) error {
	_, err := io.WriteString(p.stdin, line+"\r\n")
	return err
}

// WaitExit blocks for the process to exit, up to timeout.
func (p *Proc) WaitExit(timeout time.Duration) error {
	ms := uint32(timeout / time.Millisecond)
	if timeout < 0 {
		ms = windows.INFINITE
	}
	ev, err := windows.WaitForSingleObject(p.process, ms)
	if err != nil {
		return err
	}
	if ev == uint32(windows.WAIT_TIMEOUT) {
		return windows.ERROR_TIMEOUT
	}
	return nil
}

// KillJob terminates every process in the job.
func (p *Proc) KillJob() error { return windows.TerminateJobObject(p.job, 1) }

// ExitCode reports the process exit code once it has exited. The boolean is
// false while the process is still running (or when the code is unreadable).
func (p *Proc) ExitCode() (int, bool) {
	var code uint32
	if err := windows.GetExitCodeProcess(p.process, &code); err != nil {
		return 0, false
	}
	if code == 259 { // STILL_ACTIVE
		return 0, false
	}
	return int(code), true
}

// JobPIDs lists the processes currently contained by the job.
func (p *Proc) JobPIDs() ([]uint32, error) { return jobPIDs(p.job) }

// CloseJob releases only the job handle. Because the job is created with
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE, this terminates the whole tree even when
// TerminateJobObject failed; the process handle stays with the wait goroutine.
// It is idempotent.
func (p *Proc) CloseJob() {
	p.jobOnce.Do(func() { windows.CloseHandle(p.job) })
}

// Close releases handles and pipes. It is idempotent: a second call is a
// no-op, so a handle value recycled by another open can never be closed twice.
func (p *Proc) Close() {
	p.closeOnce.Do(func() {
		p.CloseJob()
		windows.CloseHandle(p.process)
		p.stdin.Close()
		p.stdout.Close()
		p.stderr.Close()
	})
}
