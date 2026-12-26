package syncengine

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/wojas/ob1/internal/testserver"
)

// newVisibleHarness has a mirror outside of the cache directory.
func newVisibleHarness(t *testing.T, files map[string]string, configure func(*Config)) *harness {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "mirror")
	h := newHarness(t, files, func(cfg *Config) {
		cfg.MirrorDir = dir
		cfg.ScanInterval = 20 * time.Millisecond
		if configure != nil {
			configure(cfg)
		}
	})
	h.eventually("the first scan", func() bool { return !h.engine.Status().LastScan.IsZero() })
	return h
}

func (h *harness) waitForScan() {
	h.t.Helper()
	before := time.Now()
	h.eventually("a scan", func() bool { return h.engine.Status().LastScan.After(before) })
}

func (h *harness) file(path string) string {
	return filepath.Join(h.engine.FilesDir(), filepath.FromSlash(path))
}

// makeWritable is chmod -R u+rwx for the folders in dir, which agents can do, and which
// is needed to delete a mirror.
func makeWritable(dir string) {
	_ = filepath.WalkDir(dir, func(name string, entry fs.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			if info, err := entry.Info(); err == nil && info.Mode().Perm()&0o700 != 0o700 {
				_ = os.Chmod(name, info.Mode().Perm()|0o700)
			}
		}
		return nil
	})
}

// meddle calls change with all folders of the mirror writable, and with the engine kept
// from making them read-only again.
func (h *harness) meddle(change func()) {
	h.engine.mirrorMu.Lock()
	defer h.engine.mirrorMu.Unlock()
	makeWritable(h.engine.FilesDir())
	change()
}

// tamper replaces a file as an editor does, after making the folders writable.
func (h *harness) tamper(path string, body string) {
	h.t.Helper()
	h.meddle(func() { h.replace(path, body) })
}

func (h *harness) replace(path string, body string) {
	h.t.Helper()
	name := h.file(path)
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(name+".new", []byte(body), 0o644); err != nil {
		h.t.Fatal(err)
	}
	if err := os.Rename(name+".new", name); err != nil {
		h.t.Fatal(err)
	}
}

// rejected returns the contents of all files that were moved aside, by path.
func (h *harness) rejected() map[string][]string {
	h.t.Helper()
	out := make(map[string][]string)
	root := filepath.Join(h.cfg.Dir, rejectedDirName)
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(root, name)
		_, path, _ := strings.Cut(filepath.ToSlash(rel), "/")
		body := ""
		if entry.Type().IsRegular() {
			raw, err := os.ReadFile(name)
			if err != nil {
				return err
			}
			body = string(raw)
		} else {
			body, _ = os.Readlink(name)
		}
		out[path] = append(out[path], body)
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		h.t.Fatal(err)
	}
	return out
}

func (h *harness) requireRejected(want map[string]string) {
	h.t.Helper()
	got := h.rejected()
	flat := make(map[string]string)
	for path, bodies := range got {
		flat[path] = strings.Join(bodies, "|")
	}
	if fmt.Sprint(flat) != fmt.Sprint(want) {
		h.t.Fatalf("rejected files %q, want %q", flat, want)
	}
}

func (h *harness) kinds() map[string]ForeignKind {
	out := make(map[string]ForeignKind)
	for _, change := range h.engine.Status().Foreign {
		out[change.Path] = change.Kind
	}
	return out
}

