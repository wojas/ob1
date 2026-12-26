package syncengine

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// locationTest has a vault directory with a cache in it, as `ob1 api` uses them.
type locationTest struct {
	*harness
	base  string // for other folders
	vault string
}

func newLocationTest(t *testing.T, mirror string) *locationTest {
	t.Helper()
	base := t.TempDir()
	lt := &locationTest{base: base, vault: filepath.Join(base, "vault")}
	server := newServer(t, map[string]string{"a.md": "a", "dir/b.md": "b"})
	lt.harness = &harness{t: t, server: server, cfg: testConfig(t, server)}
	lt.cfg.Dir = filepath.Join(lt.vault, ".ob1", "api-cache")
	lt.cfg.Protected = []string{lt.vault, filepath.Join(lt.vault, ".ob1")}
	lt.cfg.ScanInterval = 20 * time.Millisecond
	lt.mkdir("vault/.ob1/api-cache")
	lt.write("vault/note.md", "of the owner")
	if mirror != "" {
		lt.cfg.MirrorDir = lt.path(mirror)
	}
	return lt
}

func (lt *locationTest) path(name string) string { return filepath.Join(lt.base, name) }

func (lt *locationTest) mkdir(name string) {
	lt.t.Helper()
	if err := os.MkdirAll(lt.path(name), 0o755); err != nil {
		lt.t.Fatal(err)
	}
}

func (lt *locationTest) write(name string, body string) {
	lt.t.Helper()
	lt.mkdir(filepath.Dir(name))
	if err := os.WriteFile(lt.path(name), []byte(body), 0o644); err != nil {
		lt.t.Fatal(err)
	}
}

func (lt *locationTest) move(from string, to string) {
	lt.t.Helper()
	if err := os.Rename(lt.path(from), lt.path(to)); err != nil {
		lt.t.Fatal(err)
	}
}

// tree describes every file below base.
func (lt *locationTest) tree() string {
	lt.t.Helper()
	var out strings.Builder
	err := filepath.WalkDir(lt.base, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		body := ""
		if entry.Type().IsRegular() {
			raw, err := os.ReadFile(name)
			if err != nil {
				return err
			}
			body = string(raw)
		}
		fmt.Fprintf(&out, "%s %s %q\n", name, entry.Type(), body)
		return nil
	})
	if err != nil {
		lt.t.Fatal(err)
	}
	return out.String()
}

// requireRefused checks that the engine does not start and changes nothing.
func (lt *locationTest) requireRefused(want string) {
	lt.t.Helper()
	before := lt.tree()
	engine := New(lt.cfg)
	err := engine.Start(lt.t.Context())
	if err == nil {
		_ = engine.Close()
		lt.t.Fatalf("a mirror in %q was accepted", lt.cfg.MirrorDir)
	}
	if !strings.Contains(err.Error(), want) {
		lt.t.Fatalf("mirror in %q: %v\nwant %q", lt.cfg.MirrorDir, err, want)
	}
	if after := lt.tree(); after != before {
		lt.t.Fatalf("files before:\n%s\nafter:\n%s", before, after)
	}
}

func (lt *locationTest) run() {
	lt.t.Helper()
	lt.start()
	lt.sync()
	lt.waitForScan()
	lt.requireEqual()
	lt.stop()
}

func TestMirrorFoldersThatAreRefused(t *testing.T) {
	for _, tc := range []struct {
		name, dir, want string
		prepare         func(lt *locationTest)
	}{
		{name: "vault", dir: "vault", want: "is the same as"},
		{name: "in the vault", dir: "vault/mirror", want: "inside it"},
		{name: "deeper in the vault", dir: "vault/x/mirror", want: "inside it", prepare: func(lt *locationTest) { lt.mkdir("vault/x") }},
		{name: "around the vault", dir: ".", want: "contains"},
		{name: "root", dir: "/", want: "contains"},
		{name: "state directory", dir: "vault/.ob1", want: ".ob1 folder"},
		{name: "in the state directory", dir: "vault/.ob1/mirror", want: ".ob1 folder"},
		{name: "in another state directory", dir: "other/.ob1/x", want: ".ob1 folder", prepare: func(lt *locationTest) { lt.mkdir("other/.ob1") }},
		{name: "link", dir: "link", want: "symbolic link", prepare: func(lt *locationTest) {
			lt.mkdir("empty")
			lt.link("empty", "link")
		}},
		{name: "link with a slash", dir: "link/", want: "symbolic link", prepare: func(lt *locationTest) {
			lt.mkdir("empty")
			lt.link("empty", "link")
		}},
		{name: "through a link into the vault", dir: "link/mirror", want: "inside it", prepare: func(lt *locationTest) { lt.link("vault", "link") }},
		{name: "through a moved state directory", dir: "state/mirror", want: "inside it", prepare: func(lt *locationTest) {
			lt.move("vault/.ob1", "state")
			lt.link("state", "vault/.ob1")
		}},
		{name: "file", dir: "file", want: "not a folder", prepare: func(lt *locationTest) { lt.write("file", "x") }},
		{name: "missing parent", dir: "x/mirror", want: "does not exist"},
		{name: "own files", dir: "notes", want: "is not empty", prepare: func(lt *locationTest) { lt.write("notes/mine.md", "x") }},
		{name: "hidden file", dir: "notes", want: "is not empty", prepare: func(lt *locationTest) { lt.write("notes/.git", "x") }},
		{name: "folder without files", dir: "notes", want: "is not empty", prepare: func(lt *locationTest) { lt.mkdir("notes/x") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lt := newLocationTest(t, "")
			if tc.prepare != nil {
				tc.prepare(lt)
			}
			lt.cfg.MirrorDir = lt.base + "/" + tc.dir
			if tc.dir == "/" {
				lt.cfg.MirrorDir = tc.dir
			}
			lt.requireRefused(tc.want)
			if tc.name == "folder without files" {
				return
			}
			// The confirmation of a move allows none of this.
			lt.cfg.MirrorMoved = true
			if tc.want == "is not empty" {
				tc.want = "added or changed"
			}
			lt.requireRefused(tc.want)
		})
	}
}

