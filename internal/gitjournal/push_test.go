package gitjournal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"
)

// bareRemote creates an empty remote. Pushing to a local path needs git.
func bareRemote(t testing.TB) string {
	t.Helper()
	needGit(t)
	path := filepath.Join(t.TempDir(), "remote.git")
	must(git.PlainInit(path, true))(t)
	return path
}

func waitFor(t testing.TB, j *Journal, what string, cond func(Status) bool) Status {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if st := j.Status(); cond(st) {
			return st
		}
	}
	t.Fatalf("timeout waiting for %s; status %+v", what, j.Status())
	return Status{}
}

func pushed(st Status) bool { return !st.PushPending }

func TestPush(t *testing.T) {
	remote := bareRemote(t)
	path := filepath.Join(t.TempDir(), "repo")
	opts := Options{Path: path, PushRemote: remote, PushInterval: 300 * time.Millisecond}
	j := openTest(t, opts)
	if st := j.Status(); !st.Push || st.PushPending {
		t.Errorf("status before the first commit: %+v", st)
	}
	big := strings.Repeat("0123456789", pushLoadLimit)
	must(j.Record(ctx, []Change{up("a/a", "1"), up("big", big)}, ""))(t)
	if st := j.Status(); !st.PushPending {
		t.Errorf("not pending: %+v", st)
	}
	waitFor(t, j, "first push", pushed)
	wantContent(t, remote, map[string]string{"a/a": "1", "big": big})

	// Commits within the interval share one push.
	first := j.Status().PushTime
	for i := range 5 {
		must(j.Record(ctx, []Change{up("a/b", fmt.Sprint(i)), up("copy", big)}, ""))(t)
	}
	st := waitFor(t, j, "second push", pushed)
	if d := st.PushTime.Sub(first); d < opts.PushInterval {
		t.Errorf("pushed again after %v", d)
	}
	want := map[string]string{"a/a": "1", "a/b": "4", "big": big, "copy": big}
	wantContent(t, remote, want)
	if n := countCommits(t, remote, testBranch); n != 6 {
		t.Errorf("%d commits on the remote", n)
	}

	// Close does not wait for the interval.
	must(j.Record(ctx, []Change{del("big"), del("a/a")}, ""))(t)
	if err := j.Close(ctx); err != nil {
		t.Fatal(err)
	}
	wantContent(t, remote, map[string]string{"a/b": "4", "copy": big})
	fsck(t, remote)
}

// TestPushOnlyNew checks that a push sends the new objects and nothing else.
func TestPushOnlyNew(t *testing.T) {
	path := filepath.Join(t.TempDir(), "repo")
	j := openTest(t, Options{Path: path})
	old := seed(t, j, vault(300))
	must(j.Record(ctx, []Change{up("area 0/topic 1/note 40.md", "x")}, ""))(t)
	must(j.Record(ctx, []Change{up("area 0/new.md", "y")}, ""))(t)
	hashes := must(j.store.missing(ctx, j.tip, plumbing.NewHash(old.Commit)))(t)
	// Commit, top folder, area, topic, note; then commit, top folder, area, note.
	if len(hashes) != 9 {
		t.Errorf("%d objects", len(hashes))
	}
	if _, err := j.store.missing(ctx, plumbing.NewHash(old.Commit), j.tip); !errors.Is(err, ErrPushRejected) {
		t.Errorf("remote ahead: %v", err)
	}
}

// TestPushConfiguredRemote uses a remote by name, with a relative path and an
// existing branch, and checks that nothing else in the repository changes.
func TestPushConfiguredRemote(t *testing.T) {
	remote := bareRemote(t)
	path := filepath.Join(filepath.Dir(remote), "work")
	os.Mkdir(path, 0o755)
	runGit(t, path, "init", "-q", "-b", "main")
	runGit(t, path, "remote", "add", "origin", "https://invalid.invalid/x")
	runGit(t, path, "config", "remote.origin.pushurl", "../remote.git")
	runGit(t, path, "commit", "-q", "--allow-empty", "-m", "x")
	opts := Options{Path: path, PushRemote: "origin", PushInterval: time.Millisecond}
	j := openTest(t, opts)
	must(j.Record(ctx, []Change{up("a", "1")}, ""))(t)
	waitFor(t, j, "push", pushed)
	wantContent(t, remote, map[string]string{"a": "1"})
	if got := runGit(t, remote, "for-each-ref", "--format=%(refname)"); got != "refs/heads/"+testBranch {
		t.Errorf("remote refs: %s", got)
	}
	if got := runGit(t, path, "for-each-ref", "--format=%(refname)"); got != "refs/heads/main\nrefs/heads/"+testBranch {
		t.Errorf("local refs: %s", got)
	}
}

