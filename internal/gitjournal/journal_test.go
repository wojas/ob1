package gitjournal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

const testBranch = "ob1/test"

var ctx = context.Background()

func up(path, body string) Change { return Change{Path: path, Body: []byte(body)} }
func del(path string) Change      { return Change{Path: path, Delete: true} }

func must[T any](v T, err error) func(testing.TB) T {
	return func(t testing.TB) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func openTest(t testing.TB, opts Options) *Journal {
	t.Helper()
	if opts.Branch == "" {
		opts.Branch = testBranch
	}
	j := must(Open(opts))(t)
	t.Cleanup(func() {
		c, cancel := context.WithCancel(ctx)
		cancel()
		j.Close(c)
	})
	return j
}

func tipCommit(t testing.TB, path, branch string) *object.Commit {
	t.Helper()
	repo := must(git.PlainOpen(path))(t)
	ref := must(repo.Reference(plumbing.NewBranchReferenceName(branch), false))(t)
	return must(repo.CommitObject(ref.Hash()))(t)
}

// content reads all files at the tip of a branch.
func content(t testing.TB, path, branch string) map[string]string {
	t.Helper()
	files := map[string]string{}
	iter := must(tipCommit(t, path, branch).Files())(t)
	err := iter.ForEach(func(f *object.File) error {
		s, err := f.Contents()
		files[f.Name] = s
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func wantContent(t testing.TB, path string, want map[string]string) {
	t.Helper()
	if got := content(t, path, testBranch); !maps.Equal(got, want) {
		t.Errorf("content = %q\nwant %q", got, want)
	}
}

func countCommits(t testing.TB, path, branch string) int {
	t.Helper()
	n := 0
	for c := tipCommit(t, path, branch); ; n++ {
		p, err := c.Parent(0)
		if err != nil {
			return n + 1
		}
		c = p
	}
}

func needGit(t testing.TB) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
}

func runGit(t testing.TB, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// fsck checks the repository with git if that is installed.
func fsck(t testing.TB, path string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err == nil {
		runGit(t, path, "fsck", "--strict", "--full")
	}
}

func writeFiles(t testing.TB, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRecord(t *testing.T) {
	type step struct {
		changes []Change
		noop    bool
		want    map[string]string
	}
	tests := []struct {
		name  string
		steps []step
	}{
		{"add, modify, delete", []step{
			{changes: []Change{up("a.md", "1"), up("b.md", "1")}, want: map[string]string{"a.md": "1", "b.md": "1"}},
			{changes: []Change{up("a.md", "2")}, want: map[string]string{"a.md": "2", "b.md": "1"}},
			{changes: []Change{del("b.md")}, want: map[string]string{"a.md": "2"}},
			{changes: []Change{del("a.md")}, want: map[string]string{}},
			{changes: []Change{up("c.md", "")}, want: map[string]string{"c.md": ""}},
		}},
		{"nested paths and odd names", []step{
			{changes: []Change{up("Čtvrtek/my notes/日本.md", "x"), up(".obsidian/app.json", "{}"), up("a/b/c/d.png", "\x00\xff")},
				want: map[string]string{"Čtvrtek/my notes/日本.md": "x", ".obsidian/app.json": "{}", "a/b/c/d.png": "\x00\xff"}},
			{changes: []Change{up("a/b/e.md", "e")},
				want: map[string]string{"Čtvrtek/my notes/日本.md": "x", ".obsidian/app.json": "{}", "a/b/c/d.png": "\x00\xff", "a/b/e.md": "e"}},
			{changes: []Change{del("a/b/c/d.png"), del("a/b/e.md")},
				want: map[string]string{"Čtvrtek/my notes/日本.md": "x", ".obsidian/app.json": "{}"}},
		}},
		{"git sort order", []step{
			{changes: []Change{up("foo/x", "1"), up("foo.md", "1"), up("foo-bar", "1"), up("foo0", "1")},
				want: map[string]string{"foo/x": "1", "foo.md": "1", "foo-bar": "1", "foo0": "1"}},
		}},
		{"file becomes folder", []step{
			{changes: []Change{up("a", "1"), up("z", "1")}, want: map[string]string{"a": "1", "z": "1"}},
			{changes: []Change{up("a/b", "2"), del("a")}, want: map[string]string{"a/b": "2", "z": "1"}},
		}},
		{"file becomes folder, delete first", []step{
			{changes: []Change{up("a", "1")}, want: map[string]string{"a": "1"}},
			{changes: []Change{del("a"), up("a/b", "2")}, want: map[string]string{"a/b": "2"}},
		}},
		{"folder becomes file", []step{
			{changes: []Change{up("a/b", "1"), up("a/c/d", "1")}, want: map[string]string{"a/b": "1", "a/c/d": "1"}},
			{changes: []Change{up("a", "2"), del("a/b"), del("a/c/d")}, want: map[string]string{"a": "2"}},
		}},
		{"folder becomes file, delete first", []step{
			{changes: []Change{up("a/b", "1")}, want: map[string]string{"a/b": "1"}},
			{changes: []Change{del("a/b"), up("a", "2")}, want: map[string]string{"a": "2"}},
		}},
		{"no-ops", []step{
			{changes: []Change{up("a/b", "1")}, want: map[string]string{"a/b": "1"}},
			{changes: nil, noop: true},
			{changes: []Change{up("a/b", "1")}, noop: true},
			{changes: []Change{del("a"), del("x"), del("a/x"), del("a/b/c"), del("x/y")}, noop: true},
			{changes: []Change{up("n/m", "1"), del("n/m")}, noop: true},
			{changes: []Change{del("a/b"), up("a/b", "1")}, noop: true},
		}},
		{"last change of a path wins", []step{
			{changes: []Change{up("a", "1"), up("a", "2")}, want: map[string]string{"a": "2"}},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "repo.git")
			j := openTest(t, Options{Path: path})
			commits := 0
			for i, s := range tt.steps {
				res := must(j.Record(ctx, s.changes, fmt.Sprintf("step %d", i)))(t)
				if (res.Commit == "") != s.noop {
					t.Fatalf("step %d: result %+v, want no-op %v", i, res, s.noop)
				}
				if s.noop {
					continue
				}
				commits++
				wantContent(t, path, s.want)
				c := tipCommit(t, path, testBranch)
				if c.Hash.String() != res.Commit || j.Status().Commit != res.Commit {
					t.Errorf("step %d: commit %s, status %s, branch %s", i, res.Commit, j.Status().Commit, c.Hash)
				}
				if c.Message != fmt.Sprintf("step %d\n", i) || c.Author.String() != "ob1 <ob1@localhost>" {
					t.Errorf("step %d: message %q by %s", i, c.Message, c.Author)
				}
			}
			if got := countCommits(t, path, testBranch); got != commits {
				t.Errorf("%d commits, want %d", got, commits)
			}
			fsck(t, path)
		})
	}
}

func TestRecordNoopOnNewBranch(t *testing.T) {
	path := t.TempDir()
	j := openTest(t, Options{Path: path})
	for _, f := range []func() (Result, error){
		func() (Result, error) { return j.Record(ctx, []Change{del("a")}, "") },
		func() (Result, error) { return j.Reconcile(ctx, t.TempDir(), nil, "") },
	} {
		if res := must(f())(t); res.Commit != "" {
			t.Errorf("got commit %s", res.Commit)
		}
	}
	if st := j.Status(); st.Commit != "" || !st.CommitTime.IsZero() || st.Error != "" {
		t.Errorf("status %+v", st)
	}
}

func TestRecordReader(t *testing.T) {
	path := t.TempDir()
	j := openTest(t, Options{Path: path, AuthorName: "me", AuthorEmail: "me@x"})
	open := func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("body")), nil }
	must(j.Record(ctx, []Change{{Path: "a", Open: open}}, ""))(t)
	wantContent(t, path, map[string]string{"a": "body"})
	if c := tipCommit(t, path, testBranch); c.Message != "sync: update a\n" || c.Committer.String() != "me <me@x>" {
		t.Errorf("message %q by %s", c.Message, c.Committer)
	}

	bad := errors.New("bad disk")
	_, err := j.Record(ctx, []Change{up("b", "b"), {Path: "c", Open: func() (io.ReadCloser, error) { return nil, bad }}}, "")
	if !errors.Is(err, bad) || !strings.Contains(j.Status().Error, "bad disk") {
		t.Errorf("err %v, status %+v", err, j.Status())
	}
	wantContent(t, path, map[string]string{"a": "body"})
	must(j.Record(ctx, []Change{up("b", "b")}, ""))(t)
	if got := j.Status().Error; got != "" {
		t.Errorf("error not cleared: %s", got)
	}
}

func TestReopen(t *testing.T) {
	path := t.TempDir()
	j := openTest(t, Options{Path: path})
	res := must(j.Record(ctx, []Change{up("a/a", "1")}, ""))(t)
	if err := j.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := j.Record(ctx, nil, ""); !errors.Is(err, ErrClosed) {
		t.Errorf("after Close: %v", err)
	}
	if err := j.Close(ctx); err != nil {
		t.Errorf("second Close: %v", err)
	}
	j = openTest(t, Options{Path: path})
	if st := j.Status(); st.Commit != res.Commit || st.CommitTime.IsZero() {
		t.Errorf("status %+v", st)
	}
	must(j.Record(ctx, []Change{up("a/b", "2")}, ""))(t)
	wantContent(t, path, map[string]string{"a/a": "1", "a/b": "2"})
	if n := countCommits(t, path, testBranch); n != 2 {
		t.Errorf("%d commits", n)
	}
}

func TestOpenErrors(t *testing.T) {
	notRepo := t.TempDir()
	writeFiles(t, notRepo, map[string]string{"x": ""})
	empty := t.TempDir()
	tests := []struct {
		name string
		opts Options
	}{
		{"no path", Options{Branch: "x"}},
		{"no branch", Options{Path: empty}},
		{"bad branch", Options{Path: empty, Branch: "a..b"}},
		{"full ref", Options{Path: empty, Branch: "refs/heads/x"}},
		{"bad author", Options{Path: empty, Branch: "x", AuthorName: "a\nb"}},
		{"not a repository", Options{Path: notRepo, Branch: "x"}},
		{"a file", Options{Path: filepath.Join(notRepo, "x"), Branch: "x"}},
		{"unknown remote", Options{Path: t.TempDir(), Branch: "x", PushRemote: "origin"}},
		{"unsupported remote", Options{Path: t.TempDir(), Branch: "x", PushRemote: "foo://u:secret@h/x"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Open(tt.opts)
			if err == nil {
				t.Fatal("no error")
			}
			if tt.name != "a file" && !errors.Is(err, ErrInvalidOptions) {
				t.Errorf("not reported as invalid: %v", err)
			}
			if strings.Contains(err.Error(), "secret") {
				t.Errorf("password in error: %v", err)
			}
		})
	}
	if left := must(os.ReadDir(empty))(t); len(left) != 0 {
		t.Errorf("created %v", left)
	}
}

// Without Options.Last, only what is there tells that something is missing.
func TestIncompleteRepository(t *testing.T) {
	needGit(t)
	path := filepath.Join(t.TempDir(), "repo")
	j := openTest(t, Options{Path: path})
	must(j.Record(ctx, []Change{up("a", "1")}, ""))(t)
	if err := j.Close(ctx); err != nil {
		t.Fatal(err)
	}
	runGit(t, path, "gc", "-q")
	for _, name := range []string{"packed-refs", "HEAD", "refs"} {
		if err := os.RemoveAll(filepath.Join(path, name)); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(Options{Path: path, Branch: testBranch}); !errors.Is(err, ErrIncomplete) || errors.Is(err, ErrInvalidOptions) {
			t.Errorf("without %s: %v", name, err)
		}
	}
	missing := filepath.Join(t.TempDir(), "missing")
	if _, err := Open(Options{Path: missing, Branch: testBranch, Last: strings.Repeat("1", 40)}); !errors.Is(err, ErrIncomplete) {
		t.Errorf("no repository: %v", err)
	}
	if _, err := os.Stat(missing); err == nil {
		t.Error("a repository was created")
	}
}

func TestInvalidPaths(t *testing.T) {
	path := t.TempDir()
	j := openTest(t, Options{Path: path})
	for _, p := range []string{
		"", "/", "/a", "a/", "a//b", ".", "..", "./a", "a/./b", "a/..", "../a", `a\b`, "a\x00b",
		".git", ".GIT/config", "a/.Git/x", ".ob1", ".OB1/x", "a/.ob1", "git~1", ".git. ", ".g\u200cit", ".git::$DATA",
	} {
		if _, err := j.Record(ctx, []Change{up("ok", "1"), up(p, "x")}, ""); !errors.Is(err, ErrInvalidPath) {
			t.Errorf("%q: %v", p, err)
		}
	}
	if c := j.Status().Commit; c != "" {
		t.Errorf("got commit %s", c)
	}
	valid := []Change{}
	for _, p := range []string{".gitignore", ".github/x", "a.git", ".ob1x", "...", "..a", "a b", "a:b", "nl\nx", "git~10"} {
		valid = append(valid, up(p, "x"))
	}
	if res := must(j.Record(ctx, valid, ""))(t); res.Changed != len(valid) {
		t.Errorf("changed %d", res.Changed)
	}
}

func TestReconcile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "repo")
	dir := t.TempDir()
	j := openTest(t, Options{Path: path})
	must(j.Record(ctx, []Change{
		up("same.md", "same"), up("sub/same.md", "same2"), up("old.md", "old"), up("gone.md", "x"),
		up("gonedir/deep/x", "x"), up("gonedir/y", "x"), up("file", "x"), up("folder/a", "x"), up("folder/b", "x"),
		up("emptied/a", "x"), up("toempty", "x"),
	}, ""))(t)
	want := map[string]string{
		"same.md": "same", "sub/same.md": "same2", "old.md": "new", "file/now/folder.md": "f",
		"folder": "now a file", ".obsidian/app.json": "{}", "ü ñ/日本.png": strings.Repeat("\x00", 100000),
	}
	writeFiles(t, dir, want)
	writeFiles(t, dir, map[string]string{".ob1/user.json": "secret", "sub/.GIT/config": "x", ".tmp-1": "x", "sub/.tmp-2/x": "x"})
	for _, d := range []string{"emptied", "toempty", "e/e/e"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	outside := t.TempDir()
	writeFiles(t, outside, map[string]string{"secret": "secret"})
	links := map[string]string{"link-out": outside, "link-file": filepath.Join(outside, "secret"), "link-in": "sub", "sub/dangling": "nope"}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Skip(err)
		}
	}
	skip := func(p string, d fs.DirEntry) bool { return strings.HasPrefix(d.Name(), ".tmp-") }

	res := must(j.Reconcile(ctx, dir, skip, ""))(t)
	wantContent(t, path, want)
	fsck(t, path)
	wantSkipped := []string{".ob1", "link-file", "link-in", "link-out", "sub/.GIT", "sub/dangling"}
	slices.Sort(res.Skipped)
	if !slices.Equal(res.Skipped, wantSkipped) {
		t.Errorf("skipped %q, want %q", res.Skipped, wantSkipped)
	}
	// Written: old.md, file/now/folder.md, folder, .obsidian/app.json, the png.
	// Deleted: gone.md, gonedir (2), file, folder (2), emptied/a, toempty.
	if res.Changed != 13 {
		t.Errorf("changed %d", res.Changed)
	}
	if n := countCommits(t, path, testBranch); n != 2 {
		t.Errorf("%d commits", n)
	}

	before := countFiles(t, path)
	if res := must(j.Reconcile(ctx, dir, skip, ""))(t); res.Commit != "" || res.Changed != 0 {
		t.Errorf("second reconcile: %+v", res)
	}
	if after := countFiles(t, path); after != before {
		t.Errorf("second reconcile wrote %d files", after-before)
	}

	if _, err := j.Reconcile(ctx, filepath.Join(dir, "missing"), nil, ""); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing directory: %v", err)
	}
	wantContent(t, path, want)
	must(j.Reconcile(ctx, t.TempDir(), nil, "all gone"))(t)
	wantContent(t, path, map[string]string{})
	fsck(t, path)
}

