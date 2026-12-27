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
	return flock(file, syscall.LOCK_EX)
}

// Shared takes a lock that others can have at the same time, but not together with one of
// File. It returns ErrLocked at once if somebody has that. The file is created if create is
// set. The result is nil if there is no file, or if the filesystem has no locks: File fails
// there too.
func Shared(name string, create bool) (*Lock, error) {
	flags := os.O_RDONLY
	if create {
		flags |= os.O_CREATE
	}
	file, err := os.OpenFile(name, flags, 0o600)
	if errors.Is(err, os.ErrNotExist) && !create {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	lock, err := flock(file, syscall.LOCK_SH)
	if errors.Is(err, syscall.ENOTSUP) {
		return nil, nil
	}
	return lock, err
}

// Dir takes an exclusive lock on a directory without putting anything in it. The
// result is nil where that is not possible.
func Dir(name string) (*Lock, error) {
	file, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	lock, err := flock(file, syscall.LOCK_EX)
	if err != nil && !errors.Is(err, ErrLocked) {
		return nil, nil // some network filesystems
	}
	return lock, err
}

func flock(file *os.File, how int) (*Lock, error) {
	for {
		err := syscall.Flock(int(file.Fd()), how|syscall.LOCK_NB)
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
