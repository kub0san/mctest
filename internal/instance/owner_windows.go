//go:build windows

package instance

import (
	"encoding/binary"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	iphlpapi               = windows.NewLazySystemDLL("iphlpapi.dll")
	procGetExtendedTcpTable = iphlpapi.NewProc("GetExtendedTcpTable")
)

// MIB_TCPROW_OWNER_PID, 24 bytes: state, localAddr, localPort, remoteAddr,
// remotePort, owningPid - each a DWORD.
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
		p := int(low>>8 | low<<8)
		if p == port {
			return binary.LittleEndian.Uint32(buf[off+20:]), true
		}
	}
	return 0, false
}

// processName resolves a pid to its executable base name.
func processName(pid uint32) (string, bool) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return "", false
	}
	defer windows.CloseHandle(h)
	var buf [windows.MAX_PATH]uint16
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &size); err != nil {
		return "", false
	}
	return filepath.Base(windows.UTF16ToString(buf[:size])), true
}
