package mirrorjournal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"

	"github.com/wojas/ob1/internal/apiserver"
	"github.com/wojas/ob1/internal/gitjournal"
	"github.com/wojas/ob1/internal/syncengine"
	"github.com/wojas/ob1/internal/testserver"
)

const (
	testBranch = "ob1/test"
	testToken  = "test-token"
	binary     = "\x89PNG\x00\x01"
)

// harness is `ob1 api` with a git journal, against a test server.
type harness struct {
	t       *testing.T
	server  *testserver.Server
	opts    Options
	api     apiserver.Options
	vault   string
	manager *apiserver.Manager
	worker  *Worker // nil while stopped
	http    *httptest.Server
}

func newHarness(t *testing.T, files map[string]string, configure func(*Options)) *harness {
	t.Helper()
	bodies := make(map[string][]byte)
	for path, body := range files {
		bodies[path] = []byte(body)
	}
	server, err := testserver.New(testserver.Options{InitialFiles: bodies})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Close)
	dir := t.TempDir()
	t.Cleanup(func() { makeWritable(dir) })
	h := &harness{t: t, server: server, vault: filepath.Join(dir, "vault")}
	if err := os.Mkdir(h.vault, 0o700); err != nil {
		t.Fatal(err)
	}
	h.opts = Options{
		Repo:       filepath.Join(dir, "journal.git"),
		Branch:     testBranch,
		VaultDir:   h.vault,
		Debounce:   30 * time.Millisecond,
		RetryMin:   20 * time.Millisecond,
		RetryMax:   100 * time.Millisecond,
		FlushLimit: 20 * time.Second, // disks of test machines can be slow
		PushLimit:  20 * time.Second,
	}
	if configure != nil {
		configure(&h.opts)
	}
	t.Cleanup(func() {
		if h.worker != nil {
			h.stop()
		}
	})
	h.start()
	return h
}

// makeWritable makes the folders in dir writable, which are read-only in a mirror.
func makeWritable(dir string) {
	_ = filepath.WalkDir(dir, func(name string, entry fs.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			_ = os.Chmod(name, 0o700)
		}
		return nil
	})
}

func (h *harness) start() {
	h.t.Helper()
	worker, err := New(h.opts)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := worker.Open(); err != nil {
		h.t.Fatal(err)
	}
	logger := slog.New(slog.DiscardHandler)
	h.manager = apiserver.NewManager(h.vault, logger, h.server.Token(), h.server.VaultState("test"), h.api)
	h.manager.SetObserver(worker.Observe)
	h.manager.SetJournalStatus(func() any { return worker.Status() })
	if err := h.manager.Start(context.Background()); err != nil {
		h.t.Fatal(err)
	}
	worker.Start(h.manager.Engine())
	h.worker = worker
	h.http = httptest.NewServer(apiserver.NewServer(testToken, h.manager, logger).Handler())
}

func (h *harness) stop() {
	h.t.Helper()
	h.http.Close()
	h.worker.Stop()
	if err := h.manager.Close(); err != nil {
		h.t.Error(err)
	}
	h.worker.Close()
	h.worker = nil
}

func (h *harness) eventually(what string, ok func() bool) {
	h.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			h.t.Fatalf("timeout: %s\nstatus %+v\ncommits %+v", what, h.worker.Status(), h.log())
		}
	}
}

func (h *harness) synced() {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := h.manager.Engine().WaitSynced(ctx); err != nil {
		h.t.Fatal(err)
	}
}

// compared waits until the first commit of a run is there. With a long Debounce,
// late news about the first sync can stay pending after that.
func (h *harness) compared() {
	h.t.Helper()
	h.eventually("the first comparison", func() bool { return !h.worker.Status().ReconcilePending })
}

// settled waits until the journal has everything that the server has now.
func (h *harness) settled() {
	h.t.Helper()
	h.synced()
	want := make(map[string]string)
	for path, body := range h.server.Contents() {
		if gitjournal.CheckPath(path) == nil && (h.opts.All || isText([]byte(body))) {
			want[path] = body
		}
	}
	h.eventually("the journal is up to date", func() bool {
		status := h.worker.Status()
		return !status.ReconcilePending && status.Pending == 0 && maps.Equal(readLog(h.t, h.opts.Repo, 1)[0].files, want)
	})
}

func (h *harness) set(path string, body string) {
	h.t.Helper()
	if err := h.server.SetFileBody(path, []byte(body)); err != nil {
		h.t.Fatal(err)
	}
}