func TestForeignChangesAreMovedAsideAndUndone(t *testing.T) {
	files := map[string]string{"a.md": "a", "dir/b.md": "b", "dir/c.md": "c", "dir2/d.md": "d", "e.md": "e"}
	meddle := func(h *harness) {
		h.replace("a.md", "A") // the same size
		h.replace("dir/b.md", "changed")
		h.replace("dir/new.md", "added")
		h.replace("folder/x/y.md", "in a folder")
		h.replace(".hidden", "hidden")
		h.replace("dir/.DS_Store", "Finder")
		h.replace("dir/.ob1-tmp-0123456789abcdef", "a leftover")
		h.replace(".ob1-tmp-mine", "not a leftover")
		for _, err := range []error{
			os.Remove(h.file("dir/c.md")),
			os.RemoveAll(h.file("dir2")),
			os.Symlink("dir", h.file("dir2")),
			os.Remove(h.file("e.md")),
			os.MkdirAll(h.file("e.md/inside"), 0o755),
			os.WriteFile(h.file("e.md/inside/f.md"), []byte("f"), 0o644),
			os.MkdirAll(h.file("empty/folder"), 0o755),
		} {
			if err != nil {
				h.t.Fatal(err)
			}
		}
	}
	damage := func(h *harness) { h.meddle(func() { meddle(h) }) }
	check := func(h *harness) {
		t := h.t
		t.Helper()
		h.eventually("all is found", func() bool { return h.engine.Status().ForeignCount >= 10 })
		h.sync()
		h.meddle(func() { must(t, os.Remove(h.file("dir/.DS_Store"))) })
		h.requireEqual()
		h.requireRejected(map[string]string{
			"a.md": "A", "dir/b.md": "changed", "dir/new.md": "added", "folder/x/y.md": "in a folder", ".hidden": "hidden",
			".ob1-tmp-mine": "not a leftover", "dir2": "dir", "e.md/inside/f.md": "f",
		})
		want := map[string]ForeignKind{
			"a.md": ForeignChanged, "dir/b.md": ForeignChanged, "dir/new.md": ForeignAdded, "folder": ForeignAdded,
			".hidden": ForeignAdded, ".ob1-tmp-mine": ForeignAdded, "dir2": ForeignAdded, "dir2/d.md": ForeignRemoved,
			"dir/c.md": ForeignRemoved, "e.md": ForeignChanged,
		}
		if got := h.kinds(); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("changes %v\nwant %v", got, want)
		}
		for _, change := range h.engine.Status().Foreign {
			if _, err := os.Lstat(change.KeptAs); (change.Kind != ForeignRemoved) != (err == nil) {
				t.Fatalf("%+v: %v", change, err)
			}
		}
		if len(h.server.Contents()) != len(files)+2 { // the folders
			t.Fatalf("something was uploaded: %v", h.server.Contents())
		}
	}

	for _, crossDevice := range []bool{false, true} {
		t.Run(fmt.Sprintf("running, other filesystem=%v", crossDevice), func(t *testing.T) {
			h := newVisibleHarness(t, files, func(cfg *Config) { cfg.ScanInterval = 200 * time.Millisecond })
			if crossDevice {
				h.engine.mirrorMu.Lock()
				h.engine.mirror.rename = func(string, string) error { return syscall.EXDEV }
				h.engine.mirrorMu.Unlock()
			}
			h.waitForScan()
			damage(h)
			check(h)
		})
	}
	t.Run("not running", func(t *testing.T) {
		h := newVisibleHarness(t, files, nil)
		h.stop()
		damage(h)
		// Also without a connection.
		h.server.SetHook(func(ev testserver.Event) testserver.Fault { return testserver.Fault{Drop: ev.Op == "init"} })
		h.start()
		h.requireRejectedOffline()
		h.server.SetHook(nil)
		// Files that are missing at the start are just downloaded again.
		h.engine.mu.Lock()
		h.engine.foreignCount += 2
		h.engine.foreign = append(h.engine.foreign, ForeignChange{Path: "dir/c.md", Kind: ForeignRemoved}, ForeignChange{Path: "dir2/d.md", Kind: ForeignRemoved})
		h.engine.mu.Unlock()
		check(h)
	})
}

func (h *harness) requireRejectedOffline() {
	h.t.Helper()
	if got := h.rejected(); got["a.md"] == nil || got["folder/x/y.md"] == nil {
		h.t.Fatalf("rejected right after the start: %q", got)
	}
	if _, err := os.Lstat(h.file("a.md")); !os.IsNotExist(err) {
		h.t.Fatalf("the changed file is still in the mirror: %v", err)
	}
}

