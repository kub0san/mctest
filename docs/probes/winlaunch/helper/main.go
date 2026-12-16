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
	"syscall"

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
	var probeWrite uint64
	breakaway := false
	for _, a := range os.Args[1:] {
		if v, ok := strings.CutPrefix(a, "--marker="); ok {
			marker = v
		}
		if v, ok := strings.CutPrefix(a, "--probe-write-handle="); ok {
			probeWrite, _ = strconv.ParseUint(v, 10, 64)
		}
		if a == "--try-breakaway" {
			breakaway = true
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

	if probeWrite != 0 {
		f := os.NewFile(uintptr(probeWrite), "probe")
		if f == nil {
			fmt.Println("handle-not-inherited")
		} else if _, err := f.Write([]byte("LEAKED")); err != nil {
			fmt.Println("handle-not-inherited")
		} else {
			fmt.Println("handle-write-ok")
		}
	}

	if breakaway {
		self, _ := os.Executable()
		cmd := exec.Command(self, "--child")
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_BREAKAWAY_FROM_JOB}
		if err := cmd.Start(); err != nil {
			fmt.Println("breakaway-denied")
		} else {
			fmt.Printf("breakaway-ok=%d\n", cmd.Process.Pid)
		}
	}

	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		fmt.Printf("echo:%s\n", sc.Text())
		fmt.Fprintf(os.Stderr, "err:%s\n", sc.Text())
	}
	select {} // stay alive until the job is terminated
}
