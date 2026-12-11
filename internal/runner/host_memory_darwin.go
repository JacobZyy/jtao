//go:build darwin

package runner

import "golang.org/x/sys/unix"

func probeHostMemory() HostMemory {
	total, err := unix.SysctlUint64("hw.memsize")
	if err != nil || total == 0 {
		return HostMemory{}
	}
	memory := HostMemory{TotalMB: total / (1 << 20)}
	available, err := unix.SysctlUint32("kern.memorystatus_level")
	if err != nil || available > 100 {
		return memory
	}
	pressure, err := unix.SysctlUint32("kern.memorystatus_vm_pressure_level")
	if err != nil {
		return memory
	}
	level := darwinMemoryPressureLevel(pressure)
	if level == "" {
		return memory
	}
	memory.AvailablePct = int(available)
	memory.PressureLevel = level
	memory.Supported = true
	return memory
}

func darwinMemoryPressureLevel(pressure uint32) MemoryPressureLevel {
	// XNU exports NOTE_MEMORYSTATUS_PRESSURE_* flags from this sysctl.
	switch pressure {
	case 1:
		return MemoryPressureNormal
	case 2:
		return MemoryPressureWarn
	case 4:
		return MemoryPressureCritical
	default:
		return ""
	}
}
