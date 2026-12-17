//go:build windows

package instance_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"mctest/internal/daemon/auth"
)

// TestJunctionInsideWorldRemovedTargetIntact (T21): the reset walk unlinks a
// junction inside the world instead of traversing it, so the world is deleted
// while the junction's target survives.
func TestJunctionInsideWorldRemovedTargetIntact(t *testing.T) {
	f := newResetFixture(t)
	outside := filepath.Join(f.root, "precious")
	marker := filepath.Join(outside, "precious.txt")
	mustWriteFile(t, marker, "keep me")
	link := filepath.Join(f.serverDir, "world", "linked")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, outside).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J: %v\n%s", err, out)
	}

	if err := f.r.WorldReset(f.ctx, f.id, false, nil); err != nil {
		t.Fatal(err)
	}
	mustNotExist(t, filepath.Join(f.serverDir, "world"))
	mustExist(t, marker)
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("junction target must survive: %v", err)
	}
}

// TestLogsJunctionEscapeRefusedBeforeDelete: logs (like plugin data) is a
// delete target too, so it is containment-checked in preflight. A logs
// junction pointing outside refuses with PATH_ESCAPE and NOTHING is deleted.
func TestLogsJunctionEscapeRefusedBeforeDelete(t *testing.T) {
	f := newResetFixture(t)
	outside := filepath.Join(f.root, "outside-logs")
	marker := filepath.Join(outside, "precious.txt")
	mustWriteFile(t, marker, "keep me")
	logs := filepath.Join(f.serverDir, "logs")
	if err := os.RemoveAll(logs); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", logs, outside).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J: %v\n%s", err, out)
	}

	err := f.r.WorldReset(f.ctx, f.id, false, nil)
	if got := auth.CodeOf(err); got != "PATH_ESCAPE" {
		t.Fatalf("err = %v (code %q), want PATH_ESCAPE", err, got)
	}
	mustExist(t, f.worldFile("level.dat"))
	mustExist(t, marker)
	if len(f.snapCalls) != 0 {
		t.Errorf("safety snapshot ran despite an escaping target: %v", f.snapCalls)
	}
}
