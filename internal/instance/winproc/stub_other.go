//go:build !windows

// Package winproc launches and contains child processes.
package winproc

import (
	"errors"
	"io"
	"time"
)

var ErrUnsupported = errors.New("process supervision is implemented for Windows only")

type LaunchOpts struct {
	Exe  string
	Args []string
	Dir  string
}

type Proc struct{}

func Launch(o LaunchOpts) (*Proc, error) { return nil, ErrUnsupported }

func (p *Proc) PID() uint32                    { return 0 }
func (p *Proc) Stdout() io.ReadCloser          { return nil }
func (p *Proc) Stderr() io.ReadCloser          { return nil }
func (p *Proc) ConsoleWrite(line string) error { return ErrUnsupported }
func (p *Proc) WaitExit(timeout time.Duration) error {
	return ErrUnsupported
}
func (p *Proc) KillJob() error             { return ErrUnsupported }
func (p *Proc) CloseJob()                  {}
func (p *Proc) JobPIDs() ([]uint32, error) { return nil, ErrUnsupported }
func (p *Proc) Close()                     {}
