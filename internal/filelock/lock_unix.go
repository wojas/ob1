//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package filelock

import (
	"errors"
	"os"
	"syscall"
)

func lockFile(name string) (*Lock, error) {
	file, err := os.OpenFile(name, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	return flock(file)
}

// Dir takes an exclusive lock on a directory without putting anything in it. The
// result is nil where that is not possible.
func Dir(name string) (*Lock, error) {
	file, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	lock, err := flock(file)
	if err != nil && !errors.Is(err, ErrLocked) {
		return nil, nil // some network filesystems
	}
	return lock, err
}

func flock(file *os.File) (*Lock, error) {
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		switch {
		case err == nil:
			return &Lock{file: file}, nil
		case errors.Is(err, syscall.EINTR):
			continue
		case errors.Is(err, syscall.EWOULDBLOCK):
			err = ErrLocked
		}
		_ = file.Close()
		return nil, err
	}
}
