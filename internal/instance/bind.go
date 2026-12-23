package instance

import (
	"net"
	"strconv"
)

// BindTest is an ADVISORY availability check: it binds the loopback port
// exclusively and closes it again. Between the close and the real server bind
// another process can claim the port (TOCTOU) - a start-time bind failure is
// handled by the lifecycle as PORT_UNAVAILABLE with the exact port named.
func BindTest(port int) error {
	l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		return err
	}
	return l.Close()
}

// describePortOwner names the process holding port when Windows process
// information is available, else falls back to an honest unknown.
func describePortOwner(port int) string {
	if pid, ok := portOwnerPID(port); ok {
		if name, ok := processName(pid); ok {
			return name + " (pid " + strconv.FormatUint(uint64(pid), 10) + ")"
		}
		return "pid " + strconv.FormatUint(uint64(pid), 10)
	}
	return "an unidentified process"
}

