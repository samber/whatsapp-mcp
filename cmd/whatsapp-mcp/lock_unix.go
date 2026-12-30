//go:build unix

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// lockFile opens (creating with lockFileMode) the lock file at path and takes
// an exclusive, non-blocking flock on it.
func lockFile(path string) (release func() error, err error) {
	f, err := openInDir(path, os.O_RDWR|os.O_CREATE, lockFileMode)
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

// openInDir opens the file at path through an os.Root on its directory, so the
// open can only reach that directory: the name cannot climb out of it, nor
// follow a symlink out of it. The path comes from the operator's own
// configuration, never from a request.
func openInDir(path string, flag int, perm fs.FileMode) (*os.File, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}

	f, openErr := root.OpenFile(filepath.Base(path), flag, perm)
	if closeErr := root.Close(); closeErr != nil {
		if f != nil {
			closeErr = errors.Join(closeErr, f.Close())
		}

		return nil, closeErr
	}

	if openErr != nil {
		return nil, openErr
	}

	return f, nil
}
