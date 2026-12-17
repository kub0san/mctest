//go:build windows

package hub

import (
	"encoding/binary"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	iphlpapi                = windows.NewLazySystemDLL("iphlpapi.dll")
	procGetExtendedTcpTable = iphlpapi.NewProc("GetExtendedTcpTable")
)

// MIB_TCPROW_OWNER_PID: state, localAddr, localPort, remoteAddr, remotePort,
// owningPid - each a DWORD.
type mibTCPRowOwnerPID struct {
	State      uint32
	LocalAddr  uint32
	LocalPort  uint32
	RemoteAddr uint32
	RemotePort uint32
	OwningPID  uint32
}

const (
	afInet                   = 2
	tcpTableOwnerPIDListener = 3
	errInsufficientBuffer    = 122

	// Unix epoch in FILETIME 100ns ticks (the constant Nanoseconds() would
	// overflow int64 for modern dates).
	unixEpochOffset100ns uint64 = 116444736000000000
)

// portOwnerPID looks up the listening process for a loopback port.
func portOwnerPID(port int) (uint32, bool) {
	var size uint32
	r, _, _ := procGetExtendedTcpTable.Call(0, uintptr(unsafe.Pointer(&size)), 0, afInet, tcpTableOwnerPIDListener, 0)
	if r != errInsufficientBuffer {
		return 0, false
	}
	buf := make([]byte, size)
	r, _, _ = procGetExtendedTcpTable.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)), 0, afInet, tcpTableOwnerPIDListener, 0)
	if r != 0 {
		return 0, false
	}
	n := binary.LittleEndian.Uint32(buf)
	rowSize := int(unsafe.Sizeof(mibTCPRowOwnerPID{}))
	for i := 0; i < int(n); i++ {
		off := 4 + i*rowSize
		if off+rowSize > len(buf) {
			break
		}
		// dwLocalPort holds the port in network byte order in its low 16 bits.
		low := uint16(binary.LittleEndian.Uint32(buf[off+8:]))
		if int(low>>8|low<<8) == port {
			return binary.LittleEndian.Uint32(buf[off+20:]), true
		}
	}
	return 0, false
}

// defaultLookup resolves the listener on port to its PID, executable and
// creation time. A missing process still yields the PID when the table knows it.
func defaultLookup(port int) (ProcessInfo, bool) {
	pid, ok := portOwnerPID(port)
	if !ok {
		return ProcessInfo{}, false
	}
	info := ProcessInfo{PID: pid}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return info, true
	}
	defer windows.CloseHandle(h)
	var buf [windows.MAX_PATH]uint16
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &size); err == nil {
		info.Exe = windows.UTF16ToString(buf[:size])
	}
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err == nil {
		ticks := uint64(creation.HighDateTime)<<32 | uint64(creation.LowDateTime)
		info.CreationTime = time.Unix(0, int64(ticks-unixEpochOffset100ns)*100)
	}
	return info, true
}
