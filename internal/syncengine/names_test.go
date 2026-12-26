package syncengine

import (
	"os"
	"path/filepath"
	"testing"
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
