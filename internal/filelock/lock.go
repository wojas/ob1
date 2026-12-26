// Package filelock keeps two processes from using the same directory.
package filelock

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// ErrLocked means that another process, or another part of this one, has the lock.
var ErrLocked = errors.New("locked by another process")

// ErrShared is the ErrLocked of File if the others only have a lock of Shared.
var ErrShared = fmt.Errorf("%w that shares it", ErrLocked)

type Lock struct {
	file   *os.File
	remove bool // the existence of the file is the lock
}

// File takes an exclusive lock on a file, which it creates if needed, and writes
// the process id into it. The system releases the lock when the process ends,
// however that happens, except where lock_other.go applies. The file stays.
func File(name string) (*Lock, error) {
	lock, err := lockFile(name)
	// A process with a lock of Shared can be done in a moment.
	for attempt := 0; attempt < 5 && errors.Is(err, ErrLocked); attempt++ {
		time.Sleep(20 * time.Millisecond)
		lock, err = lockFile(name)
	}
	if errors.Is(err, ErrLocked) {
		if shared, sharedErr := Shared(name, false); sharedErr == nil {
			_ = shared.Unlock()
			return nil, ErrShared // the id in the file is an old one
		}
		if body, readErr := os.ReadFile(name); readErr == nil && len(body) != 0 {
			return nil, fmt.Errorf("%w, id %.20s", err, strings.TrimSpace(string(body)))
		}
	}
	if err != nil {
		return nil, err
	}
	// The id only helps people to find the process.
	if lock.file.Truncate(0) == nil {
		_, _ = io.WriteString(lock.file, fmt.Sprintln(os.Getpid()))
	}
	return lock, nil
}

// Unlock can be called on nil, and more than once.
func (l *Lock) Unlock() error {
	if l == nil || l.file == nil {
		return nil
	}
	err := l.file.Close()
	if l.remove {
		err = errors.Join(err, os.Remove(l.file.Name()))
	}
	l.file = nil
	return err
}