// call makes a request to the API with the current ETag of etagOf.
func (h *harness) call(method string, target string, body string, etagOf string) string {
	h.t.Helper()
	do := func(method string, target string, body string, etag string) (int, http.Header, string) {
		req, err := http.NewRequest(method, h.http.URL+target, strings.NewReader(body))
		if err != nil {
			h.t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+testToken)
		if etag != "" {
			req.Header.Set("If-Match", etag)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			h.t.Fatal(err)
		}
		defer resp.Body.Close()
		reply, err := io.ReadAll(resp.Body)
		if err != nil {
			h.t.Fatal(err)
		}
		return resp.StatusCode, resp.Header, string(reply)
	}
	etag := ""
	if etagOf != "" {
		_, header, _ := do(http.MethodGet, "/api/notes/"+etagOf, "", "")
		etag = header.Get("ETag")
	}
	status, _, reply := do(method, target, body, etag)
	if status != http.StatusOK && status != http.StatusCreated && status != http.StatusNoContent {
		h.t.Fatalf("%s %s: %d %s", method, target, status, reply)
	}
	return reply
}

type commit struct {
	message string
	files   map[string]string
}

func (h *harness) log() []commit { return readLog(h.t, h.opts.Repo, 1000) }

// readLog returns the last commits of the branch, newest first.
func readLog(t *testing.T, path string, limit int) []commit {
	t.Helper()
	repo, err := git.PlainOpen(path)
	if err != nil {
		return nil
	}
	ref, err := repo.Reference(plumbing.NewBranchReferenceName(testBranch), false)
	if err != nil {
		return nil
	}
	iter, err := repo.Log(&git.LogOptions{From: ref.Hash()})
	if err != nil {
		t.Fatal(err)
	}
	var out []commit
	err = iter.ForEach(func(c *object.Commit) error {
		if len(out) == limit {
			return storer.ErrStop
		}
		entry := commit{message: c.Message, files: make(map[string]string)}
		files, err := c.Files()
		if err != nil {
			return err
		}
		err = files.ForEach(func(f *object.File) error {
			body, err := f.Contents()
			entry.files[f.Name] = body
			return err
		})
		out = append(out, entry)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// expect checks the messages of all commits, oldest first, and the files in the
// last one.
func (h *harness) expect(files map[string]string, messages ...string) {
	h.t.Helper()
	log := h.log()
	var got []string
	for _, c := range log {
		got = append(got, c.message)
	}
	slices.Reverse(got)
	if !slices.Equal(got, messages) {
		h.t.Fatalf("messages %q\nwant %q", got, messages)
	}
	if !maps.Equal(log[0].files, files) {
		h.t.Fatalf("files %q\nwant %q", log[0].files, files)
	}
}

func TestEveryChangeIsACommit(t *testing.T) {
	h := newHarness(t, map[string]string{
		"a.md": "a", "dir/b.md": "b", "image.png": binary, ".obsidian/app.json": "{}", "large.md": strings.Repeat("x", MaxTextSize+1),
	}, func(opts *Options) { opts.Debounce = 200 * time.Millisecond }) // a rename is two changes
	h.settled()
	want := map[string]string{"a.md": "a", "dir/b.md": "b", ".obsidian/app.json": "{}"}
	messages := []string{"reconcile: 3 files\n\nupdate .obsidian/app.json\nupdate a.md\nupdate dir/b.md\n"}
	h.expect(want, messages...)
	if info, err := os.Stat(h.opts.Repo); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("the notes are in a repository with mode %v, %v", info.Mode(), err)
	}

	step := func(message string, change func()) {
		t.Helper()
		change()
		h.settled()
		messages = append(messages, message)
		h.expect(want, messages...)
	}
	step("sync: update a.md\n", func() { h.set("a.md", "a2"); want["a.md"] = "a2" })
	step("sync: delete a.md\n", func() {
		if err := h.server.DeleteFile("a.md"); err != nil {
			t.Fatal(err)
		}
		delete(want, "a.md")
	})
	step("api: update new.md\n", func() { h.call(http.MethodPut, "/api/notes/new.md", "n", ""); want["new.md"] = "n" })
	step("api: update new.md\n", func() { h.call(http.MethodPost, "/api/append/new.md", "m", ""); want["new.md"] = "n\nm" })
	step("api: 2 files\n\nupdate moved/x.md\ndelete new.md\n", func() {
		h.call(http.MethodPost, "/api/rename", `{"from": "new.md", "to": "moved/x.md"}`, "new.md")
		want["moved/x.md"] = want["new.md"]
		delete(want, "new.md")
	})
	step("api: delete moved/x.md\n", func() {
		h.call(http.MethodDelete, "/api/notes/moved/x.md", "", "moved/x.md")
		delete(want, "moved/x.md")
	})

	step("sync: leave out dir/b.md\n", func() { h.set("dir/b.md", "\xff"); delete(want, "dir/b.md") })
	step("sync: update dir/b.md\n", func() { h.set("dir/b.md", "text"); want["dir/b.md"] = "text" })
	step("sync: update large.md\n", func() { h.set("large.md", "small"); want["large.md"] = "small" })
	h.set("image.png", binary+"2")
	h.settled()
	h.expect(want, messages...)

	// The status is in the reply of the API.
	status := h.worker.Status()
	reply := h.call(http.MethodGet, "/api/status", "", "")
	if !strings.Contains(reply, `"journal": {`) || !strings.Contains(reply, `"commit": "`+status.Commit+`"`) || status.Commit == "" ||
		!status.Enabled || status.CommitTime.IsZero() || status.LastError != "" || status.Stopped != "" || status.Push != nil {
		t.Fatalf("%+v\n%s", status, reply)
	}
}

func TestAllFiles(t *testing.T) {
	large := strings.Repeat("x", MaxTextSize+1)
	h := newHarness(t, map[string]string{"a.md": "a", "image.png": binary, "large.md": large}, func(opts *Options) { opts.All = true })
	h.settled()
	h.set("image.png", binary+"2")
	h.settled()
	h.expect(map[string]string{"a.md": "a", "image.png": binary + "2", "large.md": large},
		"reconcile: 3 files\n\nupdate a.md\nupdate image.png\nupdate large.md\n", "sync: update image.png\n")

	// Without the flag again, they are left out.
	h.stop()
	h.opts.All = false
	h.start()
	h.settled()
	if got := h.log()[0]; got.message != "reconcile: 2 files\n\nleave out image.png\nleave out large.md\n" || len(got.files) != 1 {
		t.Fatalf("%q", got)
	}
}

func TestBurstIsOneCommit(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "a"}, func(opts *Options) { opts.Debounce = time.Second })
	h.settled()
	h.call(http.MethodPut, "/api/notes/mine.md", "m", "")
	want := map[string]string{"a.md": "a", "mine.md": "m"}
	for i := range 30 {
		path := fmt.Sprintf("n%02d.md", i)
		h.set(path, "first")
		h.set(path, "second")
		want[path] = "second"
	}
	h.settled()
	log := h.log()
	if len(log) != 2 || !strings.HasPrefix(log[0].message, "api+sync: 31 files\n\napi: update mine.md\nsync: update n00.md\n") || !maps.Equal(log[0].files, want) {
		t.Fatalf("%q", log)
	}
}