func opening(path string, body string, err error) Change {
	return Change{Path: path, Open: func() (io.ReadCloser, error) {
		if err != nil {
			return nil, err
		}
		return io.NopCloser(strings.NewReader(body)), nil
	}}
}

func TestOpenDecides(t *testing.T) {
	path := t.TempDir()
	j := openTest(t, Options{Path: path})
	must(j.Record(ctx, []Change{up("gone", "1"), up("out", "1"), up("kept", "1")}, ""))(t)
	res := must(j.Record(ctx, []Change{
		opening("gone", "", ErrGone), opening("out", "", ErrLeaveOut), opening("kept", "", ErrKeep),
		opening("no1", "", ErrGone), opening("no2", "", ErrLeaveOut), opening("no3", "", ErrKeep),
	}, ""))(t)
	wantContent(t, path, map[string]string{"kept": "1"})
	if got := tipCommit(t, path, testBranch).Message; res.Changed != 2 || got != "sync: 2 files\n\ndelete gone\nleave out out\n" {
		t.Errorf("%+v, message %q", res, got)
	}
}

func TestReconcileFiles(t *testing.T) {
	path := t.TempDir()
	j := openTest(t, Options{Path: path})
	must(j.Record(ctx, []Change{
		up("same", "1"), up("dir/changed", "1"), up("dir/unlisted", "1"), up("kept", "1"), up("out", "1"),
		up("folder/x", "1"), up("file", "1"),
	}, ""))(t)
	files := []Change{
		opening("same", "1", nil), opening("dir/changed", "2", nil), opening("kept", "", ErrKeep), opening("out", "", ErrLeaveOut),
		opening("folder", "now a file", nil), opening("file/x", "now a folder", nil), opening("Same", "other case", nil),
	}
	want := map[string]string{
		"same": "1", "dir/changed": "2", "kept": "1", "folder": "now a file", "file/x": "now a folder", "Same": "other case",
	}
	must(j.ReconcileFiles(ctx, files, ""))(t)
	wantContent(t, path, want)
	wantMessage := "reconcile: 8 files\n\nupdate dir/changed\nleave out out\nupdate folder\nupdate file/x\nupdate Same\n" +
		"delete dir/unlisted\ndelete file\ndelete folder/x\n"
	if got := tipCommit(t, path, testBranch).Message; got != wantMessage {
		t.Errorf("message %q\nwant %q", got, wantMessage)
	}
	fsck(t, path)

	if res := must(j.ReconcileFiles(ctx, files, ""))(t); res.Commit != "" {
		t.Error("a second commit without changes")
	}
	if _, err := j.ReconcileFiles(ctx, []Change{up(".git/x", "")}, ""); !errors.Is(err, ErrInvalidPath) {
		t.Error(err)
	}
	bad := errors.New("bad disk")
	if _, err := j.ReconcileFiles(ctx, []Change{opening("same", "", bad)}, ""); !errors.Is(err, bad) {
		t.Error(err)
	}
	wantContent(t, path, want)
	must(j.ReconcileFiles(ctx, nil, ""))(t)
	wantContent(t, path, map[string]string{})
}

