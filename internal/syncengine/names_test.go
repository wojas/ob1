package syncengine

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestProbeNameRules(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	rules, err := probeNameRules(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "x"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "X")); (err == nil) != rules.FoldsCase {
		t.Fatalf("rules %+v, but X: %v", rules, err)
	}
	must(t, os.WriteFile(filepath.Join(dir, "\u00e9"), nil, 0o600))
	if exact, err := (NameRules{}).onDisk(root, "\u00e9"); err != nil || rules.FoldsUnicode && exact == rules.AltersUnicode {
		t.Fatalf("rules %+v, but the exact name is there: %v, %v", rules, exact, err)
	}
	must(t, os.Remove(filepath.Join(dir, "\u00e9")))
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("the probe left files: %v, %v", entries, err)
	}

	both := NameRules{FoldsCase: true, FoldsUnicode: true}
	if both.key("Caf\u00c9/A") != both.key("cafe\u0301/a") || (NameRules{FoldsCase: true}).key("\u00e9") == (NameRules{FoldsCase: true}).key("e\u0301") {
		t.Fatal("wrong keys")
	}
}

func TestCheckPath(t *testing.T) {
	for path, want := range map[string]error{
		"a.md": nil, ".obsidian/app.json": nil, "a/b c/\u00e9.md": nil,
		"/a": ErrPathSyntax, "a\\b": ErrPathSyntax, "a\x00": ErrPathSyntax,
		"": ErrPathSegment, "a//b": ErrPathSegment, "../a": ErrPathSegment, "a/.": ErrPathSegment, "a/": ErrPathSegment,
		".ob1/vault.json": ErrPathState, "a/.OB1": ErrPathState,
	} {
		if got := CheckPath(path); got != want {
			t.Errorf("CheckPath(%q) = %v, want %v", path, got, want)
		}
	}
}

const nfcName, nfdName = "caf\u00e9.md", "cafe\u0301.md"

// skipExactNames skips a test on a filesystem that tells the two names of a pair apart.
func (h *harness) skipExactNames(pairs ...[2]string) {
	h.t.Helper()
	rules := h.engine.mirror.rules
	for _, pair := range pairs {
		if rules.key(pair[0]) != rules.key(pair[1]) {
			h.t.Skipf("the filesystem distinguishes %+q from %+q", pair[0], pair[1])
		}
	}
}

// requireNames checks the names of all files and folders in the mirror.
func (h *harness) requireNames(want ...string) {
	h.t.Helper()
	h.engine.mirrorMu.Lock()
	defer h.engine.mirrorMu.Unlock()
	var got []string
	must(h.t, filepath.WalkDir(h.engine.FilesDir(), func(name string, _ fs.DirEntry, err error) error {
		if rel, _ := filepath.Rel(h.engine.FilesDir(), name); rel != "." {
			got = append(got, filepath.ToSlash(rel))
		}
		return err
	}))
	slices.Sort(want)
	if !slices.EqualFunc(got, want, h.engine.mirror.rules.sameName) {
		h.t.Fatalf("names on disk %+q, want %+q", got, want)
	}
}

// A new spelling of a name does not make a file foreign, and needs no download.
func TestScanCorrectsNames(t *testing.T) {
	for name, tc := range map[string]struct {
		renames [][2]string // in this order; the names are those on disk
		files   []string    // of the vault
		names   []string    // on disk, apart from the files
	}{
		"file":            {[][2]string{{"Note.md", "note.md"}}, []string{"Note.md"}, nil},
		"file in Unicode": {[][2]string{{nfcName, nfdName}}, []string{nfcName}, nil},
		"decomposed file": {[][2]string{{nfdName, nfcName}}, []string{nfdName}, nil},
		"folder":          {[][2]string{{"Dir", "dIR"}}, []string{"Dir/a.md", "Dir/b.md"}, []string{"Dir"}},
		"all levels": {
			[][2]string{{"Dir/Sub/a.md", "Dir/Sub/A.md"}, {"Dir/Sub", "Dir/sub"}, {"Dir", "dir"}},
			[]string{"Dir/Sub/a.md", "Dir/z.md"}, []string{"Dir", "Dir/Sub"},
		},
		"folder in Unicode": {[][2]string{{"caf\u00e9", "cafe\u0301"}}, []string{"caf\u00e9/a.md"}, []string{"caf\u00e9"}},
	} {
		for _, stopped := range []bool{false, true} {
			for _, update := range []bool{false, true} {
				t.Run(name+map[bool]string{true: ", stopped"}[stopped]+map[bool]string{true: ", update"}[update], func(t *testing.T) {
					contents := make(map[string]string)
					for _, path := range tc.files {
						contents[path] = "text of " + path
					}
					h := newVisibleHarness(t, contents, func(cfg *Config) { cfg.ScanInterval = time.Hour })
					h.skipExactNames(tc.renames...)
					pulls := h.countOps("pull")
					if stopped {
						h.stop()
					}
					h.meddle(func() {
						for _, rename := range tc.renames {
							must(t, os.Rename(h.file(rename[0]), h.file(rename[1])))
						}
					})
					if stopped {
						h.start()
					}
					want := 0
					if update { // which replaces the file, but keeps the name on disk
						h.setRemote(tc.files[0], "new text")
						want++
					}
					h.sync()
					for range 2 {
						h.engine.scan()
						h.requireNames(append(slices.Clone(tc.names), tc.files...)...)
						h.requireEqual()
						h.requireReadOnly()
					}
					if status := h.engine.Status(); pulls() != want || status.ForeignCount != 0 || status.ScanError != "" {
						t.Fatalf("%d downloads, status %+v", pulls(), status)
					}
					h.requireRejected(map[string]string{})
				})
			}
		}
	}
}

