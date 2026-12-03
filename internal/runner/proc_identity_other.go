//go:build !darwin && !linux

package runner

// ProcessIdentity falls back to signal liveness when OS start-time inspection
// is unavailable on the current platform.
func ProcessIdentity(pid int) (string, bool, error) {
	return "", isPIDSignalable(pid), nil
}
