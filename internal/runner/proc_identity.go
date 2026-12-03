package runner

import (
	"errors"
	"syscall"
)

// IsProcessOwnerAlive reports whether pid is alive, non-zombie, and—when
// expectedIdentity is non-empty—still matches the original process creation
// identity so recycled PIDs cannot falsely keep stale leases or locks alive.
func IsProcessOwnerAlive(pid int, expectedIdentity string) bool {
	if pid <= 0 {
		return false
	}
	currentIdentity, alive, err := ProcessIdentity(pid)
	if err != nil {
		return isPIDSignalable(pid)
	}
	if !alive {
		return false
	}
	if expectedIdentity != "" && currentIdentity != "" && currentIdentity != expectedIdentity {
		return false
	}
	return true
}

func isPIDSignalable(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
