package filelock

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLock(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "lock")
	held := func(want bool) {
		t.Helper()
		lock, err := Shared(name, false)
		if got := errors.Is(err, ErrLocked); got != want || (err != nil && !got) {
			t.Fatalf("held=%v, %v, want %v", got, err, want)
		}
		if err := lock.Unlock(); err != nil {
			t.Fatal(err)
		}
	}
	held(false)
	if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the file was created: %v", err)
	}
	for range 2 {
		lock, err := File(name)
		if err != nil {
			t.Fatal(err)
		}
		held(true)
		held(true)
		if _, err := File(name); !errors.Is(err, ErrLocked) || !strings.Contains(err.Error(), strconv.Itoa(os.Getpid())) {
			t.Fatalf("second lock: %v", err)
		}
		if err := errors.Join(lock.Unlock(), lock.Unlock()); err != nil {
			t.Fatal(err)
		}
		held(false)
	}

	first, err := Dir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if first == nil {
		t.Skip("directories cannot be locked here")
	}
	if _, err := Dir(dir); !errors.Is(err, ErrLocked) {
		t.Fatalf("second lock of the directory: %v", err)
	}
	if err := first.Unlock(); err != nil {
		t.Fatal(err)
	}
}

func TestShared(t *testing.T) {
	name := filepath.Join(t.TempDir(), "lock")
	if err := os.WriteFile(name, []byte("12345\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	first, err := Shared(name, true)
	if errors.Is(err, ErrLocked) {
		t.Skip("there are no shared locks here")
	}
	if err != nil {
		t.Fatal(err)
	}
	second, err := Shared(name, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, lock := range []*Lock{first, second} {
		// The id is that of a process that had the lock before.
		if _, err := File(name); !errors.Is(err, ErrShared) || !errors.Is(err, ErrLocked) || strings.Contains(err.Error(), "12345") {
			t.Fatalf("exclusive lock: %v", err)
		}
		if err := lock.Unlock(); err != nil {
			t.Fatal(err)
		}
	}
	lock, err := File(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Unlock(); err != nil {
		t.Fatal(err)
	}
}

// A command that has the lock for a moment must not keep the API from starting.
func TestShortSharedLocksDoNotDisturb(t *testing.T) {
	name := filepath.Join(t.TempDir(), "lock")
	stop := make(chan struct{})
	var looking sync.WaitGroup
	looking.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				lock, _ := Shared(name, false)
				_ = lock.Unlock()
				time.Sleep(50 * time.Microsecond)
			}
		}
	})
	defer looking.Wait()
	defer close(stop)
	for range 200 {
		lock, err := File(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := lock.Unlock(); err != nil {
			t.Fatal(err)
		}
	}
}
