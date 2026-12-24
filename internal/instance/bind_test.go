package instance

import (
	"net"
	"runtime"
	"strings"
	"testing"
)

// The port-conflict diagnostic used to format the pid into a fixed 8-byte
// buffer, which panicked for pids with 9+ digits. It must stay panic-free.
func TestDescribePortOwnerOfHeldPort(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	port := l.Addr().(*net.TCPAddr).Port

	got := describePortOwner(port)
	if got == "" {
		t.Fatal("describePortOwner returned an empty owner")
	}
	if runtime.GOOS == "windows" && !strings.Contains(got, "pid") {
		t.Fatalf("describePortOwner(%d) = %q, want the owning pid named", port, got)
	}
}

func TestBindTestRejectsHeldPort(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	port := l.Addr().(*net.TCPAddr).Port
	if err := BindTest(port); err == nil {
		t.Fatalf("BindTest(%d) succeeded on a held port", port)
	}
}
