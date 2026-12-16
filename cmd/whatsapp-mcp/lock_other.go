//go:build !unix

package main

import "errors"

// errLockUnsupported stops serve and rekey on systems without flock: without
// the lock, rekey could rewrite secrets under a running server.
var errLockUnsupported = errors.New("lock database: unsupported OS: serve and rekey need flock (Linux, macOS or another Unix)")

// lockFile always fails: this OS has no flock.
func lockFile(string) (func() error, error) {
	return nil, errLockUnsupported
}