func TestConstantChangesAreCommitted(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "a"}, func(opts *Options) { opts.Debounce, opts.MaxDelay = time.Hour, 200*time.Millisecond })
	h.compared()
	h.set("a.md", "a2")
	h.eventually("a commit after MaxDelay", func() bool { return len(h.log()) == 2 })
}

func TestTooManyChangesAreCompared(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "a"}, func(opts *Options) { opts.Debounce, opts.MaxPending = 300*time.Millisecond, 3 })
	h.settled()
	for i := range 10 {
		h.set(fmt.Sprint(i, ".md"), "x")
	}
	h.settled()
	log := h.log()
	if len(log[0].files) != 11 || !slices.ContainsFunc(log[:len(log)-1], func(c commit) bool { return strings.HasPrefix(c.message, "reconcile: ") }) {
		t.Fatalf("%q", log)
	}
}

func TestChangesWhileStopped(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "a", "b.md": "b", "c.md": "c"}, nil)
	h.settled()
	h.stop()
	h.set("a.md", "a2")
	h.set("new.md", "n")
	if err := h.server.DeleteFile("b.md"); err != nil {
		t.Fatal(err)
	}
	h.start()
	h.settled()
	want := map[string]string{"a.md": "a2", "c.md": "c", "new.md": "n"}
	messages := []string{
		"reconcile: 3 files\n\nupdate a.md\nupdate b.md\nupdate c.md\n",
		"reconcile: 3 files\n\nupdate a.md\nupdate new.md\ndelete b.md\n",
	}
	h.expect(want, messages...)
	h.stop()
	h.start()
	h.settled()
	h.expect(want, messages...) // nothing to do
}

// A file that is not in the mirror for now has not been deleted from the vault.
func TestUnavailableFileStaysInTheJournal(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "a", "b.md": "b"}, nil)
	h.settled()
	h.stop()
	makeWritable(h.vault)
	if err := os.Remove(filepath.Join(h.vault, ".ob1", "api-cache", "files", "a.md")); err != nil {
		t.Fatal(err)
	}
	h.server.SetHook(func(ev testserver.Event) testserver.Fault {
		if ev.Op == "pull" {
			return testserver.Fault{Reply: `{"err":"boom"}`}
		}
		return testserver.Fault{}
	})
	h.start()
	h.settled()
	if _, err := h.manager.ReadFile("a.md"); err == nil {
		t.Fatal("a.md is available, so this test checks nothing")
	}
	h.expect(map[string]string{"a.md": "a", "b.md": "b"}, "reconcile: 2 files\n\nupdate a.md\nupdate b.md\n")
}

