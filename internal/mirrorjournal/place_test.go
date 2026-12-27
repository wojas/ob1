package mirrorjournal

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
)

func TestCheckPlace(t *testing.T) {
	dir := t.TempDir()
	vault, mirror := filepath.Join(dir, "vault"), filepath.Join(dir, "mirror")
	for _, name := range []string{
		"vault/.ob1/api-cache/files", "vault/sub", "mirror/sub", "elsewhere",
		"around/worktree", // a repository with a linked worktree around another vault
	} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := git.PlainInit(filepath.Join(dir, "around/main"), false); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(dir, "around/main/.git/worktrees/w")
	if err := os.MkdirAll(linked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(linked, "gitdir"), []byte(filepath.Join(dir, "around/worktree/.git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{"to-mirror": mirror, "to-vault": vault} {
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		repo, vault, mirror string
		want                string // empty: allowed
	}{
		{repo: "journal.git"},
		{repo: "elsewhere/new.git"},
		{repo: "vault/.ob1/journal.git"},
		{repo: "vault/.ob1/a/b"},
		{repo: "around/main"},
		{repo: "around/main/.git"},

		{repo: "vault", want: "contains"},
		{repo: ".", want: "contains"},
		{repo: "vault/journal.git", want: "is in the vault directory"},
		{repo: "vault/.hidden", want: "is in the vault directory"},
		{repo: "vault/sub/.ob1/x", want: "is in the vault directory"},
		{repo: "vault/.ob1", want: "contains the cache"},
		{repo: "vault/.ob1/api-cache", want: "is in the cache"},
		{repo: "vault/.ob1/api-cache/files", want: "is in the cache"},
		{repo: "vault/.ob1/api-cache/new.git", want: "is in the cache"},
		{repo: "to-vault/journal.git", want: "is in the vault directory"},

		{repo: "mirror", mirror: "mirror", want: "is in the mirror"},
		{repo: "mirror/new.git", mirror: "mirror", want: "is in the mirror"},
		{repo: "mirror/sub/new.git", mirror: "to-mirror", want: "is in the mirror"},
		{repo: "to-mirror/new.git", mirror: "mirror", want: "is in the mirror"},
		{repo: "future/new.git", mirror: "future", want: "is in the mirror"},
		{repo: "elsewhere", mirror: "elsewhere/mirror", want: "contains the mirror"},
		// The git directory was given, but its worktrees matter too.
		{repo: "around/main/.git", mirror: "around/main/mirror", want: "contains the mirror"},
		{repo: "around/main", mirror: "around/worktree/mirror", want: "contains the mirror"},
		{repo: "around/main", vault: "around/worktree/vault", want: "contains the vault"},
	} {
		at := vault
		if tc.vault != "" {
			at = filepath.Join(dir, tc.vault)
		}
		mirrorDir := ""
		if tc.mirror != "" {
			mirrorDir = filepath.Join(dir, tc.mirror)
		}
		err := checkPlace(filepath.Join(dir, tc.repo), at, mirrorDir)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("repository %s, vault %s, mirror %s: %v, want %q", tc.repo, tc.vault, tc.mirror, err, tc.want)
		}
	}

	t.Chdir(vault)
	if err := checkPlace(".ob1/journal.git", ".", ""); err != nil {
		t.Error(err)
	}
	if err := checkPlace("journal.git", ".", ""); err == nil {
		t.Error("a relative path in the vault directory is accepted")
	}
}

func TestBranchPart(t *testing.T) {
	for host, want := range map[string]string{
		"mini": "mini", "Laptop.local": "Laptop", "a_b.example.org": "a_b",
		"": "journal", ".": "journal", "Jan's Mac": "Jan-s-Mac", "-x-": "x", "caf\u00e9": "caf", "a~b^c:d": "a-b-c-d",
	} {
		got := branchPart(host)
		if got != want {
			t.Errorf("%q: %q, want %q", host, got, want)
		}
		if err := plumbing.NewBranchReferenceName("ob1/" + got).Validate(); err != nil {
			t.Error(err)
		}
	}
}