func TestReconcileReplacesOtherModes(t *testing.T) {
	needGit(t)
	path := t.TempDir()
	runGit(t, path, "init", "-q", "-b", "main")
	writeFiles(t, path, map[string]string{"exec": "x"})
	os.Chmod(filepath.Join(path, "exec"), 0o755)
	runGit(t, path, "add", ".")
	runGit(t, path, "commit", "-qm", "x")
	runGit(t, path, "branch", testBranch)
	j := openTest(t, Options{Path: path})
	if res := must(j.Reconcile(ctx, path, nil, ""))(t); res.Commit == "" || !slices.Equal(res.Skipped, []string{".git"}) {
		t.Errorf("%+v", res)
	}
	if got := runGit(t, path, "ls-tree", testBranch); !strings.HasPrefix(got, "100644 ") {
		t.Error(got)
	}
}

func TestReconcileSkipsOwnRepository(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal")
	j := openTest(t, Options{Path: path})
	writeFiles(t, dir, map[string]string{"a": "1"})
	res := must(j.Reconcile(ctx, dir, nil, ""))(t)
	if !slices.Equal(res.Skipped, []string{"journal"}) {
		t.Errorf("skipped %q", res.Skipped)
	}
	wantContent(t, path, map[string]string{"a": "1"})
}

