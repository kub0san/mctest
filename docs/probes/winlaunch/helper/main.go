//go:build windows

// helper is the probe child: it spawns a descendant IMMEDIATELY at startup
// (before writing its marker), then echoes stdin and blocks.
package main

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"golang.org/x/sys/windows"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--child" {
		// Descendant: block forever (killed via the Job Object).
		buf := make([]byte, 1)
		for {
			if _, err := os.Stdin.Read(buf); err != nil {
				select {} // stdin closed: stay alive anyway
			}
		}
	}

	marker := ""
	var probeHandle uint64
	for _, a := range os.Args[1:] {
		if v, ok := strings.CutPrefix(a, "--marker="); ok {
			marker = v
		}
		if v, ok := strings.CutPrefix(a, "--probe-handle="); ok {
			probeHandle, _ = strconv.ParseUint(v, 10, 64)
		}
	}

	// Spawn the descendant before any marker/user code runs.
	self, err := os.Executable()
	if err != nil {
		fmt.Printf("child-error=%v\n", err)
		os.Exit(1)
	}
	cmd := exec.Command(self, "--child")
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		fmt.Printf("child-error=%v\n", err)
		os.Exit(1)
	}
	fmt.Printf("child=%d\n", cmd.Process.Pid)

	if marker != "" {
		if err := os.WriteFile(marker, []byte("user-code-ran"), 0o644); err != nil {
			fmt.Printf("marker-error=%v\n", err)
		}
	}

	if probeHandle != 0 {
		if _, err := windows.WaitForSingleObject(windows.Handle(probeHandle), 0); err != nil {
			fmt.Println("handle-not-inherited")
		} else {
			fmt.Println("handle-inherited")
		}
	}

	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		fmt.Printf("echo:%s\n", sc.Text())
		fmt.Fprintf(os.Stderr, "err:%s\n", sc.Text())
	}
	select {} // stay alive until the job is terminated
}
