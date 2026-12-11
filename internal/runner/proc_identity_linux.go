//go:build linux

package runner

import (
	"errors"
	"os"
	"strings"
)

// ProcessIdentity returns the boot-scoped process starttime identity and
// non-zombie liveness for pid on Linux via /proc/<pid>/stat.
func ProcessIdentity(pid int) (string, bool, error) {
	if pid <= 0 {
		return "", false, nil
	}
	fields, err := readLinuxProcessStat(pid)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", false, err
	}
	return strings.TrimSpace(string(boot)) + ":" + fields[19], fields[0] != "Z", nil
}