func TestBranchMoved(t *testing.T) {
	path := t.TempDir()
	j := openTest(t, Options{Path: path})
	first := must(j.Record(ctx, []Change{up("a", "1")}, ""))(t)
	must(j.Record(ctx, []Change{up("a", "2")}, ""))(t)
	repo := must(git.PlainOpen(path))(t)
	ref := plumbing.NewBranchReferenceName(testBranch)
	ours := must(repo.Reference(ref, false))(t)

	wantMoved := func(what string) {
		t.Helper()
		before, _ := repo.Reference(ref, false)
		for _, c := range []Change{up("a", "3"), up("a", "2")} { // the second is a no-op
			if _, err := j.Record(ctx, []Change{c}, ""); !errors.Is(err, ErrBranchMoved) {
				t.Errorf("%s: Record: %v", what, err)
			}
		}
		if _, err := j.Reconcile(ctx, t.TempDir(), nil, ""); !errors.Is(err, ErrBranchMoved) {
			t.Errorf("%s: Reconcile: %v", what, err)
		}
		if j.Status().Error == "" {
			t.Errorf("%s: not in status", what)
		}
		if after, _ := repo.Reference(ref, false); fmt.Sprint(after) != fmt.Sprint(before) {
			t.Errorf("%s: branch changed from %v to %v", what, before, after)
		}
	}
	if err := repo.Storer.SetReference(plumbing.NewHashReference(ref, plumbing.NewHash(first.Commit))); err != nil {
		t.Fatal(err)
	}
	wantMoved("moved back")
	if err := repo.Storer.RemoveReference(ref); err != nil {
		t.Fatal(err)
	}
	wantMoved("deleted")
	if err := repo.Storer.SetReference(ours); err != nil {
		t.Fatal(err)
	}
	must(j.Record(ctx, []Change{up("a", "4")}, ""))(t)

	// Created by someone else after Open.
	path2 := t.TempDir()
	j1, j2 := openTest(t, Options{Path: path2}), openTest(t, Options{Path: path2})
	must(j1.Record(ctx, []Change{up("a", "1")}, ""))(t)
	if _, err := j2.Record(ctx, []Change{up("a", "2")}, ""); !errors.Is(err, ErrBranchMoved) {
		t.Errorf("created: %v", err)
	}
	wantContent(t, path2, map[string]string{"a": "1"})
}

