//go:build darwin

package runner

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

const darwinProcZombie = 5 // SZOMB in Darwin's sys/proc.h

// ProcessIdentity returns the process creation timestamp identity and non-zombie
// liveness for pid on macOS via kern.proc.pid.
func ProcessIdentity(pid int) (string, bool, error) {
	if pid <= 0 {
		return "", false, nil
	}
	rows, err := unix.SysctlKinfoProcSlice("kern.proc.pid", pid)
	if errors.Is(err, unix.ESRCH) || (err == nil && len(rows) == 0) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	proc := rows[0].Proc
	if len(rows) != 1 || int(proc.P_pid) != pid || proc.P_starttime.Sec <= 0 {
		return "", false, errors.New("invalid process identity")
	}
	identity := fmt.Sprintf("%d:%06d", proc.P_starttime.Sec, proc.P_starttime.Usec)
	return identity, proc.P_stat != darwinProcZombie, nil
}
