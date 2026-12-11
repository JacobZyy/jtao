//go:build linux

package runner

import (
	"os"
	"strconv"
	"strings"
)

func probeHostMemory() HostMemory {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return HostMemory{}
	}
	return parseLinuxMeminfo(string(data))
}

func parseLinuxMeminfo(data string) HostMemory {
	var totalKiB, availableKiB uint64
	var hasAvailable bool
	for line := range strings.SplitSeq(data, "\n") {
		key, value, _ := strings.Cut(line, ":")
		if key != "MemTotal" && key != "MemAvailable" {
			continue
		}
		fields := strings.Fields(value)
		if len(fields) == 0 {
			continue
		}
		kib, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			continue
		}
		switch key {
		case "MemTotal":
			totalKiB = kib
		case "MemAvailable":
			availableKiB = kib
			hasAvailable = true
		}
	}

	memory := HostMemory{TotalMB: totalKiB / 1024}
	if totalKiB == 0 || !hasAvailable || availableKiB > totalKiB {
		return memory
	}
	memory.AvailablePct = int(availableKiB * 100 / totalKiB)
	// meminfo only provides the available percentage for the guard.
	memory.PressureLevel = MemoryPressureNormal
	memory.Supported = true
	return memory
}