// On macOS, these files are not both in the mirror folder.
func TestNamesThatCollide(t *testing.T) {
	files := map[string]string{"Dir/Note.md": "1", "dir/note.md": "2", "caf\u00e9.md": "3", "cafe\u0301.md": "4"}
	h := newHarness(t, files, nil)
	h.settled()
	h.expect(files, "reconcile: 4 files\n\nupdate Dir/Note.md\nupdate cafe\u0301.md\nupdate caf\u00e9.md\nupdate dir/note.md\n")
	h.set("dir/note.md", "two")
	h.settled()
	if err := h.server.RenameFile("caf\u00e9.md", "other.md"); err != nil {
		t.Fatal(err)
	}
	h.settled()
	h.stop()
	h.start()
	h.settled()
	log := h.log()
	want := map[string]string{"Dir/Note.md": "1", "dir/note.md": "two", "other.md": "3", "cafe\u0301.md": "4"}
	if !maps.Equal(log[0].files, want) || strings.HasPrefix(log[0].message, "reconcile") {
		t.Fatalf("%q", log)
	}
}

func TestPathsThatGitCannotHave(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "a", ".git/config": "x"}, nil)
	h.settled()
	h.set(".git/config", "y")
	h.set("a.md", "a2")
	h.settled()
	if got := h.log()[0].files; !maps.Equal(got, map[string]string{"a.md": "a2"}) || h.worker.Status().LastError != "" {
		t.Fatalf("%q, status %+v", got, h.worker.Status())
	}
}

func TestUnwritableRepository(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("file modes do not stop root")
	}
	h := newHarness(t, map[string]string{"a.md": "a"}, nil)
	h.settled()
	objects := filepath.Join(h.opts.Repo, "objects")
	if err := os.Chmod(objects, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(objects, 0o700)
	h.call(http.MethodPut, "/api/notes/mine.md", "m", "")
	h.set("theirs.md", "t")
	h.eventually("the error is in the status", func() bool {
		status := h.worker.Status()
		return strings.Contains(status.LastError, "permission denied") && status.Stopped == "" && !status.RetryAt.IsZero()
	})
	h.set("a.md", "a2")
	h.eventually("syncing goes on", func() bool { return h.call(http.MethodGet, "/api/notes/a.md", "", "") == "a2" })
	h.call(http.MethodPut, "/api/notes/mine.md", "m2", "mine.md")
	if reply := h.call(http.MethodGet, "/api/status", "", ""); !strings.Contains(reply, `"state": "live"`) || !strings.Contains(reply, "permission denied") {
		t.Fatal(reply)
	}
	if n := len(h.log()); n != 1 {
		t.Fatalf("%d commits", n)
	}

	if err := os.Chmod(objects, 0o700); err != nil {
		t.Fatal(err)
	}
	h.settled()
	if got := h.log()[0].files; !maps.Equal(got, map[string]string{"a.md": "a2", "mine.md": "m2", "theirs.md": "t"}) {
		t.Fatalf("%q", got)
	}
	if status := h.worker.Status(); status.LastError != "" {
		t.Fatalf("%+v", status)
	}
}

func TestRepositoryThatIsNotThere(t *testing.T) {
	var disk string
	h := newHarness(t, map[string]string{"a.md": "a"}, func(opts *Options) {
		disk = filepath.Join(filepath.Dir(opts.Repo), "disk")
		opts.Repo = filepath.Join(disk, "journal.git")
	})
	h.eventually("the error is in the status", func() bool { return strings.Contains(h.worker.Status().LastError, "no such file") })
	h.synced()
	h.call(http.MethodPut, "/api/notes/mine.md", "m", "")
	if _, err := os.Stat(disk); err == nil {
		t.Fatal("the parent folder was created")
	}
	if err := os.Mkdir(disk, 0o700); err != nil {
		t.Fatal(err)
	}
	h.eventually("the journal is up to date", func() bool { return !h.worker.Status().ReconcilePending })
	h.expect(map[string]string{"a.md": "a", "mine.md": "m"}, "reconcile: 2 files\n\nupdate a.md\nupdate mine.md\n")
}

