package apiserver

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/wojas/ob1/internal/testserver"
)

// These tests run contrib/note against the API.

type noteCommand struct {
	h      *apiHarness
	config string
}

func newNoteCommand(t *testing.T, files map[string][]byte) *noteCommand {
	t.Helper()
	for _, name := range []string{"bash", "curl", "jq", "git"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skip(name + " is required")
		}
	}
	requireRipgrep(t)
	h := newAPIHarness(t, files)
	config := filepath.Join(t.TempDir(), "ob1-api.env")
	n := &noteCommand{h, config}
	n.setup()
	return n
}

// setup writes the configuration, which has another URL after a restart of the API.
func (n *noteCommand) setup() {
	n.h.t.Helper()
	requireNoError(n.h.t, os.WriteFile(n.config, []byte("OB1_SAFE_NOTES_URL="+n.h.httpServer.URL+"\nOB1_SAFE_NOTES_TOKEN="+testAPIToken+"\n"), 0o600))
}

func (n *noteCommand) run(input string, args ...string) (stdout string, stderr string, err error) {
	n.h.t.Helper()
	cmd := exec.Command("../../contrib/note", args...)
	cmd.Env = append(os.Environ(), "NOTE_ENV="+n.config, "NOTE_RECONNECT_WAIT=1", "TMPDIR="+filepath.Dir(n.config))
	cmd.Stdin = strings.NewReader(input)
	var out, errs strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errs
	err = cmd.Run()
	return out.String(), errs.String(), err
}

func (n *noteCommand) ok(want string, input string, args ...string) string {
	n.h.t.Helper()
	stdout, stderr, err := n.run(input, args...)
	if err != nil || !strings.Contains(stdout, want) {
		n.h.t.Fatalf("note %q: %v\n%s%s", args, err, stdout, stderr)
	}
	return stdout
}

func (n *noteCommand) fails(want string, input string, args ...string) {
	n.h.t.Helper()
	stdout, stderr, err := n.run(input, args...)
	if err == nil || stdout != "" || !strings.Contains(stderr, want) {
		n.h.t.Fatalf("note %q: %v\n%s%s", args, err, stdout, stderr)
	}
}

