//go:build linux

package runner

import (
	"encoding/binary"
	"errors"
	"sync"

	"golang.org/x/sys/unix"
)

// exitObserver watches a child process exit via Linux pidfd_open + poll without
// reaping the child first, keeping its PGID pinned during group teardown.
type exitObserver struct {
	mu     sync.Mutex
	pidfd  int
	wakefd int
	exited bool
	closed bool
}

func openExitObserver(pid int) (*exitObserver, error) {
	if pid <= 0 {
		return nil, unix.EINVAL
	}
	pidfd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		if errors.Is(err, unix.ESRCH) {
			return &exitObserver{pidfd: -1, wakefd: -1, exited: true}, nil
		}
		return nil, err
	}
	wakefd, err := unix.Eventfd(0, unix.EFD_NONBLOCK|unix.EFD_CLOEXEC)
	if err != nil {
		_ = unix.Close(pidfd)
		return nil, err
	}
	return &exitObserver{pidfd: pidfd, wakefd: wakefd}, nil
}

func (o *exitObserver) Close() error {
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return nil
	}
	o.closed = true
	pidfd := o.pidfd
	wakefd := o.wakefd
	o.pidfd = -1
	o.wakefd = -1
	o.mu.Unlock()

	if wakefd >= 0 {
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], 1)
		_, _ = unix.Write(wakefd, buf[:])
		_ = unix.Close(wakefd)
	}
	if pidfd >= 0 {
		return unix.Close(pidfd)
	}
	return nil
}

func (o *exitObserver) Wait() error {
	o.mu.Lock()
	if o.exited {
		o.mu.Unlock()
		return nil
	}
	pidfd := o.pidfd
	wakefd := o.wakefd
	o.mu.Unlock()
	if pidfd < 0 || wakefd < 0 {
		return errors.New("process exit observer closed")
	}

	fds := []unix.PollFd{
		{Fd: int32(pidfd), Events: unix.POLLIN},
		{Fd: int32(wakefd), Events: unix.POLLIN},
	}
	for {
		_, err := unix.Poll(fds, -1)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			o.mu.Lock()
			closed := o.closed
			o.mu.Unlock()
			if closed && errors.Is(err, unix.EBADF) {
				return errors.New("process exit observer closed")
			}
			return err
		}
		if fds[0].Revents&(unix.POLLIN|unix.POLLHUP) != 0 {
			return nil
		}
		if fds[1].Revents&(unix.POLLIN|unix.POLLNVAL) != 0 {
			return errors.New("process exit observer closed")
		}
	}
}
