package hub

import (
	"os/exec"
)

// execProcess adapts a started command to Process. It owns the single Wait,
// so the exit code is read exactly once.
type execProcess struct {
	pid  uint32
	done chan struct{}
	code int
}

// startCommand starts cmd and reaps it in the background.
func startCommand(cmd *exec.Cmd) (Process, error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &execProcess{pid: uint32(cmd.Process.Pid), done: make(chan struct{})}
	go func() {
		err := cmd.Wait()
		if ee, ok := err.(*exec.ExitError); ok {
			p.code = ee.ExitCode()
		}
		close(p.done)
	}()
	return p, nil
}

// PID is the spawned process id.
func (p *execProcess) PID() uint32 { return p.pid }

// Exited reports the exit code once the process has exited.
func (p *execProcess) Exited() (int, bool) {
	select {
	case <-p.done:
		return p.code, true
	default:
		return 0, false
	}
}
