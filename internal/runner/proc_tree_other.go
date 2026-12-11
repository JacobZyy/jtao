//go:build !darwin && !linux

package runner

const processTreeSupported = false

func listProcessEntries() ([]processEntry, error)  { return nil, nil }
func readProcessEntry(_ int) (processEntry, error) { return processEntry{}, nil }
func processHasToken(_ int, _ []byte) bool         { return false }