func TestNoteCommands(t *testing.T) {
	n := newNoteCommand(t, map[string][]byte{"Garden/My plan?.md": []byte("# Plan\n- [ ] call Ann\n"), "Garden/b.md": []byte("b\nb\n"), "a.md": []byte("a")})
	const plan = "Garden/My plan?.md"
	if out := n.ok(plan, "", "find", "garden"); out != plan+"\nGarden/b.md\n" {
		t.Fatalf("find: %q", out)
	}
	if out := n.ok("", "", "grep", "CALL"); out != plan+":2: - [ ] call Ann\n" {
		t.Fatalf("grep: %q", out)
	}
	if out := n.ok("", "", "grep", "CALL", "ignore_case=false"); out != "" {
		t.Fatalf("grep: %q", out)
	}
	n.h.put("books/a.md", "---\nstatus: reading\npages: 400\ntext: \"x\\ny.md\"\n---\n", nil).require(t, http.StatusOK)
	if out := n.ok("", "", "query", "where=status=Reading", "missing=rating"); out != "books/a.md\n  status: reading\n  pages: 400\n  text: \"x\\ny.md\"\n" {
		t.Fatalf("query: %q", out)
	}
	if out := n.ok("INCOMPLETE: ", "", "query", "limit=1"); !strings.HasPrefix(out, plan+"\nINCOMPLETE") {
		t.Fatalf("query: %q", out)
	}
	n.fails("name=value", "", "query", "where=status")
	n.ok("books/a.md", "", "query")
	if out := n.ok("", "", "set", "books/a.md", "status=a = b", "pages=5", `tags=["#x", "-y"]`, "n=007", "s=\"5\"", "text=z"); out != "changed: books/a.md\n  status: reading -> a = b\n  pages: 400 -> 5\n  text: \"x\\ny.md\" -> z\n  n: added 007\n  s: added 5\n  tags: added [x, -y]\n" {
		t.Fatalf("set: %q", out)
	}
	n.ok("nothing to change: books/a.md\n", "", "set", "books/a.md", "pages=5")
	n.ok("  text: removed\n", "", "unset", "books/a.md", "text", "-n")
	n.h.get("books/a.md").require(t, http.StatusOK, "---\nstatus: a = b\npages: 5\nn: \"007\"\ns: \"5\"\ntags:\n  - x\n  - -y\n---\n")
	n.fails("given twice", "", "set", "books/a.md", "a=1", "A=2")
	n.fails("NAME=VALUE", "", "set", "books/a.md", "a")
	n.ok("", "", "rm", "books/a.md")
	n.ok("INCOMPLETE: There is more", "", "grep", "b", "path=Garden/b.md", "limit=1")
	n.ok(plan, "", "grep", "call", "files_only=true")
	if out := n.ok("", "", "cat", plan); out != "# Plan\n- [ ] call Ann\n" {
		t.Fatalf("cat: %q", out)
	}
	n.ok("replaced: ", "", "replace", plan, "- [ ] call", "- [x] \"call\"\n")
	n.ok("appended: ", "- more\n", "append", plan)
	n.ok("created: ", "new\n", "new", "new/n.md", "-")
	n.ok("renamed: ", "", "mv", "new/n.md", "moved/n.md")
	n.ok("deleted: new", "", "rm", "new")
	n.ok("deleted: ", "", "rm", "a.md")
	file := strings.TrimSpace(n.ok("", "", "edit", "Garden/b.md"))
	requireNoError(t, os.WriteFile(file, []byte("b\nc\n"), 0o600))
	n.ok("saved: ", "", "save", file)
	requireNoError(t, os.WriteFile(file, []byte("b\nd\n"), 0o600))
	n.ok("saved: ", "", "save", file) // again, with the ETag of the first time
	want := map[string]string{plan: "# Plan\n- [x] \"call\"\n Ann\n- more\n", "Garden/b.md": "b\nd\n", "moved/n.md": "new\n"}
	n.h.requireContents(want)

	n.fails("FAILED 404", "", "cat", "missing.md")
	n.fails("FAILED 409", "", "replace", plan, "nothing", "x")
	n.fails("FAILED 412", "x", "new", "moved/n.md", "-")
	n.fails("no text", "", "new", "empty.md", "-")
	n.fails("FAILED 400", "", "append", plan)
	n.fails("FAILED 409", "", "rm", "Garden")
	n.fails("one by one", "", "mv", "Garden", "x")
	n.fails("is a folder", "", "edit", "Garden")
	n.fails("does not come from", "", "save", n.config)
	n.fails("note find", "", "replace", plan, "x")
	n.fails("note find", "", "delete", plan)
	requireNoError(t, os.WriteFile(file, nil, 0o600))
	n.fails("empty", "", "save", file)
	requireNoError(t, os.Chmod(n.config, 0o644))
	n.fails("chmod 600", "", "cat", plan)
	n.h.requireContents(want)
}

func TestNoteWithAWriteLimit(t *testing.T) {
	n := newNoteCommand(t, map[string][]byte{"a.md": []byte("a\n"), "in/b.md": []byte("b\n")})
	file := strings.TrimSpace(n.ok("", "", "edit", "a.md"))
	requireNoError(t, os.WriteFile(file, []byte("x\n"), 0o600))
	changes := [][]string{
		{"append", "a.md"}, {"new", "new.md", "-"}, {"replace", "a.md", "a", "x"}, {"save", file},
		{"mv", "a.md", "in/a.md"}, {"mv", "in/b.md", "b.md"}, {"rm", "a.md"}, {"rm", "in"},
	}
	for _, readOnly := range []bool{true, false} {
		want := "FAILED 403: the API is read-only\n"
		if readOnly {
			n.h.limitWrites(true)
		} else {
			n.h.limitWrites(false, "in")
			want = "FAILED 403: the API may not change "
		}
		n.setup()
		for _, args := range changes {
			n.fails(want, "text\n", args...)
		}
	}
	n.fails(`files inside "in/"`, "text\n", "append", "a.md")
	n.ok("replaced: ", "", "replace", "in/b.md", "b", "c")
	n.h.requireContents(map[string]string{"a.md": "a\n", "in/b.md": "c\n"})
}

