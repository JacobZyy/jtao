//go:build linux

package runner

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// ProcessIdentity returns the boot-scoped process starttime identity and
// non-zombie liveness for pid on Linux via /proc/<pid>/stat.
func ProcessIdentity(pid int) (string, bool, error) {
	if pid <= 0 {
		return "", false, nil
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	stat := string(raw)
	closeIdx := strings.LastIndexByte(stat, ')')
	if closeIdx < 0 || closeIdx+1 >= len(stat) {
		return "", false, errors.New("invalid process identity")
	}
	fields := strings.Fields(stat[closeIdx+1:])
	if len(fields) < 20 {
		return "", false, errors.New("invalid process identity")
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", false, err
	}
	return strings.TrimSpace(string(boot)) + ":" + fields[19], fields[0] != "Z", nil
}