// TestMoveTip checks the compare-and-swap itself, without the earlier check.
func TestMoveTip(t *testing.T) {
	path := t.TempDir()
	j := openTest(t, Options{Path: path})
	old := plumbing.NewHash(must(j.Record(ctx, []Change{up("a", "1")}, ""))(t).Commit)
	other := plumbing.NewHash("1111111111111111111111111111111111111111")
	for _, want := range []plumbing.Hash{plumbing.ZeroHash, other} {
		if err := j.store.moveTip(want, other); !errors.Is(err, ErrBranchMoved) {
			t.Errorf("from %s: %v", want, err)
		}
	}
	if got := must(j.store.tip())(t); got != old {
		t.Errorf("tip %s", got)
	}

	lock := filepath.Join(path, "refs", "heads", filepath.FromSlash(testBranch)+".lock")
	writeFiles(t, filepath.Dir(lock), map[string]string{filepath.Base(lock): ""})
	if _, err := j.Record(ctx, []Change{up("a", "2")}, ""); err == nil {
		t.Error("ignored a fresh lock")
	}
	past := time.Now().Add(-2 * staleLock)
	if err := os.Chtimes(lock, past, past); err != nil {
		t.Fatal(err)
	}
	must(j.Record(ctx, []Change{up("a", "3")}, ""))(t)
	if _, err := os.Stat(lock); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("lock left behind: %v", err)
	}
}

