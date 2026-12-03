//go:build !darwin && !linux

package runner

import "errors"

var errExitObserverUnsupported = errors.New("unreaped exit observer unsupported on this platform")

type exitObserver struct{}

func openExitObserver(_ int) (*exitObserver, error) { return nil, errExitObserverUnsupported }
func (*exitObserver) Wait() error                  { return errExitObserverUnsupported }
func (*exitObserver) Close() error                 { return nil }