// A foreign file must also survive if the engine writes to that name, or removes
// it, before a scan has found it.
func TestForeignChangesBetweenScans(t *testing.T) {
	h := newVisibleHarness(t, map[string]string{"edit.md": "1", "delete.md": "1", "dir/x.md": "1", "api.md": "1", "read.md": "1"}, func(cfg *Config) {
		cfg.ScanInterval = time.Hour
	})
	h.tamper("edit.md", "agent 1")
	h.tamper("delete.md", "agent 2")
	h.tamper("api.md", "agent 3")
	h.tamper("created.md", "agent 4")
	h.tamper("place", "agent 5")
	h.tamper("same.md", "same")
	h.tamper("read.md", "agent 6")
	h.tamper("swap.md/inside.md", "agent 7")
	h.setRemote("edit.md", "2")
	if err := h.server.DeleteFile("delete.md"); err != nil {
		t.Fatal(err)
	}
	h.put("api.md", "2")
	h.setRemote("created.md", "2")
	h.setRemote("place/file.md", "2")
	h.setRemote("same.md", "same")
	h.setRemote("swap.md", "2")
	if _, err := h.engine.Read("read.md"); err == nil {
		t.Fatal("a changed file was read")
	}
	h.sync()
	h.requireEqual()
	h.requireRejected(map[string]string{
		"edit.md": "agent 1", "delete.md": "agent 2", "api.md": "agent 3", "created.md": "agent 4",
		"place": "agent 5", "read.md": "agent 6", "swap.md/inside.md": "agent 7",
	})
	if got := h.engine.Status().ForeignCount; got != 7 {
		t.Fatalf("%d foreign changes: %+v", got, h.engine.Status().Foreign)
	}
	h.restart()
	if got := h.engine.Status(); got.ForeignCount != 7 || len(got.Foreign) != 7 {
		t.Fatalf("after a restart: %+v", got)
	}
}

