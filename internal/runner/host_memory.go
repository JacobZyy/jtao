package runner

// MemoryPressureLevel is the host's reported memory pressure.
type MemoryPressureLevel string

const (
	MemoryPressureNormal   MemoryPressureLevel = "normal"
	MemoryPressureWarn     MemoryPressureLevel = "warn"
	MemoryPressureCritical MemoryPressureLevel = "critical"
)

// HostMemory is a snapshot of physical memory. TotalMB is measured in MiB.
// When Supported is false, TotalMB may still be known but the watermarks are unavailable.
type HostMemory struct {
	TotalMB       uint64              `json:"totalMB"`
	AvailablePct  int                 `json:"availablePct"`
	PressureLevel MemoryPressureLevel `json:"pressureLevel"`
	Supported     bool                `json:"supported"`
}

// ProbeHostMemory reads host memory without starting a subprocess or using cgo.
func ProbeHostMemory() HostMemory {
	return probeHostMemory()
}
