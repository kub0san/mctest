//go:build !windows

package hub

import (
	"context"
	"os/exec"
)

// defaultSpawn starts the shared hub detached from this daemon's request
// lifecycle (the context is intentionally unused).
func defaultSpawn(context.Context) (Process, error) {
	return startCommand(exec.Command("npx", "craftwire@"+DefaultVersion, "serve"))
}