// Whatever comes to be at the path of the mirror while the engine runs is not
// touched, and neither is the mirror, until that is back.
func TestReplacedMirrorFolder(t *testing.T) {
	// The mirror is in base/data/mirror. The result puts it back.
	replace := map[string]func(t *testing.T, base string) func(){
		"removed": func(t *testing.T, base string) func() {
			must(t, os.Rename(base+"/data/mirror", base+"/away"))
			return func() { must(t, os.Rename(base+"/away", base+"/data/mirror")) }
		},
		"swapped": func(t *testing.T, base string) func() {
			must(t, os.Rename(base+"/data/mirror", base+"/away"))
			must(t, os.Rename(base+"/own/mirror", base+"/data/mirror"))
			return func() {
				must(t, os.Rename(base+"/data/mirror", base+"/own/mirror"))
				must(t, os.Rename(base+"/away", base+"/data/mirror"))
			}
		},
		"empty": func(t *testing.T, base string) func() {
			must(t, os.Rename(base+"/data/mirror", base+"/away"))
			must(t, os.Mkdir(base+"/data/mirror", 0o755))
			return func() {
				must(t, os.Remove(base+"/data/mirror")) // fails if there is something in it
				must(t, os.Rename(base+"/away", base+"/data/mirror"))
			}
		},
		"link": func(t *testing.T, base string) func() {
			must(t, os.Rename(base+"/data/mirror", base+"/away"))
			must(t, os.Symlink(base+"/own/mirror", base+"/data/mirror"))
			return func() {
				must(t, os.Remove(base+"/data/mirror"))
				must(t, os.Rename(base+"/away", base+"/data/mirror"))
			}
		},
		"link instead of the parent folder": func(t *testing.T, base string) func() {
			must(t, os.Rename(base+"/data", base+"/away"))
			must(t, os.Symlink("own", base+"/data"))
			return func() {
				must(t, os.Remove(base+"/data"))
				must(t, os.Rename(base+"/away", base+"/data"))
			}
		},
	}
	for name, replace := range replace {
		t.Run(name, func(t *testing.T) {
			lt := newLocationTest(t, "data/mirror")
			lt.mkdir("data")
			lt.write("own/mirror/thesis.md", "mine")
			lt.write("own/mirror/Photos/1.jpg", "photo")
			lt.write("own/mirror/a.md", "my own a")
			lt.mkdir("own/mirror/New project/src")
			lt.start()
			lt.sync()
			lt.waitForScan()
			lt.engine.mirrorMu.Lock() // so that the engine does not see half of it
			makeWritable(lt.engine.FilesDir())
			putBack := replace(t, lt.base)
			lt.engine.mirrorMu.Unlock()
			before := lt.tree("vault")

			pulls := lt.countOps("pull")
			lt.setRemote("a.md", "a2")
			lt.setRemote("new.md", "new")
			must(t, lt.server.DeleteFile("dir/b.md"))
			lt.put2("api.md", "stored")
			lt.waitForScan()
			lt.sync()
			lt.waitForScan()
			status := lt.engine.Status()
			if status.State != StateMirrorError || !strings.Contains(status.MirrorError, "mirror folder") || status.ScanError == "" || status.ForeignCount != 0 || pulls() != 0 {
				t.Fatalf("%d downloads, status %+v", pulls(), status)
			}
			if after := lt.tree("vault"); after != before {
				t.Fatalf("files before:\n%s\nafter:\n%s", before, after)
			}

			lt.engine.mirrorMu.Lock()
			putBack()
			lt.engine.mirrorMu.Unlock()
			lt.eventually("it goes on", func() bool { return lt.diff() == "" && lt.engine.Status().State == StateLive })
			if pulls() != 3 {
				t.Fatalf("%d downloads", pulls())
			}
			lt.requireRejected(map[string]string{})
		})
	}

	t.Run("the parent folder is moved, with a link to it", func(t *testing.T) {
		lt := newLocationTest(t, "data/mirror")
		lt.mkdir("data")
		lt.start()
		lt.sync()
		lt.engine.mirrorMu.Lock()
		lt.move("data", "data2")
		lt.link("data2", "data")
		lt.engine.mirrorMu.Unlock()
		lt.setRemote("a.md", "a2")
		lt.eventually("it goes on", func() bool { return lt.diff() == "" })
	})

	t.Run("in the cache directory", func(t *testing.T) {
		lt := newLocationTest(t, "")
		lt.start()
		lt.sync()
		lt.meddle(func() { must(t, os.RemoveAll(lt.engine.FilesDir())) })
		lt.eventually("the files are back", func() bool { return lt.diff() == "" })
	})
}

// After a crash the index does not know the last downloads. They are not foreign,
// and do not have to be downloaded again.
func TestMirrorAfterACrash(t *testing.T) {
	for _, visible := range []bool{false, true} {
		t.Run(fmt.Sprintf("visible=%v", visible), func(t *testing.T) {
			h := newVisibleHarness(t, map[string]string{"a.md": "a", "b.md": "b", "gone.md": "x"}, func(cfg *Config) {
				cfg.IndexInterval = time.Hour
				if !visible {
					cfg.MirrorDir = ""
				}
			})
			h.stop()
			h.start()
			index, err := os.ReadFile(filepath.Join(h.cfg.Dir, indexFileName))
			if err != nil {
				t.Fatal(err)
			}
			h.sync()
			h.setRemote("a.md", "a2")
			h.setRemote("dir/new.md", "new")
			h.sync()
			h.stop()
			if err := os.WriteFile(filepath.Join(h.cfg.Dir, indexFileName), index, 0o600); err != nil {
				t.Fatal(err)
			}
			h.tamper("b.md", "agent")
			h.tamper("foreign.md", "agent")

			pulls := h.countOps("pull")
			h.start()
			h.sync()
			h.waitForScan()
			h.sync()
			h.requireEqual()
			if got := pulls(); got != 1 {
				t.Fatalf("%d downloads, want one for the changed file", got)
			}
			h.requireRejected(map[string]string{"b.md": "agent", "foreign.md": "agent"})
		})
	}
}