func (lt *locationTest) link(target string, name string) {
	lt.t.Helper()
	if err := os.Symlink(lt.path(target), lt.path(name)); err != nil {
		lt.t.Fatal(err)
	}
}

// On a filesystem that ignores letter case, one folder has several names.
func TestMirrorFolderUnderAnotherName(t *testing.T) {
	lt := newLocationTest(t, "VAULT/mirror")
	if _, err := os.Stat(lt.path("VAULT")); err != nil {
		t.Skipf("names are case-sensitive on %s", runtime.GOOS)
	}
	lt.requireRefused("inside it")
	lt.cfg.MirrorDir = lt.path("mirror")
	lt.run()
	lt.cfg.MirrorDir = lt.path("MIRROR")
	lt.run()
}

func TestMirrorInAnEmptyFolder(t *testing.T) {
	for _, exists := range []bool{false, true} {
		lt := newLocationTest(t, "mirror")
		if exists {
			lt.mkdir("mirror")
		}
		lt.run()
		// It is known now. Files that were added in the meantime are kept aside.
		lt.write("mirror/mine.md", "x")
		lt.run()
		lt.requireRejected(map[string]string{"mine.md": "x"})

		// Another cache directory must not take it over.
		other := newLocationTest(t, "")
		other.cfg.MirrorDir = lt.cfg.MirrorDir
		other.requireRefused("is not empty")
		other.cfg.MirrorMoved = true
		other.requireRefused("added or changed")
	}
}

// An empty vault leaves the folder empty, but it is in use.
func TestMirrorFolderIsUsedOnce(t *testing.T) {
	lt := newLocationTest(t, "mirror")
	empty := newServer(t, nil)
	lt.server = empty
	lt.cfg.Vault = empty.VaultState("d")
	lt.start()
	lt.sync()
	other := newLocationTest(t, "")
	other.cfg.MirrorDir = lt.cfg.MirrorDir
	other.requireRefused("another `ob1 api` uses the mirror folder")
}

func TestMovingTheMirror(t *testing.T) {
	const inside = "vault/.ob1/api-cache/files"
	lt := newLocationTest(t, "")
	lt.run()
	pulls := lt.countOps("pull")
	goTo := func(dir string, moved bool) {
		lt.cfg.MirrorDir, lt.cfg.MirrorMoved = "", moved
		if dir != "" {
			lt.cfg.MirrorDir = lt.path(dir)
		}
	}
	unchanged := func(step string) {
		t.Helper()
		if got := pulls(); got != 0 {
			t.Fatalf("%s: %d downloads", step, got)
		}
		if _, err := os.Stat(filepath.Join(lt.cfg.Dir, rejectedDirName)); !os.IsNotExist(err) {
			t.Fatalf("%s: files were rejected: %q", step, lt.rejected())
		}
	}

	// Out of the cache directory.
	goTo("m1", false)
	lt.requireRefused("--mirror-moved")
	lt.move(inside, "m1")
	lt.requireRefused("--mirror-moved")
	goTo("m1", true)
	lt.write("m1/mine.md", "x")
	lt.requireRefused(`"mine.md" was added or changed`)
	lt.move("m1/mine.md", "mine.md")
	lt.write("m1/.DS_Store", "x") // from moving it with the Finder
	lt.start()
	lt.sync()
	lt.stop()
	if err := os.Remove(lt.path("m1/.DS_Store")); err != nil {
		t.Fatal(err)
	}
	lt.run()
	if info, err := os.Stat(lt.path("m1/dir/b.md")); err != nil || info.Mode().Perm() != 0o444 {
		t.Fatalf("mode of a file that was moved: %v, %v", info, err)
	}
	unchanged("moved out")
	goTo("m1", false)
	lt.run()

	// To another folder.
	lt.move("m1", "m2")
	goTo("m2", false)
	lt.requireRefused("start with the same --mirror as before")
	goTo("m2", true)
	lt.run()
	lt.run() // the flag can stay
	unchanged("moved to another folder")

	// Back.
	goTo("", false)
	lt.requireRefused("the mirror of this vault is in")
	lt.move("m2", inside)
	goTo("", true)
	lt.run()
	goTo("", false)
	lt.run()
	unchanged("moved back")

	// Starting again in an empty folder.
	goTo("m3", true)
	lt.run()
	if pulls() != 2 {
		t.Fatalf("%d downloads", pulls())
	}
	if _, err := os.Stat(lt.path(inside + "/a.md")); err != nil {
		t.Fatalf("the old mirror is gone: %v", err)
	}
}

func TestMirrorOfAnotherVault(t *testing.T) {
	lt := newLocationTest(t, "mirror")
	lt.run()
	lt.cfg.Vault.VaultID = "another"
	lt.requireRefused("mirror of another vault")
	lt.cfg.MirrorMoved = true
	lt.requireRefused("mirror of another vault")
}
