package main

import (
	"errors"
	"os"
	"strings"
	"sync/atomic"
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

func TestRefusedChangesFail(t *testing.T) {
	server, err := testserver.New(testserver.Options{InitialFiles: map[string][]byte{"a.md": []byte("remote")}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Close)
	cli := newCLIHarness(t, server.APIBaseURL())
	loginAndSetup(t, cli, server)
	cli.run("pull").requireSuccess(t)
	cli.write("a.md", "local")
	for _, reply := range testserver.ErrorReplies {
		for _, tc := range []struct {
			op   string
			args []string
		}{
			{"push", []string{"put", "a.md"}},
			{"chunk", []string{"put", "a.md"}},
			{"push", []string{"rm", "a.md"}},
			{"init", []string{"--no-cache", "list"}},
		} {
			server.SetHook(func(ev testserver.Event) testserver.Fault {
				if ev.Op == tc.op {
					return testserver.Fault{Reply: reply}
				}
				return testserver.Fault{}
			})
			result := cli.run(tc.args...)
			result.requireFailure(t)
			if !strings.Contains(result.stderr, "boom") {
				t.Fatalf("%v with reply %s to %s: %v", tc.args, reply, tc.op, result.stderr)
			}
		}
	}
	if got := cli.read("a.md"); got != "local" {
		t.Fatalf("a.md is %q", got)
	}
}

func TestPutChecksTheReplyToEachPiece(t *testing.T) {
	server, err := testserver.New(testserver.Options{InitialFiles: map[string][]byte{"big.md": []byte("remote")}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Close)
	cli := newCLIHarness(t, server.APIBaseURL())
	loginAndSetup(t, cli, server)
	big := strings.Repeat("x", 5<<20)
	cli.write("big.md", big)
	cli.write("small.md", "one piece")

	for _, tc := range testserver.WrongUploadReplies {
		server.SetHook(func(ev testserver.Event) testserver.Fault {
			if (ev.Op == "push" || ev.Op == "chunk") && ev.Chunk == tc.Chunk {
				return testserver.Fault{Reply: tc.Reply}
			}
			return testserver.Fault{}
		})
		result := cli.run("put", "big.md")
		result.requireFailure(t)
		if !strings.Contains(result.stderr, "unexpected reply") && !strings.Contains(result.stderr, "boom") {
			t.Fatalf("reply %s to piece %d: %s", tc.Reply, tc.Chunk, result.stderr)
		}
	}

	var pieces atomic.Int32
	server.SetHook(func(ev testserver.Event) testserver.Fault {
		if ev.Op == "chunk" {
			pieces.Add(1)
		}
		return testserver.Fault{}
	})
	cli.run("put", "big.md", "small.md").requireSuccess(t)
	contents := server.Contents()
	if contents["big.md"] != big || contents["small.md"] != "one piece" || pieces.Load() != 3+1 {
		t.Fatalf("%d pieces sent, small.md is %q", pieces.Load(), contents["small.md"])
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

// A symbolic link must not lead a harmless name into .ob1 or out of the vault.
func TestSymbolicLinksAreNotFollowed(t *testing.T) {
	remote := map[string][]byte{"state/vault.json": []byte("planted"), "link.md": []byte("planted"), "out/a.md": []byte("planted"), "ok.md": []byte("ok")}
	server, err := testserver.New(testserver.Options{InitialFiles: remote})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Close)
	cli := newCLIHarness(t, server.APIBaseURL())
	loginAndSetup(t, cli, server)
	outside := t.TempDir()
	cli.write(outside+"/a.md", "outside")
	for name, target := range map[string]string{"state": ".ob1", "link.md": ".ob1/vault.json", "out": outside, "deep.md": outside + "/a.md"} {
		if err := os.Symlink(target, name); err != nil {
			t.Fatal(err)
		}
	}
	state := cli.read(".ob1/vault.json")
	paths := []string{"state/vault.json", "link.md", "out/a.md"}
	for _, args := range [][]string{
		append([]string{"put", "deep.md"}, paths...),
		append([]string{"get"}, paths...), append([]string{"get", "--merge"}, paths...),
		{"pull"}, {"pull", "--no-backup"}, {"pull", "--merge"}, {"--dry-run", "pull"},
	} {
		result := cli.run(args...)
		result.requireSuccess(t)
		if !strings.Contains(result.stderr, "symbolic link") {
			t.Fatalf("%v gave no warning:\n%s", args, result.stderr)
		}
		if cli.read(".ob1/vault.json") != state || cli.read(outside+"/a.md") != "outside" {
			t.Fatalf("%v wrote through a symbolic link", args)
		}
	}
	for path, body := range remote {
		if got, _ := server.FileBody(path); string(got) != string(body) {
			t.Fatalf("remote %s is now %.20q", path, got)
		}
	}
	if _, exists := server.FileBody("deep.md"); exists || cli.read("ok.md") != "ok" {
		t.Fatal("wrong files were transferred")
	}
}

func TestLogsContainNoCredentials(t *testing.T) {
	server, err := testserver.New(testserver.Options{
		Token: "secret-account-token", Password: "secret-account-password", VaultPassword: "secret-vault-password",
		InitialFiles: map[string][]byte{"a.md": []byte("a")},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Close)
	cli := newCLIHarness(t, server.APIBaseURL())

	logs := ""
	run := func(args ...string) cliResult {
		result := cli.run(args...)
		logs += result.stderr
		return result
	}
	run("--debug", "login", "--email", server.Email(), "--password", server.AccountPassword(), "--mfa", "secret-mfa").requireSuccess(t)
	run("--debug", "vault", "list").requireSuccess(t)
	run("--debug", "vault", "setup", server.VaultID(), "--vault-password", server.VaultPassword(), "--device-name", "d").requireSuccess(t)
	run("--debug", "pull").requireSuccess(t)
	// Failed requests are logged as errors, also without --debug.
	run("login", "--email", server.Email(), "--password", "secret-mistyped").requireFailure(t)

	for _, want := range []string{`"op": "init"`, `"keyhash": "[redacted]"`, "api request returned", "Authorization"} {
		if !strings.Contains(logs, want) {
			t.Fatalf("logs do not contain %q, so this test checks nothing:\n%s", want, logs)
		}
	}
	for line := range strings.Lines(logs) {
		if strings.Contains(line, "secret-") {
			t.Errorf("credential in log line: %s", line)
		}
	}
}
