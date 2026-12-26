package main

import (
	"errors"
	"os"
	"testing"

	"github.com/wojas/ob1/internal/testserver"
)

func TestFailedDownloadLeavesLocalFilesAlone(t *testing.T) {
	server, err := testserver.New(testserver.Options{InitialFiles: map[string][]byte{
		"have.md":  []byte("remote"),
		"new.md":   []byte("remote"),
		"empty.md": {},
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Close)
	cli := newCLIHarness(t, server.APIBaseURL())
	loginAndSetup(t, cli, server)
	cli.write("have.md", "local")

	replies := append([]string{`{"size":0,"pieces":0}`, `{"size":5,"pieces":0}`}, testserver.ErrorReplies...)
	for _, reply := range replies {
		server.SetHook(func(ev testserver.Event) testserver.Fault {
			if ev.Op == "pull" && ev.Path != "empty.md" {
				return testserver.Fault{Reply: reply}
			}
			return testserver.Fault{}
		})
		for _, args := range [][]string{{"pull"}, {"pull", "--merge"}, {"get", "have.md"}, {"get", "new.md"}, {"cat", "new.md"}} {
			result := cli.run(args...)
			result.requireFailure(t)
			if result.stdout != "" {
				t.Fatalf("%v printed %q", args, result.stdout)
			}
			if got := cli.read("have.md"); got != "local" {
				t.Fatalf("%v with reply %s changed have.md to %q", args, reply, got)
			}
			if cli.exists("new.md") {
				t.Fatalf("%v with reply %s created new.md", args, reply)
			}
		}
	}

	server.SetHook(nil)
	cli.run("pull").requireSuccess(t)
	if cli.read("have.md") != "remote" || cli.read("new.md") != "remote" || cli.read("empty.md") != "" {
		t.Fatal("pull did not recover")
	}
}

func (h *cliHarness) write(path string, body string) {
	h.t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func (h *cliHarness) read(path string) string {
	h.t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		h.t.Fatal(err)
	}
	return string(body)
}

func (h *cliHarness) exists(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, os.ErrNotExist)
}

func TestStatePathsAreNeverSynchronized(t *testing.T) {
	statePaths := []string{".ob1/x", ".OB1/x", "a/.ob1/x"}
	const plugin = ".obsidian/plugins/p/main.js"
	remote := map[string][]byte{plugin: []byte("remote"), "note.md": []byte("remote")}
	for _, path := range statePaths {
		remote[path] = []byte("planted")
	}
	server, err := testserver.New(testserver.Options{InitialFiles: remote})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Close)
	cli := newCLIHarness(t, server.APIBaseURL())
	loginAndSetup(t, cli, server)

	// Nothing remote ends up in the state directory.
	for _, args := range [][]string{{"pull"}, {"pull", "--merge"}, append([]string{"get"}, statePaths...)} {
		cli.run(args...).requireSuccess(t)
		for _, path := range statePaths {
			if cli.exists(path) {
				t.Fatalf("%v wrote %s", args, path)
			}
		}
	}

	// Nothing in it is uploaded, moved or removed.
	if err := os.MkdirAll("a/.ob1", 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range statePaths {
		cli.write(path, "secret")
		cli.run("put", path)
		cli.run("put", "a/../"+path)
		cli.run("rm", path)
		cli.run("experimental", "mv", path, "stolen.md").requireFailure(t)
		cli.run("experimental", "mv", "note.md", path).requireFailure(t)
		if body, _ := server.FileBody(path); string(body) != "planted" {
			t.Fatalf("remote %s is now %q", path, body)
		}
		if got := cli.read(path); got != "secret" {
			t.Fatalf("local %s is now %q", path, got)
		}
	}
	if _, exists := server.FileBody("stolen.md"); exists {
		t.Fatal("state file was moved into the vault")
	}

	// Other dot paths still work.
	if got := cli.read(plugin); got != "remote" {
		t.Fatalf("plugin was pulled as %q", got)
	}
	cli.write(plugin, "fixed")
	cli.run("put", plugin).requireSuccess(t)
	if body, _ := server.FileBody(plugin); string(body) != "fixed" {
		t.Fatalf("remote plugin is %q", body)
	}
	cli.run("rm", plugin).requireSuccess(t)
	if _, exists := server.FileBody(plugin); exists {
		t.Fatal("plugin was not removed")
	}
}
