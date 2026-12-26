//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd)

package filelock

import (
	"errors"
	"fmt"
	"os"
)

// lockFile has no lock that ends with the process here, so a file that a crashed
// process left behind has to be deleted by hand.
func lockFile(name string) (*Lock, error) {
	file, err := os.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("%w (delete %s if it is not running)", ErrLocked, name)
	}
	if err != nil {
		return nil, err
	}
	return &Lock{file: file, remove: true}, nil
}

// Shared only looks here whether somebody has the lock on a file: the result is nil, and
// File is possible right after it. A file of its own would keep File from working after a
// crash, until somebody deletes it.
func Shared(name string, _ bool) (*Lock, error) {
	_, err := os.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err == nil {
		err = ErrLocked
	}
	return nil, err
}

// Dir is not supported here.
func Dir(string) (*Lock, error) { return nil, nil }
