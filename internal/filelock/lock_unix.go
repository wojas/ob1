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

// Held reports whether somebody has the lock on a file. It returns at once and does not
// create the file. The system can only tell by trying, so if nobody has the lock, this
// takes a shared one for a moment, which File waits for.
func Held(name string) (bool, error) {
	file, err := os.Open(name)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer file.Close() // also gives up the lock
	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
		switch {
		case err == nil, errors.Is(err, syscall.ENOTSUP):
			return false, nil // without support for locks, File fails too
		case errors.Is(err, syscall.EWOULDBLOCK):
			return true, nil
		case !errors.Is(err, syscall.EINTR):
			return false, err
		}
	}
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
