//go:build !darwin && !linux

package runner

func probeHostMemory() HostMemory {
	return HostMemory{Supported: false}
}