// listing returns the names of all files and folders, with the contents of the files.
func listing(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	err := filepath.WalkDir(dir, func(name string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && name == dir {
			return nil
		}
		if err != nil || entry.IsDir() {
			out[name] = ""
			return err
		}
		body, err := os.ReadFile(name)
		out[name] = string(body)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A restore of the repository can take a while, and the API starts before it is done.
func TestHalfRestoredRepository(t *testing.T) {
	branch := filepath.Join("refs", "heads", filepath.FromSlash(testBranch))
	for _, tc := range []struct {
		name    string
		missing []string // in the repository
		gc      bool     // after the first commit
		stopped bool     // else there is only an error
	}{
		{"nothing", []string{"."}, false, true},
		{"no refs", []string{"refs"}, false, true},
		{"only objects", []string{"refs", "HEAD", "config"}, false, true},
		{"no config", []string{"config"}, false, true},
		{"no HEAD", []string{"HEAD"}, false, true},
		{"no branch", []string{branch}, false, true},
		{"an older branch", []string{branch}, true, true},
		{"no objects", []string{"objects/*/*"}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, map[string]string{"a.md": "a", "dir/b.md": "b"}, nil)
			h.settled()
			if tc.gc {
				if _, err := exec.LookPath("git"); err != nil {
					t.Skip("git not installed")
				}
				if out, err := exec.Command("git", "--git-dir", h.opts.Repo, "pack-refs", "--all").CombinedOutput(); err != nil {
					t.Fatalf("%v: %s", err, out)
				}
			}
			h.set("a.md", "a2")
			h.settled()
			h.stop()
			backup := h.opts.Repo + ".backup"
			if err := os.CopyFS(backup, os.DirFS(h.opts.Repo)); err != nil {
				t.Fatal(err)
			}
			for _, pattern := range tc.missing {
				names, _ := filepath.Glob(filepath.Join(h.opts.Repo, pattern))
				for _, name := range names {
					if err := os.RemoveAll(name); err != nil {
						t.Fatal(err)
					}
				}
			}
			before := listing(t, h.opts.Repo)

			h.start() // fails the test if the API would not start
			h.synced()
			h.call(http.MethodPut, "/api/notes/new.md", "n", "")
			h.eventually("a few attempts", func() bool {
				h.worker.mu.Lock()
				defer h.worker.mu.Unlock()
				return h.worker.failures > 3
			})
			status := h.worker.Status()
			if status.LastError == "" || (status.Stopped != "") != tc.stopped || tc.stopped && !strings.Contains(status.Stopped, "a part of the repository is missing") {
				t.Fatalf("%+v", status)
			}
			if reply := h.call(http.MethodGet, "/api/status", "", ""); !strings.Contains(reply, `"state": "live"`) || !strings.Contains(reply, `"last_error": "`) {
				t.Fatal(reply)
			}
			if after := listing(t, h.opts.Repo); !maps.Equal(after, before) {
				t.Fatalf("the repository has changed: %d and %d entries", len(before), len(after))
			}

			// The rest arrives.
			if err := os.RemoveAll(h.opts.Repo); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(backup, h.opts.Repo); err != nil {
				t.Fatal(err)
			}
			h.settled()
			h.expect(map[string]string{"a.md": "a2", "dir/b.md": "b", "new.md": "n"},
				"reconcile: 2 files\n\nupdate a.md\nupdate dir/b.md\n", "sync: update a.md\n", "reconcile: update new.md\n")
			if status := h.worker.Status(); status.Stopped != "" || status.LastError != "" {
				t.Fatalf("%+v", status)
			}
		})
	}
}

// Whoever really wants to begin again has to say so.
func TestNewHistory(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "a"}, nil)
	h.settled()
	h.stop()
	if err := os.RemoveAll(h.opts.Repo); err != nil {
		t.Fatal(err)
	}
	h.start()
	record := filepath.Join(h.vault, ".ob1", "git-journal.json")
	h.eventually("the journal says why it does nothing", func() bool { return strings.Contains(h.worker.Status().Stopped, record) })
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	h.settled()
	h.expect(map[string]string{"a.md": "a"}, "reconcile: update a.md\n")

	// Another repository is new.
	h.stop()
	h.opts.Repo += "2"
	h.start()
	h.settled()
}

// The remote is in the config of the repository, which can come back later.
func TestRemoteThatIsNotRestored(t *testing.T) {
	remote := bareRemote(t)
	h := newHarness(t, map[string]string{"a.md": "a"}, nil)
	h.settled()
	h.stop()
	config := filepath.Join(h.opts.Repo, "config")
	before, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	h.opts.PushRemote = "nas"
	h.start()
	h.eventually("the error is in the status", func() bool {
		return strings.Contains(h.worker.Status().LastError, `"nas" is not in the repository config`)
	})
	if err := os.WriteFile(config, append(before, fmt.Sprintf("[remote \"nas\"]\n\turl = %s\n", remote)...), 0o600); err != nil {
		t.Fatal(err)
	}
	h.eventually("the journal is open", func() bool { return h.worker.Status().Push != nil && h.worker.Status().LastError == "" })

	// A wrong setting is still refused, whatever the repository looks like.
	if err := os.RemoveAll(filepath.Join(h.opts.Repo, "refs")); err != nil {
		t.Fatal(err)
	}
	opts := h.opts
	opts.PushRemote = "foo://host/x"
	worker, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Close()
	if err := worker.Open(); !errors.Is(err, gitjournal.ErrInvalidOptions) {
		t.Fatalf("an unsupported remote: %v", err)
	}
}

