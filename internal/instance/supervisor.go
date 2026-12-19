//go:build windows

package instance

import (
	"context"
	"fmt"
	"time"

	"mctest/internal/instance/winproc"
)

// SuperviseRequest is what the supervisor needs to launch one server process.
type SuperviseRequest struct {
	Exe  string
	Args []string
	Dir  string
}

// Supervisor launches server processes into Job Objects and stops them
// gracefully-then-forcibly.
type Supervisor struct{}

// NewSupervisor builds a supervisor.
func NewSupervisor() *Supervisor { return &Supervisor{} }

// Start launches the process contained in its own Job Object.
func (s *Supervisor) Start(ctx context.Context, inst SuperviseRequest) (*winproc.Proc, error) {
	return winproc.Launch(winproc.LaunchOpts{Exe: inst.Exe, Args: inst.Args, Dir: inst.Dir})
}

// StopGraceful sends the console `stop`, waits for a clean exit up to timeout,
// then terminates the whole job and verifies it is empty. It returns nil when
// the job is verified empty, even if escalation was needed. ctx cancellation
// aborts the post-termination poll so a client timeout does not leave the
// stop blocked past the daemon's stop budget.
func (s *Supervisor) StopGraceful(ctx context.Context, p *winproc.Proc, timeout time.Duration) error {
	_ = p.ConsoleWrite("stop") // server may already be gone; escalation follows regardless
	if err := p.WaitExit(timeout); err != nil {
		// Graceful exit did not happen in time: terminate the whole job.
		if err := p.KillJob(); err != nil {
			return fmt.Errorf("terminate job: %w", err)
		}
		// Verify the job empties, bounded by context cancellation and deadline.
		deadline := time.Now().Add(timeout)
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			pids, err := p.JobPIDs()
			if err != nil {
				return err
			}
			if len(pids) == 0 {
				return nil
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("job still holds processes after terminate: %v", pids)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	return nil
}