func TestNoteWarnsOfRejectedChanges(t *testing.T) {
	n := newNoteCommand(t, map[string][]byte{"a.md": []byte("a\n"), "b.md": []byte("b\n")})
	const warning = "WARNING: "
	if _, stderr, err := n.run("text\n", "append", "b.md"); err != nil || stderr != "" {
		t.Fatalf("%v: %s", err, stderr)
	}
	n.h.tamper("a.md", "direct\n")
	for _, args := range [][]string{{"replace", "a.md", "a", "aa"}, {"append", "a.md"}, {"mv", "a.md", "c.md"}, {"rm", "c.md"}} {
		stdout, stderr, err := n.run("text\n", args...)
		if err != nil || stdout == "" || strings.Count(stderr, warning) != 1 || !strings.Contains(stderr, "directly in the mirror folder") {
			t.Errorf("note %q: %v\n%s%s", args, err, stdout, stderr)
		}
	}
	// A refused change says both.
	n.fails("FAILED 409", "", "replace", "b.md", "none", "x")
	n.fails(warning, "", "replace", "b.md", "none", "x")
	// Reading says nothing.
	for _, args := range [][]string{{"cat", "b.md"}, {"find", "b"}, {"grep", "text"}} {
		if _, stderr, err := n.run("", args...); err != nil || stderr != "" {
			t.Errorf("note %q: %v\n%s", args, err, stderr)
		}
	}
}

func TestNoteSaveMergesWhatOthersWrote(t *testing.T) {
	n := newNoteCommand(t, map[string][]byte{"a.md": []byte("1\n2\n3\n4\n5\n")})
	file := strings.TrimSpace(n.ok("", "", "edit", "a.md"))
	requireNoError(t, os.WriteFile(file, []byte("mine\n2\n3\n4\n5\n"), 0o600))
	requireNoError(t, n.h.remote.SetFileBody("a.md", []byte("1\n2\n3\n4\ntheirs\n")))
	n.h.sync()
	n.fails("without conflicts", "", "save", file)
	n.h.requireContents(map[string]string{"a.md": "1\n2\n3\n4\ntheirs\n"})
	n.ok("saved: a.md", "", "save", file)
	n.h.requireContents(map[string]string{"a.md": "mine\n2\n3\n4\ntheirs\n"})

	requireNoError(t, os.WriteFile(file, []byte("mine 2\n2\n3\n4\ntheirs\n"), 0o600))
	requireNoError(t, n.h.remote.SetFileBody("a.md", []byte("other\n2\n3\n4\ntheirs\n")))
	n.h.sync()
	n.fails("WITH CONFLICT MARKERS", "", "save", file)
	n.fails("conflict markers", "", "save", file)
	n.h.requireContents(map[string]string{"a.md": "other\n2\n3\n4\ntheirs\n"})

	// If git cannot merge, the next save must not replace their version.
	requireNoError(t, os.WriteFile(file, []byte("mine\x00"), 0o600))
	requireNoError(t, n.h.remote.SetFileBody("a.md", []byte("binary\x00")))
	n.h.sync()
	n.fails("cannot merge", "", "save", file)
	n.fails("cannot merge", "", "save", file)
	n.h.requireContents(map[string]string{"a.md": "binary\x00"})
}

func TestNoteRepeatsAfterALostReply(t *testing.T) {
	n := newNoteCommand(t, map[string][]byte{"a.md": []byte("a\n")})
	for _, args := range [][]string{{"append", "a.md"}, {"replace", "a.md", "a", "aa"}} {
		var once sync.Once
		n.h.remote.SetHook(func(ev testserver.Event) (fault testserver.Fault) {
			if ev.Op == "chunk" {
				once.Do(func() { fault = testserver.Fault{LoseReply: true} })
			}
			return fault
		})
		n.ok(": a.md", "b\n", args...)
	}
	n.h.remote.SetHook(nil)
	n.h.requireContents(map[string]string{"a.md": "aa\nb\n"})
}

func TestNoteWarnsOfAReplacedVersion(t *testing.T) {
	n := newNoteCommand(t, map[string][]byte{"a.md": []byte("a\n")})
	n.h.atTheEnd("a.md", func(int) { requireNoError(t, n.h.remote.SetFileBody("a.md", []byte("theirs\n"))) })
	for _, args := range [][]string{{"replace", "a.md", "a", "b"}, {"rm", "a.md"}} {
		stdout, stderr, err := n.run("", args...)
		if err != nil || stdout == "" || !strings.Contains(stderr, "WARNING: Another device changed this note at the same moment") {
			t.Fatalf("note %q: %v\n%s%s", args, err, stdout, stderr)
		}
	}
}
