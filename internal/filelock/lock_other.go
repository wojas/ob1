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
		return nil, fmt.Errorf("%w; if there is none, delete %s; it was", ErrLocked, name)
	}
	if err != nil {
		return nil, err
	}
	return &Lock{file: file, remove: true}, nil
}

// Dir is not supported here.
func Dir(string) (*Lock, error) { return nil, nil }