func TestBranchMovedByOthers(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "a"}, nil)
	h.settled()
	before := h.worker.Status().Commit
	other, err := gitjournal.Open(gitjournal.Options{Path: h.opts.Repo, Branch: testBranch})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Record(context.Background(), []gitjournal.Change{{Path: "foreign", Body: []byte("f")}}, "foreign"); err != nil {
		t.Fatal(err)
	}

	h.set("a.md", "a2")
	h.eventually("the journal stops", func() bool { return strings.Contains(h.worker.Status().Stopped, "something else moved the branch") })
	h.call(http.MethodPut, "/api/notes/mine.md", "m", "")
	if reply := h.call(http.MethodGet, "/api/status", "", ""); !strings.Contains(reply, `"state": "live"`) || !strings.Contains(reply, `"stopped": "something`) {
		t.Fatal(reply)
	}
	if log := h.log(); len(log) != 2 || log[0].message != "foreign\n" {
		t.Fatalf("%q", log)
	}

	repo, err := git.PlainOpen(h.opts.Repo)
	if err != nil {
		t.Fatal(err)
	}
	ref := plumbing.NewHashReference(plumbing.NewBranchReferenceName(testBranch), plumbing.NewHash(before))
	if err := repo.Storer.SetReference(ref); err != nil {
		t.Fatal(err)
	}
	h.settled()
	if log := h.log(); len(log) != 2 || !maps.Equal(log[0].files, map[string]string{"a.md": "a2", "mine.md": "m"}) || h.worker.Status().Stopped != "" {
		t.Fatalf("%q, status %+v", log, h.worker.Status())
	}
}

