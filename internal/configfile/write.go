package configfile

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// Lock holds an exclusive advisory lock across a read-modify-write. Close the returned file to release it.
func Lock(path string) (*os.File, error) {
	return lockFile(path, unix.LOCK_EX)
}

// TryLock returns immediately with a nil file and nil error on contention.
func TryLock(path string) (*os.File, error) {
	lock, err := lockFile(path, unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return nil, nil
	}
	return lock, err
}

func lockFile(path string, flags int) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create config directory: %w", err)
	}
	// Lock a separate file so the lock survives replacing config.json.
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open config lock: %w", err)
	}
	for {
		err := unix.Flock(int(lock.Fd()), flags)
		if err == nil {
			return lock, nil
		}
		if !errors.Is(err, unix.EINTR) {
			_ = lock.Close()
			return nil, fmt.Errorf("lock config: %w", err)
		}
	}
}

// WriteAtomic replaces the entire document. Callers updating shared files must hold Lock.
func WriteAtomic(path string, document map[string]json.RawMessage) error {
	data, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), "config-*.json.tmp")
	if err != nil {
		return fmt.Errorf("create temp config file: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp config file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp config file: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("replace config: %w", err)
	}
	return nil
}

// MergeFields applies the JSON fields of update, retaining unrecognized fields.
func MergeFields(data json.RawMessage, update any) (json.RawMessage, error) {
	fields, err := DecodeObject(data)
	if err != nil {
		return nil, err
	}
	changed, err := json.Marshal(update)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(changed, &fields); err != nil {
		return nil, err
	}
	return json.Marshal(fields)
}
