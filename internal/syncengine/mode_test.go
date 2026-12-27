//go:build unix

package syncengine

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/wojas/ob1/internal/testserver"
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
		".": 0o555, "dir": 0o555, "dir/sub": 0o555, "dir/sub/a.md": 0o444, "new": 0o555, "new/b.md": 0o444,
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

// Only the write permission of the mirror folder itself is taken away. Who else gets in is
// up to the operator.
func TestMirrorFolderKeepsOthersOut(t *testing.T) {
	for before, want := range map[os.FileMode]os.FileMode{0o750: 0o550, 0o700: 0o500, 0o775: 0o555} {
		dir := filepath.Join(t.TempDir(), "mirror")
		must(t, os.Mkdir(dir, before))
		must(t, os.Chmod(dir, before))
		h := newVisibleHarness(t, map[string]string{"dir/a.md": "a"}, func(cfg *Config) { cfg.MirrorDir = dir })
		check := func() {
			t.Helper()
			h.engine.mirrorMu.Lock()
			defer h.engine.mirrorMu.Unlock()
			if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != want {
				t.Fatalf("%v: %v %v, want %v", before, info.Mode(), err, want)
			}
		}
		check()
		h.put("new.md", "b")
		h.delete("dir/a.md")
		h.tamper("foreign.md", "x")
		h.waitForScan()
		h.waitForScan()
		check()
		h.restart()
		check()
		h.requireEqual()
	}
}

func TestDirectEditsFailAtOnce(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("file modes do not stop root")
	}
	for _, visible := range []bool{true, false} {
		t.Run(fmt.Sprintf("visible=%v", visible), func(t *testing.T) {
			h := newVisibleHarness(t, map[string]string{"a.md": "a", "dir/sub/b.md": "b", "dir/c.md": "c", "gone/d.md": "d", "seen/g.md": "g"}, func(cfg *Config) {
				cfg.ScanInterval = time.Hour
				if !visible {
					cfg.MirrorDir = ""
				}
			})
			// All kinds of changes that the engine makes itself.
			h.put("a.md", "a2")
			h.put("new/deep/e.md", "e")
			h.delete("gone/d.md")
			// The Finder keeps this folder in the mirror when its last note is gone.
			h.meddle(func() { must(t, os.WriteFile(h.file("seen/"+finderFile), nil, 0o644)) })
			h.delete("seen/g.md")
			for _, folder := range []string{"gone", "seen"} {
				if err := h.engine.DeleteFolder(h.ctx, folder); err != nil {
					t.Fatal(err)
				}
			}
			h.engine.scan()
			for _, folder := range []string{"gone", "seen"} {
				if _, err := os.Lstat(h.file(folder)); !os.IsNotExist(err) {
					t.Fatalf("%s is still in the mirror: %v", folder, err)
				}
			}
			if _, err := h.engine.Rename(h.ctx, "dir/c.md", "moved/c.md", false, anything); err != nil {
				t.Fatal(err)
			}
			h.setRemote("dir/sub/b.md", "b2")
			h.setRemote("dir/f.md", "f")
			h.sync()
			h.requireEqual()
			h.requireReadOnly()

			for name, change := range map[string]func() error{
				"write":           func() error { return os.WriteFile(h.file("a.md"), []byte("x"), 0o644) },
				"new file":        func() error { return os.WriteFile(h.file("x.md"), nil, 0o644) },
				"new file in dir": func() error { return os.WriteFile(h.file("dir/sub/x.md"), nil, 0o644) },
				"new folder":      func() error { return os.Mkdir(h.file("new/x"), 0o755) },
				"rename":          func() error { return os.Rename(h.file("a.md"), h.file("dir/a.md")) },
				"replace":         func() error { return os.Rename(h.file("dir/f.md"), h.file("dir/sub/b.md")) },
				"delete":          func() error { return os.Remove(h.file("dir/sub/b.md")) },
				"delete folder":   func() error { return os.RemoveAll(h.file("moved")) },
			} {
				if err := change(); !os.IsPermission(err) {
					t.Errorf("%s: %v", name, err)
				}
			}
			h.engine.scan()
			if status := h.engine.Status(); status.ForeignCount != 0 || status.ScanError != "" {
				t.Fatalf("status %+v", status)
			}
			h.requireEqual()
		})
	}
}

// A crash can leave folders writable, and a temporary file. Older versions left all
// folders like that.
func TestWritableFoldersAreLockedAgain(t *testing.T) {
	h := newVisibleHarness(t, map[string]string{"a.md": "a", "dir/sub/b.md": "b"}, nil)
	h.meddle(func() { must(t, os.Chmod(h.file("dir"), 0o777)) })
	h.waitForScan()
	h.waitForScan()
	h.requireReadOnly()

	h.stop()
	makeWritable(h.engine.FilesDir())
	leftover := h.file("dir/sub/.ob1-tmp-0123456789abcdef")
	must(t, os.WriteFile(leftover, []byte("half"), 0o600))
	must(t, os.Mkdir(h.file("foreign"), 0o755))
	name := filepath.Join(h.cfg.Dir, indexFileName)
	body, err := os.ReadFile(name)
	must(t, err)
	must(t, os.WriteFile(name, bytes.Replace(body, []byte(`"clean": true`), []byte(`"clean": false`), 1), 0o600))
	// Without a connection, the first scan after a crash does not come.
	h.server.SetHook(func(ev testserver.Event) testserver.Fault { return testserver.Fault{Drop: ev.Op == "init"} })
	h.start()
	for name, want := range map[string]os.FileMode{".": 0o555, "dir": 0o555, "dir/sub": 0o555, "foreign": 0o755} {
		if info, err := os.Stat(h.file(name)); err != nil || info.Mode().Perm() != want {
			t.Errorf("%s: %v, %v", name, info, err)
		}
	}
	h.server.SetHook(nil)
	h.sync()
	h.waitForScan()
	if _, err := os.Lstat(leftover); !os.IsNotExist(err) {
		t.Fatalf("the temporary file is still there: %v", err)
	}
	h.requireReadOnly()
	h.requireEqual()
}
