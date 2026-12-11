package runner

import (
	"bytes"
	"errors"
	"os"
	"syscall"
	"time"
)

type processEntry struct {
	pid, ppid, pgid int
	started         uint64
	alive           bool
}

type processTree struct {
	root  int
	token []byte
	known map[int]uint64 // creation times keep reparented descendants tied to this run
}

type processTargets struct {
	members       []processEntry
	groupLeaders  []processEntry
	fallbackGroup int
}

func (tree *processTree) terminate(unreaped bool, grace time.Duration) (processTargets, bool) {
	targets := tree.targets(unreaped)
	if len(targets.members) == 0 && !targets.alive() {
		return targets, false
	}
	targets.signal(syscall.SIGTERM)
	targets.waitExit(grace)
	targets = tree.targets(unreaped)
	if !targets.alive() {
		return targets, false
	}
	targets.signal(syscall.SIGKILL)
	return targets, true
}

// Reparented descendants can be rediscovered by token after the root is reaped.
func (tree *processTree) sweepOrphans() (alive, escalated bool) {
	survivors, escalated := tree.terminate(false, orphanGraceWindow)
	if !escalated {
		return survivors.alive(), false
	}
	deadline := time.Now().Add(killJoinDeadline)
	for {
		survivors.waitExit(time.Until(deadline))
		survivors = tree.targets(false)
		if !survivors.alive() {
			return false, true
		}
		if !time.Now().Before(deadline) {
			return true, true
		}
		// Catch children spawned while their parents were being killed.
		survivors.signal(syscall.SIGKILL)
	}
}

func (tree *processTree) targets(unreaped bool) processTargets {
	rows, err := listProcessEntries()
	if !processTreeSupported || err != nil {
		targets := processTargets{}
		// On supported platforms a reaped root no longer pins the old group ID.
		if unreaped || !processTreeSupported {
			targets.fallbackGroup = tree.root
		}
		for pid, started := range tree.known {
			targets.members = append(targets.members, processEntry{pid: pid, started: started})
		}
		return targets
	}

	self, parent := os.Getpid(), os.Getppid()
	children := make(map[int][]processEntry)
	var queue []processEntry
	for _, row := range rows {
		if row.pid <= 1 || row.pid == self || row.pid == parent {
			continue
		}
		children[row.ppid] = append(children[row.ppid], row)
		started, known := tree.known[row.pid]
		switch {
		case known && row.started == started:
			queue = append(queue, row)
		case unreaped && (row.pid == tree.root || row.ppid == tree.root):
			queue = append(queue, row)
		case unreaped && row.pgid == tree.root && row.ppid == 1:
			// An orphan can already be adopted by init when root exit is observed.
			// Its original group is still pinned by the unreaped root.
			queue = append(queue, row)
		case !unreaped && row.alive && processHasToken(row.pid, tree.token):
			queue = append(queue, row)
		}
	}

	owned := make(map[int]struct{})
	targets := processTargets{}
	for i := 0; i < len(queue); i++ {
		row := queue[i]
		if _, seen := owned[row.pid]; seen {
			continue
		}
		owned[row.pid] = struct{}{}
		tree.known[row.pid] = row.started
		if row.alive {
			targets.members = append(targets.members, row)
		}
		for _, child := range children[row.pid] {
			if child.started >= row.started {
				queue = append(queue, child)
			}
		}
	}
	if len(targets.members) == 0 {
		return targets
	}

	// A descendant may have joined another process group. Use group signals
	// only when the leader and every live member belong to this run.
	shared := make(map[int]bool)
	active := make(map[int]bool)
	for _, row := range rows {
		_, belongs := owned[row.pid]
		if row.pid == self || row.pid == parent || (row.alive && !belongs) {
			shared[row.pgid] = true
		}
		if row.alive && belongs {
			active[row.pgid] = true
		}
	}
	for _, row := range queue {
		if row.pid == row.pgid && active[row.pgid] && !shared[row.pgid] {
			targets.groupLeaders = append(targets.groupLeaders, row)
			delete(active, row.pgid)
		}
	}
	return targets
}

func (targets processTargets) signal(sig syscall.Signal) {
	signaled := make(map[int]bool)
	if targets.fallbackGroup > 1 {
		signaled[targets.fallbackGroup] = syscall.Kill(-targets.fallbackGroup, sig) == nil
	}
	for _, leader := range targets.groupLeaders {
		current, err := readProcessEntry(leader.pid)
		if err == nil && current.pid == leader.pid && current.started == leader.started && current.pgid == leader.pgid {
			signaled[leader.pgid] = syscall.Kill(-leader.pgid, sig) == nil
		}
	}
	for _, member := range targets.members {
		// On Linux FindProcess can hold a pidfd across the identity check and signal.
		process, err := os.FindProcess(member.pid)
		if err != nil {
			continue
		}
		current, err := readProcessEntry(member.pid)
		if err == nil && current.alive && current.pid == member.pid && current.started == member.started && !signaled[current.pgid] {
			_ = process.Signal(sig)
		}
		_ = process.Release()
	}
}

func (targets processTargets) alive() bool {
	for _, member := range targets.members {
		current, err := readProcessEntry(member.pid)
		if err != nil && isPIDSignalable(member.pid) {
			return true
		}
		if err == nil && current.alive && current.pid == member.pid && current.started == member.started {
			return true
		}
	}
	if targets.fallbackGroup > 1 {
		err := syscall.Kill(-targets.fallbackGroup, 0)
		return err == nil || errors.Is(err, syscall.EPERM)
	}
	return false
}

func (targets processTargets) waitExit(timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	backoff := groupPollInitBackoff
	for targets.alive() {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return
		}
		time.Sleep(min(backoff, remaining))
		backoff = min(backoff*2, groupPollMaxBackoff)
	}
}

func hasProcessToken(env, token []byte) bool {
	for entry := range bytes.SplitSeq(env, []byte{0}) {
		if bytes.Equal(entry, token) {
			return true
		}
	}
	return false
}
