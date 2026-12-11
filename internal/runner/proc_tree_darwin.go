//go:build darwin

package runner

import (
	"bytes"
	"encoding/binary"
	"errors"

	"golang.org/x/sys/unix"
)

const processTreeSupported = true

func listProcessEntries() ([]processEntry, error) {
	rows, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, err
	}
	entries := make([]processEntry, 0, len(rows))
	for i := range rows {
		entries = append(entries, darwinProcessEntry(&rows[i]))
	}
	return entries, nil
}

func readProcessEntry(pid int) (processEntry, error) {
	rows, err := unix.SysctlKinfoProcSlice("kern.proc.pid", pid)
	if errors.Is(err, unix.ESRCH) || (err == nil && len(rows) == 0) {
		return processEntry{}, nil
	}
	if err != nil {
		return processEntry{}, err
	}
	return darwinProcessEntry(&rows[0]), nil
}

func darwinProcessEntry(row *unix.KinfoProc) processEntry {
	return processEntry{
		pid:     int(row.Proc.P_pid),
		ppid:    int(row.Eproc.Ppid),
		pgid:    int(row.Eproc.Pgid),
		started: uint64(row.Proc.P_starttime.Sec)*1_000_000 + uint64(row.Proc.P_starttime.Usec),
		alive:   row.Proc.P_stat != darwinProcZombie,
	}
}

func processHasToken(pid int, token []byte) bool {
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(raw) < 4 {
		return false
	}
	// The native argc is followed by the saved executable path, alignment NULs,
	// and argc NUL-terminated arguments. Only search the environment after argv.
	argc := int(int32(binary.NativeEndian.Uint32(raw[:4])))
	_, args, pathFound := bytes.Cut(raw[4:], []byte{0})
	if !pathFound || argc < 0 {
		return false
	}
	env := bytes.TrimLeft(args, "\x00")
	for range argc {
		_, rest, found := bytes.Cut(env, []byte{0})
		if !found {
			return false
		}
		env = rest
	}
	return hasProcessToken(env, token)
}