func TestBranchCheckedOut(t *testing.T) {
	var head string
	h := newHarness(t, map[string]string{"a.md": "a"}, func(opts *Options) {
		opts.Repo = filepath.Join(filepath.Dir(opts.Repo), "work")
		if _, err := git.PlainInit(opts.Repo, false); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(opts.Repo, "mine.txt"), []byte("mine"), 0o644); err != nil {
			t.Fatal(err)
		}
		head = filepath.Join(opts.Repo, ".git", "HEAD")
		if err := os.WriteFile(head, []byte("ref: refs/heads/"+testBranch+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	h.eventually("the journal says why it does nothing", func() bool { return strings.Contains(h.worker.Status().Stopped, "checked out") })
	h.synced()
	h.call(http.MethodPut, "/api/notes/mine.md", "m", "")
	if log := h.log(); len(log) != 0 {
		t.Fatalf("%q", log)
	}
	if err := os.WriteFile(head, []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.settled()
	h.expect(map[string]string{"a.md": "a", "mine.md": "m"}, "reconcile: 2 files\n\nupdate a.md\nupdate mine.md\n")
	entries, err := os.ReadDir(h.opts.Repo)
	if err != nil || len(entries) != 2 {
		t.Fatalf("the worktree has changed: %v, %v", entries, err)
	}
}

func bareRemote(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	path := filepath.Join(t.TempDir(), "remote.git")
	if _, err := git.PlainInit(path, true); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPush(t *testing.T) {
	remote := bareRemote(t)
	h := newHarness(t, map[string]string{"a.md": "a"}, func(opts *Options) { opts.PushRemote, opts.PushInterval = remote, 20*time.Millisecond })
	h.set("a.md", "a2")
	h.settled()
	h.eventually("everything is pushed", func() bool { return h.worker.Status().Push.State == PushDone })
	if got := readLog(t, remote, 1000); len(got) != len(h.log()) || got[0].files["a.md"] != "a2" {
		t.Fatalf("%q", got)
	}
	if push := h.worker.Status().Push; push.Remote != remote || push.LastPush.IsZero() || push.LastError != "" {
		t.Fatalf("%+v", push)
	}

	if err := os.Rename(remote, remote+".away"); err != nil {
		t.Fatal(err)
	}
	h.call(http.MethodPut, "/api/notes/mine.md", "m", "")
	h.settled()
	h.eventually("the push fails", func() bool { return h.worker.Status().Push.State == PushFailing })
	if status := h.worker.Status(); status.Push.LastError == "" || status.LastError != "" || h.log()[0].files["mine.md"] != "m" {
		t.Fatalf("%+v", status)
	}
}

func TestShutdownRecordsAndPushes(t *testing.T) {
	remote := bareRemote(t)
	h := newHarness(t, map[string]string{"a.md": "a"}, func(opts *Options) {
		opts.Debounce, opts.MaxDelay = time.Hour, time.Hour
		opts.PushRemote, opts.PushInterval = remote, time.Hour
	})
	h.compared()
	h.call(http.MethodPut, "/api/notes/mine.md", "m", "")
	if n := len(h.log()); n != 1 {
		t.Fatalf("%d commits before the end", n)
	}
	h.stop()
	want := map[string]string{"a.md": "a", "mine.md": "m"}
	h.expect(want, "reconcile: update a.md\n", "api: update mine.md\n")
	if log := readLog(t, remote, 1000); len(log) != 2 || !maps.Equal(log[0].files, want) {
		t.Fatalf("on the remote: %q", log)
	}
}

// The engine can report a write that was in progress only while it closes.
func TestChangesAfterStop(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "a"}, func(opts *Options) { opts.Debounce = time.Hour })
	h.compared()
	h.worker.Stop()
	h.call(http.MethodPut, "/api/notes/mine.md", "m", "")
	h.stop()
	h.expect(map[string]string{"a.md": "a", "mine.md": "m"}, "reconcile: update a.md\n", "api: update mine.md\n")
}

// slowSource never gets done with reading.
type slowSource struct{ reading chan struct{} }

func (s *slowSource) WaitSynced(context.Context) error { return nil }
func (s *slowSource) Entries() []syncengine.Entry {
	entries := make([]syncengine.Entry, 1000)
	for i := range entries {
		entries[i].Path = fmt.Sprint(i)
	}
	return entries
}

func (s *slowSource) Read(path string) (syncengine.File, error) {
	select {
	case s.reading <- struct{}{}:
	default:
	}
	time.Sleep(20 * time.Millisecond)
	return syncengine.File{Path: path, Body: []byte(path)}, nil
}

func TestStopAndObserveDoNotWaitForLongWork(t *testing.T) {
	dir := t.TempDir()
	worker, err := New(Options{Repo: filepath.Join(dir, "repo"), Branch: testBranch, VaultDir: dir + "/vault", FlushLimit: 50 * time.Millisecond})
	if err == nil {
		err = worker.Open()
	}
	if err != nil {
		t.Fatal(err)
	}
	source := &slowSource{reading: make(chan struct{}, 1)}
	worker.Start(source)
	<-source.reading
	started := time.Now()
	worker.Observe([]syncengine.Change{{Path: "1"}})
	if took := time.Since(started); took > time.Second {
		t.Fatalf("Observe took %s", took)
	}
	if status := worker.Status(); !status.ReconcilePending || status.Pending != 1 {
		t.Fatalf("%+v", status)
	}
	worker.Close()
	if took := time.Since(started); took > 5*time.Second {
		t.Fatalf("Close took %s", took)
	}
	if log := readLog(t, filepath.Join(dir, "repo"), 1000); len(log) != 0 {
		t.Fatalf("a commit of only a part: %q", log)
	}
}

func TestOfflineStart(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "a"}, nil)
	h.settled()
	h.stop()
	h.server.SetHook(func(ev testserver.Event) testserver.Fault { return testserver.Fault{Drop: ev.Op == "init"} })
	h.start()
	time.Sleep(100 * time.Millisecond)
	if status := h.worker.Status(); !status.ReconcilePending || status.LastError != "" || status.Commit == "" {
		t.Fatalf("%+v", status)
	}
}

// The files and folders of the mirror are read-only, in both places.
func TestReadOnlyMirror(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no Unix modes")
	}
	for _, tc := range []struct {
		name         string
		file, folder fs.FileMode
	}{
		{"in .ob1", 0o400, 0o500},
		{"--mirror", 0o444, 0o555},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, map[string]string{"dir/sub/a.md": "a", "b.md": "b"}, nil)
			mirror := filepath.Join(h.vault, ".ob1", "api-cache", "files")
			if tc.name == "--mirror" {
				h.settled()
				h.stop()
				mirror = filepath.Join(filepath.Dir(h.vault), "mirror")
				h.api.MirrorDir, h.api.MirrorMoved, h.opts.MirrorDir = mirror, true, mirror
				h.start()
			}
			h.settled()
			h.set("dir/sub/a.md", "a2")
			h.set("dir/new.md", "n")
			h.settled()
			for name, want := range map[string]fs.FileMode{"dir": tc.folder, "dir/sub": tc.folder, "dir/sub/a.md": tc.file, "dir/new.md": tc.file} {
				if info, err := os.Stat(filepath.Join(mirror, name)); err != nil || info.Mode().Perm() != want {
					t.Errorf("%s: %v, %v, want mode %v", name, info, err, want)
				}
			}
			h.stop()
			h.start()
			h.settled()
			log := h.log()
			if want := map[string]string{"dir/sub/a.md": "a2", "dir/new.md": "n", "b.md": "b"}; !maps.Equal(log[0].files, want) || !strings.HasPrefix(log[0].message, "sync: ") {
				t.Fatalf("%q", log)
			}
		})
	}
}