func TestNonBareRepository(t *testing.T) {
	needGit(t)
	base := t.TempDir()
	path := filepath.Join(base, "repo [x]")
	os.Mkdir(path, 0o755)
	runGit(t, path, "init", "-q", "-b", "main")
	writeFiles(t, path, map[string]string{"code.go": "x"})
	runGit(t, path, "add", ".")
	runGit(t, path, "commit", "-qm", "first")
	runGit(t, path, "branch", "other")
	writeFiles(t, path, map[string]string{"code.go": "modified", "staged": "s", "untracked": "u"})
	runGit(t, path, "add", "staged")
	linked := filepath.Join(base, "linked")
	runGit(t, path, "worktree", "add", "-q", linked, "other")

	state := func() string {
		files := []string{runGit(t, path, "status", "--porcelain=v1"), runGit(t, linked, "status", "--porcelain=v1"),
			runGit(t, path, "for-each-ref", "refs/heads/main", "refs/heads/other"), runGit(t, path, "symbolic-ref", "HEAD")}
		for _, f := range []string{"index", "config", "HEAD"} {
			files = append(files, string(must(os.ReadFile(filepath.Join(path, ".git", f)))(t)))
		}
		return strings.Join(files, "\n--\n")
	}
	before := state()
	j := openTest(t, Options{Path: path})
	must(j.Record(ctx, []Change{up("a/a.md", "1")}, ""))(t)
	must(j.Record(ctx, []Change{up("a/b.md", "2")}, ""))(t)
	// The same repository through the linked worktree.
	j2 := openTest(t, Options{Path: linked})
	must(j2.Record(ctx, []Change{up("a/c.md", "3")}, ""))(t)
	if after := state(); after != before {
		t.Errorf("repository changed from\n%s\nto\n%s", before, after)
	}
	wantContent(t, path, map[string]string{"a/a.md": "1", "a/b.md": "2", "a/c.md": "3"})
	if n := countCommits(t, path, testBranch); n != 3 {
		t.Errorf("%d commits", n)
	}
	fsck(t, path)

	for _, branch := range []string{"main", "other"} { // other is checked out in the linked worktree
		if _, err := Open(Options{Path: path, Branch: branch}); !errors.Is(err, ErrBranchCheckedOut) {
			t.Errorf("%s: %v", branch, err)
		}
	}
	for _, branch := range []string{"main/x", "ob1"} {
		if _, err := Open(Options{Path: path, Branch: branch}); err == nil {
			t.Errorf("conflicting branch %s accepted", branch)
		}
	}
	// Checked out while the journal runs, and released again.
	runGit(t, linked, "checkout", "-q", testBranch)
	if _, err := j2.Record(ctx, []Change{up("x", "x")}, ""); !errors.Is(err, ErrBranchCheckedOut) {
		t.Errorf("checked out later: %v", err)
	}
	runGit(t, linked, "checkout", "-q", "other")
	must(j2.Record(ctx, []Change{up("x", "x")}, ""))(t)

	// An unborn branch counts too.
	fresh := t.TempDir()
	runGit(t, fresh, "init", "-q", "-b", testBranch)
	if _, err := Open(Options{Path: fresh, Branch: testBranch}); !errors.Is(err, ErrBranchCheckedOut) {
		t.Errorf("unborn: %v", err)
	}
}

