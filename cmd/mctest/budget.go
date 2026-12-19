package main

import (
	"path/filepath"

	"mctest/internal/fsutil"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"mctest/internal/config"
	"mctest/internal/instance"
)

// DefaultRAMBudgetMB is the RAM budget when the host's physical memory cannot
// be read. Half of physical memory is used when it can be.
const DefaultRAMBudgetMB = 8192

// memoryStatusEx mirrors MEMORYSTATUSEX for kernel32 GlobalMemoryStatusEx.
type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

var procGlobalMemoryStatusEx = windows.NewLazySystemDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx")

// physicalMemoryMB reports the host's installed RAM in MiB.
func physicalMemoryMB() (int, error) {
	var m memoryStatusEx
	m.Length = uint32(unsafe.Sizeof(m))
	r, _, err := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&m)))
	if r == 0 {
		return 0, err
	}
	return int(m.TotalPhys >> 20), nil
}

// ramBudgetFrom takes half of the host's memory: the servers share the machine
// with the OS and other apps, so never budget all of it. Unknown memory falls
// back to DefaultRAMBudgetMB.
func ramBudgetFrom(totalMB int, err error) int {
	if err != nil || totalMB <= 0 {
		return DefaultRAMBudgetMB
	}
	return totalMB / 2
}

func ramBudgetMB() int { return ramBudgetFrom(physicalMemoryMB()) }

// lifecycleConfig is the shared production lifecycle wiring: the config
// settings plus the RAM/disk budgets every create is checked against (the zero
// budgets reject every create).
func lifecycleConfig(dataRoot string, cfg config.Config) instance.LifecycleConfig {
	return instance.LifecycleConfig{
		DataRoot:               dataRoot,
		MaxConcurrentInstances: cfg.MaxConcurrentInstances,
		PortPoolSize:           cfg.PortPoolSize,
		RAMBudgetMB:            ramBudgetMB(),
		DiskBudgetBytes:        int64(cfg.DiskBudgetGB) << 30,
		DefaultHeapMB:          cfg.DefaultHeapMB,
		MinHeapMB:              cfg.MinHeapMB,
		TempTTLHours:           cfg.TempTTLHours,
		StopTimeout:            time.Duration(cfg.ServerStopTimeoutSeconds) * time.Second,
		NonHeapAllowanceMB:     cfg.NonHeapAllowanceMB,
		DaemonReserveMB:        cfg.DaemonReserveMB,
		// Destroy deletes through the reparse-safe deleter contained by the
		// instance root, never raw os.RemoveAll.
		RemoveInstanceDir: func(dir string) error {
			return fsutil.SafeDeleteTree(filepath.Join(dataRoot, "instances"), dir)
		},
	}
}
