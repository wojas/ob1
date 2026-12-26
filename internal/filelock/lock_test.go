package filelock

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestLock(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "lock")
	for range 2 {
		lock, err := File(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := File(name); !errors.Is(err, ErrLocked) || !strings.Contains(err.Error(), strconv.Itoa(os.Getpid())) {
			t.Fatalf("second lock: %v", err)
		}
		if err := errors.Join(lock.Unlock(), lock.Unlock()); err != nil {
			t.Fatal(err)
		}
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
