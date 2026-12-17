//go:build windows

package hub

import (
	"context"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// defaultSpawn starts the shared hub detached: it must outlive this daemon.
// The caller's context is deliberately not attached - canceling a request must
// never terminate the singleton hub.
func defaultSpawn(context.Context) (Process, error) {
	cmd := exec.Command("cmd.exe", "/c", "npx craftwire@"+DefaultVersion+" serve")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS,
		HideWindow:    true,
	}
	return startCommand(cmd)
}
