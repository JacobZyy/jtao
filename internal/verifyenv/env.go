// Package verifyenv defines how explicit verification overrides are passed to
// subprocesses and compared with receipts, independently of the host environment.
package verifyenv

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
)

// Entries returns deterministic KEY=VALUE entries suitable for os/exec.
func Entries(env map[string]string) ([]string, error) {
	var entries []string
	for key, value := range env {
		if key == "" || strings.ContainsAny(key, "=\x00") {
			return nil, fmt.Errorf("invalid verification env key %q", key)
		}
		if strings.ContainsRune(value, 0) {
			return nil, fmt.Errorf("verification env value for %q contains a NUL byte", key)
		}
		entries = append(entries, key+"="+value)
	}
	slices.Sort(entries)
	return entries, nil
}

// Digest binds a receipt to the overrides without copying values into
// audit files. Empty overrides retain the digest of legacy receipts.
func Digest(entries []string) string {
	if len(entries) == 0 {
		return ""
	}
	if !slices.IsSorted(entries) {
		entries = slices.Clone(entries)
		slices.Sort(entries)
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(entries, "\x00"))))
}
