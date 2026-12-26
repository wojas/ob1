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
		if got, err := Held(name); err != nil || got != want {
			t.Fatalf("held=%v, %v, want %v", got, err, want)
		}
	}
	held(false)
	if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Held created the file: %v", err)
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

// A command that looks at the lock must not keep the API from starting.
func TestHeldDoesNotDisturb(t *testing.T) {
	name := filepath.Join(t.TempDir(), "lock")
	stop := make(chan struct{})
	var looking sync.WaitGroup
	looking.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				_, _ = Held(name)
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