func TestCorruptIndexKeepsTheMirror(t *testing.T) {
	h := newVisibleHarness(t, map[string]string{"a.md": "a", "dir/b.md": "b"}, nil)
	h.stop()
	if err := os.WriteFile(filepath.Join(h.cfg.Dir, indexFileName), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	pulls := h.countOps("pull")
	h.start()
	h.sync()
	h.waitForScan()
	h.requireEqual()
	if got := pulls(); got != 0 {
		t.Fatalf("%d downloads", got)
	}
	h.requireRejected(map[string]string{})
}

// Somebody can put back a file that was removed.
func TestScanTakesOverTheCurrentVersion(t *testing.T) {
	h := newVisibleHarness(t, map[string]string{"dir/a.md": "a", "b.md": "b"}, func(cfg *Config) {
		cfg.ScanInterval, cfg.FileRetryMin, cfg.FileRetryMax = time.Hour, time.Hour, time.Hour
	})
	h.server.SetHook(func(ev testserver.Event) (fault testserver.Fault) {
		if ev.Op == "pull" {
			fault.Reply = `{"err":"boom"}`
		}
		return fault
	})
	h.meddle(func() {
		must(t, os.Remove(h.file("dir/a.md")))
		must(t, os.Remove(h.file("b.md")))
	})
	h.engine.scan()
	if got := h.engine.Status().ForeignCount; got != 2 {
		t.Fatalf("%d foreign changes", got)
	}
	h.eventually("both are missing", func() bool { return h.engine.Status().Unavailable.Count == 2 })
	h.tamper("dir/a.md", "a")
	h.tamper("b.md", "other")
	h.engine.scan()
	h.server.SetHook(nil)
	if h.read("dir/a.md") != "a" {
		t.Fatal("the file was not taken over")
	}
	h.requireRejected(map[string]string{"b.md": "other"})
	if info, err := os.Stat(h.file("dir/a.md")); err != nil || info.Mode().Perm() != 0o444 {
		t.Fatalf("mode: %v, %v", info, err)
	}
}

// Moving to another filesystem means copying and deleting.
func TestMoveAsideToAnotherFilesystem(t *testing.T) {
	h := newVisibleHarness(t, map[string]string{"a.md": "a"}, func(cfg *Config) { cfg.ScanInterval = time.Hour })
	h.engine.mirrorMu.Lock()
	h.engine.mirror.rename = func(string, string) error { return syscall.EXDEV }
	h.engine.mirrorMu.Unlock()
	at := time.Date(2020, 1, 2, 3, 4, 5, 6000, time.UTC)
	modes := map[string]os.FileMode{"run.sh": 0o755, "secret": 0o400, "tree": 0o750, "tree/deep": 0o500, "tree/deep/x": 0o711}
	for _, name := range []string{"run.sh", "secret", "tree/deep/x", "special/file"} {
		h.tamper(name, name)
	}
	must(t, os.Symlink("nowhere", h.file("tree/link")))
	must(t, os.Chmod(h.file("special"), 0o750))
	for _, name := range []string{"tree/deep/x", "tree/deep", "tree", "run.sh", "secret"} {
		must(t, os.Chtimes(h.file(name), at, at))
		must(t, os.Chmod(h.file(name), modes[name]))
	}
	makeFIFO(t, h.file("pipe"))
	makeFIFO(t, h.file("special/pipe"))

	for range 2 {
		h.engine.scan()
		status := h.engine.Status()
		if !strings.Contains(status.ScanError, "special file") {
			t.Fatalf("scan error %q", status.ScanError)
		}
	}
	kept := make(map[string]string)
	for _, change := range h.engine.Status().Foreign {
		kept[change.Path] = change.KeptAs
	}
	if len(kept) != 3 {
		t.Fatalf("moved aside: %v", kept)
	}
	for name, mode := range modes {
		copied := kept[name]
		if inside, ok := strings.CutPrefix(name, "tree"); ok {
			copied = kept["tree"] + inside
		}
		info, err := os.Stat(copied)
		if err != nil || info.Mode().Perm() != mode || !info.ModTime().Equal(at) {
			t.Errorf("%s: %v, %v", name, info, err)
		}
		if _, err := os.Lstat(h.file(name)); !os.IsNotExist(err) {
			t.Errorf("%s is still there: %v", name, err)
		}
	}
	if link, err := os.Readlink(kept["tree"] + "/link"); err != nil || link != "nowhere" {
		t.Errorf("link %q, %v", link, err)
	}
	for _, name := range []string{"pipe", "special/pipe"} {
		if info, err := os.Lstat(h.file(name)); err != nil || info.Mode().Type() != fs.ModeNamedPipe {
			t.Errorf("%s: %v, %v", name, info, err)
		}
	}
	if info, err := os.Stat(h.file("special")); err != nil || info.Mode().Perm() != 0o750 {
		t.Errorf("special: %v, %v", info, err)
	}
	if body, err := os.ReadFile(h.file("special/file")); err != nil || string(body) != "special/file" {
		t.Errorf("file next to a special file: %q, %v", body, err)
	}
	// Failed attempts leave nothing behind.
	if stamps, err := os.ReadDir(filepath.Join(h.cfg.Dir, rejectedDirName)); err != nil || len(stamps) != 1 {
		t.Errorf("%d folders for rejected files, %v", len(stamps), err)
	}
	must(t, os.Chmod(kept["tree"]+"/deep", 0o700)) // so that the test can clean up
}

func TestFailedMoveAsideKeepsTheFile(t *testing.T) {
	h := newVisibleHarness(t, map[string]string{"a.md": "a"}, nil)
	h.engine.mirrorMu.Lock()
	h.engine.mirror.rename = func(string, string) error { return syscall.ENOSPC }
	h.engine.mirrorMu.Unlock()
	h.tamper("a.md", "agent")
	h.setRemote("a.md", "a2")
	h.eventually("the problem is reported", func() bool { return h.engine.Status().ScanError != "" })
	h.eventually("the note is unavailable", func() bool { return h.engine.Status().Unavailable.Count == 1 })
	if body, err := os.ReadFile(h.file("a.md")); err != nil || string(body) != "agent" {
		t.Fatalf("the foreign file has %q, %v", body, err)
	}
	h.engine.mirrorMu.Lock()
	h.engine.mirror.rename = os.Rename
	h.engine.mirrorMu.Unlock()
	h.eventually("it is repaired", func() bool { return h.diff() == "" })
	if got := h.rejected(); !slices.Contains(got["a.md"], "agent") {
		t.Fatalf("rejected %q", got)
	}
}

func TestRecentForeignChanges(t *testing.T) {
	e := &Engine{state: newState(NameRules{})}
	now := time.Now()
	note := func(n int, age time.Duration) {
		for range n {
			e.noteForeign(ForeignChange{Path: "a.md", At: now.Add(-age)})
		}
	}
	check := func(recent int, kept int, total int) {
		t.Helper()
		status := e.Status()
		if e.RecentForeign() != recent || status.ForeignDay != recent || len(e.foreign) != kept || status.ForeignCount != total || len(status.Foreign) != min(kept, maxForeign) {
			t.Fatalf("%d recent, %d kept, status %+v", e.RecentForeign(), len(e.foreign), status)
		}
	}
	note(30, 25*time.Hour)
	check(0, maxForeign, 30)
	note(50, 23*time.Hour)
	check(50, 50, 80)
	note(2*maxRecentForeign, time.Minute)
	check(maxRecentForeign, maxRecentForeign, 80+2*maxRecentForeign)
}

// requireReadOnly checks the modes of everything in the mirror.
func (h *harness) requireReadOnly() {
	h.t.Helper()
	if !locksFolders {
		return
	}
	h.engine.mirrorMu.Lock()
	defer h.engine.mirrorMu.Unlock()
	must(h.t, filepath.WalkDir(h.engine.FilesDir(), func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		want := h.engine.mirror.filePerm()
		if entry.IsDir() {
			want = h.engine.mirror.dirPerm()
		}
		if info.Mode().Perm() != want {
			h.t.Errorf("%s has mode %v, want %v", name, info.Mode(), want)
		}
		return nil
	}))
}