func TestFolders(t *testing.T) {
	needGit(t)
	dir := must(filepath.EvalSymlinks(t.TempDir()))(t)
	main, linked, bare := filepath.Join(dir, "main"), filepath.Join(dir, "linked"), filepath.Join(dir, "bare")
	runGit(t, dir, "init", "-q", main)
	runGit(t, main, "commit", "-q", "--allow-empty", "-m", "x")
	runGit(t, main, "worktree", "add", "-q", linked)
	runGit(t, dir, "init", "-q", "--bare", bare)
	gitDir := filepath.Join(main, ".git")
	for path, want := range map[string][]string{
		main:                      {main, gitDir, main, linked},
		gitDir:                    {gitDir, gitDir, main, linked},
		linked:                    {linked, gitDir, main, linked},
		bare:                      {bare, bare},
		filepath.Join(dir, "new"): {filepath.Join(dir, "new")},
	} {
		if got := Folders(path); !slices.Equal(got, want) {
			t.Errorf("%s: %q", path, got)
		}
	}
}

func TestRefusesSHA256(t *testing.T) {
	needGit(t)
	path := t.TempDir()
	runGit(t, path, "init", "-q", "--bare", "--object-format=sha256")
	if _, err := Open(Options{Path: path, Branch: testBranch}); err == nil {
		t.Error("no error")
	}
}

// TestGC runs git gc under an open journal, which packs the objects and the
// branch and deletes the loose ones.
func TestGC(t *testing.T) {
	needGit(t)
	path := filepath.Join(t.TempDir(), "repo")
	remote := bareRemote(t)
	j := openTest(t, Options{Path: path, PushRemote: remote, PushInterval: time.Hour})
	want := map[string]string{}
	for i := range 10 {
		name := fmt.Sprintf("d%d/sub/f.md", i%3)
		want[name] = strings.Repeat(fmt.Sprintln("line", i), 1000)
		must(j.Record(ctx, []Change{up(name, want[name])}, ""))(t)
		if i%4 == 3 {
			runGit(t, path, "gc", "-q", "--prune=now")
		}
	}
	runGit(t, path, "gc", "-q", "--prune=now")
	wantContent(t, path, want)
	if n := countCommits(t, path, testBranch); n != 10 {
		t.Errorf("%d commits", n)
	}
	if err := j.Close(ctx); err != nil { // pushes from the pack
		t.Fatal(err)
	}
	wantContent(t, remote, want)
	fsck(t, remote)
}

func TestConcurrent(t *testing.T) {
	path := t.TempDir()
	j := openTest(t, Options{Path: path})
	want := map[string]string{}
	var wg sync.WaitGroup
	for i := range 20 {
		name := fmt.Sprintf("d%d/f%d", i%4, i)
		want[name] = name
		wg.Go(func() {
			if _, err := j.Record(ctx, []Change{up(name, name)}, ""); err != nil {
				t.Error(err)
			}
			j.Status()
		})
	}
	wg.Wait()
	wantContent(t, path, want)
	if n := countCommits(t, path, testBranch); n != 20 {
		t.Errorf("%d commits", n)
	}
}

func TestCancelled(t *testing.T) {
	path := t.TempDir()
	j := openTest(t, Options{Path: path})
	c, cancel := context.WithCancel(ctx)
	open := func() (io.ReadCloser, error) { cancel(); return io.NopCloser(strings.NewReader("x")), nil }
	if _, err := j.Record(c, []Change{{Path: "a", Open: open}}, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("Record: %v", err)
	}
	if _, err := j.Reconcile(c, path, nil, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("Reconcile: %v", err)
	}
	if j.Status().Commit != "" {
		t.Error("committed anyway")
	}
}

func TestMessage(t *testing.T) {
	var many []Change
	for i := range maxMessagePaths + 5 {
		many = append(many, up(fmt.Sprint(i), ""))
	}
	tests := []struct {
		changes []Change
		want    string
	}{
		{nil, "sync: 0 files\n"},
		{[]Change{up("a b.md", "")}, "sync: update a b.md\n"},
		{[]Change{del("a.md")}, "sync: delete a.md\n"},
		{[]Change{up("a\nb", "")}, "sync: update \"a\\nb\"\n"},
		{[]Change{up("a", ""), del("b")}, "sync: 2 files\n\nupdate a\ndelete b\n"},
		{[]Change{{Path: "a", Delete: true, LeftOut: true, Origin: "api"}}, "api: leave out a\n"},
		{[]Change{{Path: "a", Origin: "api"}, {Path: "b", Origin: "api"}}, "api: 2 files\n\nupdate a\nupdate b\n"},
		{[]Change{up("a", ""), {Path: "b", Origin: "api"}}, "api+sync: 2 files\n\nsync: update a\napi: update b\n"},
	}
	for _, tt := range tests {
		if got := Message(tt.changes); got != tt.want {
			t.Errorf("got %q, want %q", got, tt.want)
		}
	}
	if got := Message(many); !strings.HasSuffix(got, "update 19\nand 5 more\n") {
		t.Errorf("got %q", got)
	}
}

