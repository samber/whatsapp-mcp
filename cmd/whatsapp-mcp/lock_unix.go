//go:build unix

package main

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// lockFile opens (creating with lockFileMode) the lock file at path and takes
// an exclusive, non-blocking flock on it.
func lockFile(path string) (release func() error, err error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, lockFileMode) //nolint:gosec // G304: operator-supplied path
	if err != nil {
		return nil, fmt.Errorf("lock database: %w", err)
	}

	fd := int(f.Fd())
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errors.Join(errDatabaseInUse, f.Close())
		}

		return nil, errors.Join(fmt.Errorf("lock database: %w", err), f.Close())
	}

	return func() error {
		return errors.Join(syscall.Flock(fd, syscall.LOCK_UN), f.Close())
	}, nil
}