// A file with other contents is foreign under any spelling.
func TestForeignFileWithAnotherSpelling(t *testing.T) {
	h := newVisibleHarness(t, map[string]string{"Note.md": "note"}, func(cfg *Config) { cfg.ScanInterval = time.Hour })
	h.skipExactNames([2]string{"Note.md", "note.md"})
	h.meddle(func() {
		must(t, os.Remove(h.file("Note.md")))
		must(t, os.WriteFile(h.file("note.md"), []byte("my own"), 0o644))
	})
	h.engine.scan()
	h.sync()
	h.requireNames("Note.md")
	h.requireEqual()
	h.requireRejected(map[string]string{"note.md": "my own"})
}

// A rename in the vault is a new file and a deletion, in any order.
func TestVaultRenameToAnotherSpelling(t *testing.T) {
	for _, tc := range []struct {
		name     string
		from, to []string // files
		folder   string
	}{
		{"to upper case", []string{"note.md"}, []string{"Note.md"}, ""},
		{"to lower case", []string{"Note.md"}, []string{"note.md"}, ""},
		{"to composed", []string{nfdName}, []string{nfcName}, ""},
		{"to decomposed", []string{nfcName}, []string{nfdName}, ""},
		{"folder to upper case", []string{"dir/a.md", "dir/b.md"}, []string{"Dir/a.md", "Dir/b.md"}, "Dir"},
		{"folder to lower case", []string{"Dir/a.md", "Dir/b.md"}, []string{"dir/a.md", "dir/b.md"}, "dir"},
	} {
		for _, deleteFirst := range []bool{false, true} {
			for _, inSteps := range []bool{false, true} {
				t.Run(tc.name+map[bool]string{true: ", delete first"}[deleteFirst]+map[bool]string{true: ", in steps"}[inSteps], func(t *testing.T) {
					contents := make(map[string]string)
					for _, path := range tc.from {
						contents[path] = "text of " + path
					}
					h := newVisibleHarness(t, contents, func(cfg *Config) { cfg.ScanInterval = time.Hour })
					h.skipExactNames([2]string{tc.from[0], tc.to[0]})
					step := func(change func(i int)) {
						for i := range tc.from {
							change(i)
							if inSteps {
								h.sync()
								h.engine.scan()
							}
						}
					}
					create := func(i int) { h.setRemote(tc.to[i], contents[tc.from[i]]) }
					remove := func(i int) { must(t, h.server.DeleteFile(tc.from[i])) }
					if deleteFirst {
						step(remove)
						step(create)
					} else {
						step(create)
						step(remove)
					}
					h.sync()
					want := slices.Clone(tc.to)
					if tc.folder == "" {
						h.requireNames(want...) // without a scan
					} else {
						want = append(want, tc.folder)
					}
					h.engine.scan()
					h.requireNames(want...)
					h.requireEqual()
					h.requireReadOnly()
					if status := h.engine.Status(); status.ForeignCount != 0 || status.ScanError != "" {
						t.Fatalf("status %+v", status)
					}
				})
			}
		}
	}
}

// The vault can have a folder in two spellings, which are one on disk. Either is right.
func TestFolderInTwoSpellings(t *testing.T) {
	h := newVisibleHarness(t, map[string]string{"dir/a.md": "a", "Dir/b.md": "b"}, func(cfg *Config) { cfg.ScanInterval = time.Hour })
	h.skipExactNames([2]string{"dir", "Dir"})
	rename := func(folder string) {
		h.meddle(func() {
			must(t, os.Rename(h.file("dir"), h.file("temporary")))
			must(t, os.Rename(h.file("temporary"), h.file(folder)))
		})
	}
	for _, folder := range []string{"dir", "Dir"} {
		rename(folder)
		h.engine.scan()
		h.requireNames(folder, folder+"/a.md", folder+"/b.md")
	}
	rename("DIR")
	h.engine.scan()
	h.requireNames("Dir", "Dir/a.md", "Dir/b.md")
	h.requireEqual()
}

func TestRespellReplacesNothing(t *testing.T) {
	h := newVisibleHarness(t, map[string]string{"a.md": "a", "b.md": "b", "dir/c.md": "c"}, func(cfg *Config) { cfg.ScanInterval = time.Hour })
	h.engine.mirrorMu.Lock()
	m := h.engine.mirror
	for _, base := range []string{"b.md", "dir"} {
		if err := m.respell("a.md", base); !errors.Is(err, fs.ErrExist) {
			t.Errorf("a.md to %s: %v", base, err)
		}
	}
	if err := m.respell("gone.md", "new.md"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a file that is gone: %v", err)
	}
	// The way for filesystems that do not change a name in one step.
	unlock := m.unlock(".")
	must(t, m.respellInSteps("a.md", "A.md"))
	if err := m.respellInSteps("A.md", "b.md"); !errors.Is(err, fs.ErrExist) {
		t.Errorf("A.md to b.md: %v", err)
	}
	unlock()
	h.engine.mirrorMu.Unlock()

	// The file that is under a temporary name now is kept.
	h.engine.scan()
	h.sync()
	h.requireNames("a.md", "b.md", "dir", "dir/c.md")
	h.requireEqual()
	kept := h.rejected()
	for _, bodies := range kept {
		if len(kept) != 1 || !slices.Equal(bodies, []string{"a"}) {
			t.Fatalf("rejected %q", kept)
		}
	}
	if len(kept) != 1 {
		t.Fatalf("rejected %q", kept)
	}
}
