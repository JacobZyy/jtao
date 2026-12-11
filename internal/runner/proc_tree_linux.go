//go:build linux

package runner

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

const processTreeSupported = true

func listProcessEntries() ([]processEntry, error) {
	dirs, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	entries := make([]processEntry, 0, len(dirs))
	for _, dir := range dirs {
		pid, err := strconv.Atoi(dir.Name())
		if err != nil || pid <= 0 || !dir.IsDir() {
			continue
		}
		entry, err := readProcessEntry(pid)
		if err == nil && entry.pid != 0 {
			entries = append(entries, entry)
		}
	}
	return entries, nil
}

func readProcessEntry(pid int) (processEntry, error) {
	fields, err := readLinuxProcessStat(pid)
	if errors.Is(err, os.ErrNotExist) {
		return processEntry{}, nil
	}
	if err != nil {
		return processEntry{}, err
	}
	ppid, ppidErr := strconv.Atoi(fields[1])
	pgid, pgidErr := strconv.Atoi(fields[2])
	started, startErr := strconv.ParseUint(fields[19], 10, 64)
	if ppidErr != nil || pgidErr != nil || startErr != nil {
		return processEntry{}, errors.New("invalid process ancestry or start time")
	}
	state := fields[0]
	return processEntry{
		pid:     pid,
		ppid:    ppid,
		pgid:    pgid,
		started: started,
		alive:   state != "Z" && state != "X" && state != "x",
	}, nil
}

func readLinuxProcessStat(pid int) ([]string, error) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return nil, err
	}
	// The parenthesized comm field can contain whitespace and parentheses.
	stat := string(raw)
	closeIdx := strings.LastIndexByte(stat, ')')
	if closeIdx < 0 {
		return nil, errors.New("invalid process identity")
	}
	fields := strings.Fields(stat[closeIdx+1:])
	if len(fields) < 20 {
		return nil, errors.New("invalid process identity")
	}
	return fields, nil
}

func processHasToken(pid int, token []byte) bool {
	env, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	return err == nil && hasProcessToken(env, token)
}
