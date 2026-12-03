//go:build darwin

package runner

import (
	"errors"
	"sync"

	"golang.org/x/sys/unix"
)

const darwinObserverWakeIdent uint64 = 1

// exitObserver watches a child process exit via Darwin kqueue (EVFILT_PROC /
// NOTE_EXIT) without polling and without prematurely reaping the child, keeping
// its PGID pinned until process-group cleanup completes.
type exitObserver struct {
	mu     sync.Mutex
	kq     int
	exited bool
	closed bool
}

func openExitObserver(pid int) (*exitObserver, error) {
	if pid <= 0 {
		return nil, unix.EINVAL
	}
	kq, err := unix.Kqueue()
	if err != nil {
		return nil, err
	}
	unix.CloseOnExec(kq)

	wake := []unix.Kevent_t{{
		Ident:  darwinObserverWakeIdent,
		Filter: unix.EVFILT_USER,
		Flags:  unix.EV_ADD | unix.EV_CLEAR,
	}}
	if _, err := unix.Kevent(kq, wake, nil, nil); err != nil {
		_ = unix.Close(kq)
		return nil, err
	}

	proc := []unix.Kevent_t{{
		Ident:  uint64(pid),
		Filter: unix.EVFILT_PROC,
		Flags:  unix.EV_ADD | unix.EV_ONESHOT,
		Fflags: unix.NOTE_EXIT,
	}}
	if _, err := unix.Kevent(kq, proc, nil, nil); err != nil {
		_ = unix.Close(kq)
		if errors.Is(err, unix.ESRCH) {
			return &exitObserver{kq: -1, exited: true}, nil
		}
		return nil, err
	}
	return &exitObserver{kq: kq}, nil
}

func (o *exitObserver) Close() error {
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return nil
	}
	o.closed = true
	kq := o.kq
	o.kq = -1
	o.mu.Unlock()
	if kq < 0 {
		return nil
	}
	wake := []unix.Kevent_t{{
		Ident:  darwinObserverWakeIdent,
		Filter: unix.EVFILT_USER,
		Fflags: unix.NOTE_TRIGGER,
	}}
	_, _ = unix.Kevent(kq, wake, nil, nil)
	return unix.Close(kq)
}

func (o *exitObserver) Wait() error {
	o.mu.Lock()
	if o.exited {
		o.mu.Unlock()
		return nil
	}
	kq := o.kq
	o.mu.Unlock()
	if kq < 0 {
		return errors.New("process exit observer closed")
	}
	var events [1]unix.Kevent_t
	for {
		n, err := unix.Kevent(kq, nil, events[:], nil)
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
		if n > 0 {
			if events[0].Filter == unix.EVFILT_PROC && events[0].Fflags&unix.NOTE_EXIT != 0 {
				return nil
			}
			if events[0].Filter == unix.EVFILT_USER {
				return errors.New("process exit observer closed")
			}
		}
	}
}