func countFiles(t testing.TB, dir string) int {
	n, _ := usage(t, dir)
	return n
}

// usage returns the number of files under dir and their size on disk in 4 KB
// blocks.
func usage(t testing.TB, dir string) (files, bytes int) {
	t.Helper()
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		fi, err := d.Info()
		files++
		bytes += int(fi.Size()+4095) / 4096 * 4096
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files, bytes
}

// vault returns n files in folders of 30, three levels deep.
func vault(n int) []Change {
	var out []Change
	for i := range n {
		out = append(out, up(fmt.Sprintf("area %d/topic %d/note %d.md", i/300, i/30, i),
			strings.Repeat(fmt.Sprintf("Line of note %d\n", i), 100)))
	}
	return out
}

// seed records many files without waiting for the disk.
func seed(t testing.TB, j *Journal, files []Change) Result {
	t.Helper()
	j.store.noSync = true
	defer func() { j.store.noSync = false }()
	return must(j.Record(ctx, files, ""))(t)
}

func TestLargeVault(t *testing.T) {
	path := filepath.Join(t.TempDir(), "repo")
	j := openTest(t, Options{Path: path})
	files := vault(3000)
	start := time.Now()
	seed(t, j, files)
	t.Logf("first commit of %d files, not synced: %v", len(files), time.Since(start))

	const rounds = 20
	n0, b0 := usage(t, path)
	start = time.Now()
	for i := range rounds {
		must(j.Record(ctx, []Change{up(files[1234].Path, fmt.Sprint("version ", i))}, ""))(t)
	}
	each := time.Since(start) / rounds
	n1, b1 := usage(t, path)
	objects := float64(n1-n0) / rounds
	t.Logf("single change: %v, %.1f objects, %d bytes on disk", each, objects, (b1-b0)/rounds)
	if objects > 5.5 { // blob, 2 folders, top folder, commit
		t.Errorf("%.1f objects per change", objects)
	}
	if each > 2*time.Second { // milliseconds, unless the machine is very busy
		t.Errorf("a single change took %v", each)
	}
}

func BenchmarkRecordOne(b *testing.B) {
	j := openTest(b, Options{Path: filepath.Join(b.TempDir(), "repo")})
	files := vault(3000)
	seed(b, j, files)
	for i := 0; b.Loop(); i++ {
		must(j.Record(ctx, []Change{up(files[1234].Path, fmt.Sprint("version ", i))}, ""))(b)
	}
}

func BenchmarkRecordOneFlatFolder(b *testing.B) {
	path := filepath.Join(b.TempDir(), "repo")
	j := openTest(b, Options{Path: path})
	var files []Change
	for i := range 3000 {
		files = append(files, up(fmt.Sprintf("a note with some title %d.md", i), fmt.Sprint(i)))
	}
	seed(b, j, files)
	_, before := usage(b, path)
	i := 0
	for ; b.Loop(); i++ {
		must(j.Record(ctx, []Change{up(files[1234].Path, fmt.Sprint("version ", i))}, ""))(b)
	}
	_, after := usage(b, path)
	b.ReportMetric(float64(after-before)/float64(i), "disk-B/op")
}

func BenchmarkReconcileUnchanged(b *testing.B) {
	dir := b.TempDir()
	j := openTest(b, Options{Path: filepath.Join(b.TempDir(), "repo")})
	files := map[string]string{}
	for _, c := range vault(3000) {
		files[c.Path] = string(c.Body)
	}
	for i := range 50 {
		files[fmt.Sprintf("attachments/%d.png", i)] = strings.Repeat(fmt.Sprintf("%09d", i), 1<<20)[:4<<20]
	}
	writeFiles(b, dir, files)
	j.store.noSync = true
	must(j.Reconcile(ctx, dir, nil, ""))(b)
	b.SetBytes(200 << 20)
	for b.Loop() {
		if res := must(j.Reconcile(ctx, dir, nil, ""))(b); res.Commit != "" {
			b.Fatal("changed")
		}
	}
}
