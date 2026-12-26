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
