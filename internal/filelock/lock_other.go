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

// Held reports whether somebody has the lock on a file.
func Held(name string) (bool, error) {
	_, err := os.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// Dir is not supported here.
func Dir(string) (*Lock, error) { return nil, nil }