func TestEditAndFolderDelete(t *testing.T) {
	h := newHarness(t, map[string]string{"dir/a.md": "one two", "b.md": "b"}, nil)
	h.settled()
	h.call(http.MethodPost, "/api/edit/dir/a.md", `{"old": "two", "new": "2"}`, "")
	h.settled()
	h.call(http.MethodDelete, "/api/notes/dir/a.md", "", "dir/a.md")
	h.settled()
	h.call(http.MethodDelete, "/api/notes/dir", "", "")
	h.synced()
	h.set("b.md", "b2")
	h.settled()
	// Git has no empty folders, so the deletion of one is not a commit.
	h.expect(map[string]string{"b.md": "b2"}, "reconcile: 2 files\n\nupdate b.md\nupdate dir/a.md\n",
		"api: update dir/a.md\n", "api: delete dir/a.md\n", "sync: update b.md\n")
}

// Another device changes a note just before the server stores a change of the API. An edit
// is repaired, and the journal gets the result. A PUT replaces the other version, which is
// never in the mirror, so the journal does not have it either. The hint of the API only
// promises the version history in Obsidian.
func TestConcurrentChange(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "first\nsecond\n"}, func(opts *Options) { opts.Debounce = 200 * time.Millisecond })
	h.settled()
	theirs := func(body string) {
		var once sync.Once
		h.server.SetHook(func(ev testserver.Event) testserver.Fault {
			if ev.Path != "a.md" || ev.Op != "chunk" {
				return testserver.Fault{}
			}
			return testserver.Fault{Before: func() { once.Do(func() { h.set("a.md", body) }) }}
		})
	}
	theirs("their first\nsecond\n")
	if reply := h.call(http.MethodPost, "/api/edit/a.md", `{"old": "second", "new": "mine"}`, ""); !strings.Contains(reply, `"merged_with_concurrent_change": true`) {
		t.Fatal(reply)
	}
	h.settled()
	if got := h.log()[0]; got.files["a.md"] != "their first\nmine\n" || got.message != "api: update a.md\n" {
		t.Fatalf("%q", got)
	}

	theirs("replaced")
	reply := h.call(http.MethodPut, "/api/notes/a.md", "mine", "a.md")
	if !strings.Contains(reply, `"overwrote"`) || !strings.Contains(reply, "version history of the note in Obsidian") || strings.Contains(reply, "journal") {
		t.Fatal(reply)
	}
	h.settled()
	log := h.log()
	if log[0].files["a.md"] != "mine" || log[0].message != "api: update a.md\n" {
		t.Fatalf("%q", log)
	}
	for _, c := range log {
		if c.files["a.md"] == "replaced" {
			t.Fatalf("the journal has the replaced version: %q", log)
		}
	}
}

func TestReadOnlyAPI(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "a"}, nil)
	h.settled()
	h.stop()
	var err error
	if h.api.Writes, err = apiserver.NewWriteLimit(true, nil); err != nil {
		t.Fatal(err)
	}
	h.start()
	h.settled()
	h.set("a.md", "a2")
	h.settled()
	reply := h.call(http.MethodGet, "/api/status", "", "")
	if !strings.Contains(reply, `"writes": "none"`) || !strings.Contains(reply, `"commit": "`+h.worker.Status().Commit+`"`) {
		t.Fatal(reply)
	}
	h.expect(map[string]string{"a.md": "a2"}, "reconcile: update a.md\n", "sync: update a.md\n")
}

// A file can be deleted from the vault while the mirror does not have it.
func TestUnavailableFileIsDeleted(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "a", "b.md": "b"}, nil)
	h.settled()
	h.stop()
	makeWritable(h.vault)
	if err := os.Remove(filepath.Join(h.vault, ".ob1", "api-cache", "files", "a.md")); err != nil {
		t.Fatal(err)
	}
	h.server.SetHook(func(ev testserver.Event) testserver.Fault {
		if ev.Op == "pull" {
			return testserver.Fault{Reply: `{"err":"boom"}`}
		}
		return testserver.Fault{}
	})
	h.start()
	h.settled()
	if err := h.server.DeleteFile("a.md"); err != nil {
		t.Fatal(err)
	}
	h.settled()
	h.expect(map[string]string{"b.md": "b"}, "reconcile: 2 files\n\nupdate a.md\nupdate b.md\n", "sync: delete a.md\n")
}