func TestPushFailureAndRecovery(t *testing.T) {
	remote := bareRemote(t)
	away := remote + ".away"
	if err := os.Rename(remote, away); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "repo")
	opts := Options{Path: path, PushRemote: remote, PushInterval: 10 * time.Millisecond, PushMaxBackoff: 50 * time.Millisecond}
	j := openTest(t, opts)
	must(j.Record(ctx, []Change{up("a", "1")}, ""))(t)
	waitFor(t, j, "failure", func(st Status) bool { return st.PushError != "" })
	must(j.Record(ctx, []Change{up("a", "2")}, ""))(t) // not affected
	if st := j.Status(); st.PushRejected || !st.PushPending || st.Error != "" {
		t.Errorf("status %+v", st)
	}
	if err := os.Rename(away, remote); err != nil {
		t.Fatal(err)
	}
	st := waitFor(t, j, "recovery", pushed)
	if st.PushError != "" || st.PushTime.IsZero() {
		t.Errorf("status %+v", st)
	}
	wantContent(t, remote, map[string]string{"a": "2"})

	// Commits that Close could not push are pushed after the next Open.
	if err := os.Rename(remote, away); err != nil {
		t.Fatal(err)
	}
	must(j.Record(ctx, []Change{up("a", "3")}, ""))(t)
	if err := j.Close(ctx); err == nil {
		t.Error("Close did not report unpushed commits")
	}
	if err := os.Rename(away, remote); err != nil {
		t.Fatal(err)
	}
	j = openTest(t, opts)
	waitFor(t, j, "push after Open", pushed)
	wantContent(t, remote, map[string]string{"a": "3"})
}

func TestPushRejected(t *testing.T) {
	remote := bareRemote(t)
	other := openTest(t, Options{Path: remote})
	must(other.Record(ctx, []Change{up("theirs", "1")}, ""))(t)

	path := filepath.Join(t.TempDir(), "repo")
	j := openTest(t, Options{Path: path, PushRemote: remote, PushInterval: time.Millisecond})
	must(j.Record(ctx, []Change{up("ours", "1")}, ""))(t)
	st := waitFor(t, j, "rejection", func(st Status) bool { return st.PushRejected })
	if !st.PushPending || st.PushError != ErrPushRejected.Error() {
		t.Errorf("status %+v", st)
	}
	for i := range 3 { // recording goes on
		must(j.Record(ctx, []Change{up("ours", fmt.Sprint("more ", i))}, ""))(t)
	}
	if st := j.Status(); !st.PushRejected || st.Error != "" {
		t.Errorf("status %+v", st)
	}
	wantContent(t, remote, map[string]string{"theirs": "1"})
	if err := j.Close(ctx); err == nil {
		t.Error("Close did not report the rejection")
	}
}

// TestPushHangs uses servers that accept a connection and never answer.
func TestPushHangs(t *testing.T) {
	l := must(net.Listen("tcp", "127.0.0.1:0"))(t)
	defer l.Close()
	open := make(chan net.Conn, 100)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			open <- c // keeps it open
		}
	}()
	path := filepath.Join(t.TempDir(), "repo")
	remote := "http://" + l.Addr().String() + "/x"

	j := openTest(t, Options{Path: path, PushRemote: remote, PushInterval: time.Millisecond, PushTimeout: 50 * time.Millisecond})
	must(j.Record(ctx, []Change{up("a", "1")}, ""))(t)
	waitFor(t, j, "timeout", func(st Status) bool { return st.PushError != "" })

	j = openTest(t, Options{Path: path, PushRemote: remote, PushInterval: time.Millisecond})
	<-open
	start := time.Now()
	must(j.Record(ctx, []Change{up("a", "2")}, ""))(t) // not blocked
	c, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := j.Close(c); err == nil {
		t.Error("Close did not report unpushed commits")
	}
	if d := time.Since(start); d > cancelGrace+3*time.Second {
		t.Errorf("Close took %v", d)
	}
}

func TestPushErrorHidesPassword(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, pw, _ := r.BasicAuth()
		http.Error(w, "bad password "+pw, http.StatusForbidden)
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "repo")
	remote := strings.Replace(srv.URL, "://", "://user:s3cret%2F@", 1) + "/x"
	var logs bytes.Buffer
	j := openTest(t, Options{Path: path, PushRemote: remote, PushInterval: time.Millisecond, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	must(j.Record(ctx, []Change{up("a", "1")}, ""))(t)
	st := waitFor(t, j, "failure", func(st Status) bool { return st.PushError != "" })
	_ = j.Close(ctx) // ends the logging
	if strings.Contains(st.PushError+st.PushRemote+logs.String(), "s3cret") {
		t.Errorf("password in status or log: %+v %s", st, logs.String())
	}
	if !strings.Contains(logs.String(), "cannot push") {
		t.Errorf("not logged: %s", logs.String())
	}

	p := &pusher{endpoint: transport.Endpoint{Protocol: "https", User: "t0ken"}}
	if got := p.redact("get https://t0ken@h/x"); got != "get https://***@h/x" {
		t.Error(got)
	}
}
