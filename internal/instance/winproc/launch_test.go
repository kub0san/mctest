//go:build windows

package winproc_test

import (
	"bufio"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mctest/internal/instance/winproc"
)

func buildHelper(t *testing.T) string {
	t.Helper()
	exe := filepath.Join(t.TempDir(), "helper.exe")
	cmd := exec.Command("go", "build", "-o", exe, "mctest/docs/probes/winlaunch/helper")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build helper: %v\n%s", err, out)
	}
	return exe
}

func TestLaunchContainsAndKillsTree(t *testing.T) {
	exe := buildHelper(t)
	p, err := winproc.Launch(winproc.LaunchOpts{Exe: exe})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	br := bufio.NewReader(p.Stdout())
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(line, "child=") {
		t.Fatalf("first line = %q", line)
	}
	if err := p.ConsoleWrite("hi"); err != nil {
		t.Fatal(err)
	}
	echo, err := br.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(echo) != "echo:hi" {
		t.Fatalf("echo = %q", echo)
	}

	if err := p.KillJob(); err != nil {
		t.Fatal(err)
	}
	if err := p.WaitExit(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		pids, err := p.JobPIDs()
		if err != nil {
			t.Fatal(err)
		}
		if len(pids) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job not empty: %v", pids)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
