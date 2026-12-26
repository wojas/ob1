//go:build unix

package syncengine

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestVisibleMirrorIsReadOnly(t *testing.T) {
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	h := newVisibleHarness(t, map[string]string{"dir/sub/a.md": "a"}, nil)
	h.put("dir/sub/a.md", "a2")
	h.put("new/b.md", "b")
	h.requireEqual()
	if h.engine.FilesDir() == filepath.Join(h.cfg.Dir, filesDirName) {
		t.Fatal("the mirror is in the cache directory")
	}
	for name, want := range map[string]os.FileMode{
		".": 0o755, "dir": 0o755, "dir/sub": 0o755, "dir/sub/a.md": 0o444, "new": 0o755, "new/b.md": 0o444,
	} {
		info, err := os.Stat(h.file(name))
		if err != nil || info.Mode().Perm() != want {
			t.Fatalf("%s: %v %v, want %v", name, info.Mode(), err, want)
		}
	}
	// Nothing is wrong with the contents of this one.
	if err := os.Chmod(h.file("dir/sub/a.md"), 0o666); err != nil {
		t.Fatal(err)
	}
	h.eventually("the mode is back", func() bool {
		info, err := os.Stat(h.file("dir/sub/a.md"))
		return err == nil && info.Mode().Perm() == 0o444
	})
	if status := h.engine.Status(); status.ForeignCount != 0 {
		t.Fatalf("foreign changes %+v", status.Foreign)
	}
}
