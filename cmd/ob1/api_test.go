package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/wojas/ob1/internal/testserver"
)

// apiProcess is a running `ob1 api`.
type apiProcess struct {
	*process
	url   string
	token string
}

func newAPITest(t *testing.T, files map[string]string) (*testserver.Server, *cliHarness) {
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
	cli := newCLIHarness(t, server.APIBaseURL())
	loginAndSetup(t, cli, server)
	return server, cli
}

func (h *cliHarness) startAPI(args ...string) *apiProcess {
	h.t.Helper()
	p := &apiProcess{process: h.start(append([]string{"api", "--listen", "127.0.0.1:0"}, args...)...)}
	address := regexp.MustCompile(`api server listening.*?(127\.0\.0\.1:\d+)`)
	eventually(h.t, "listening", p.output.String, func() bool {
		if match := address.FindStringSubmatch(p.output.String()); match != nil {
			p.url = "http://" + match[1]
		}
		select {
		case <-p.done:
			h.t.Fatalf("the API stopped:\n%s", p.output.String())
		default:
		}
		return p.url != ""
	})
	// This is the state of a test vault.
	body, err := os.ReadFile(filepath.Join(h.workDir, ".ob1", "api-auth.json"))
	if err != nil {
		h.t.Fatal(err)
	}
	var auth struct{ Token string }
	if err := json.Unmarshal(body, &auth); err != nil {
		h.t.Fatal(err)
	}
	p.token = auth.Token
	return p
}

func (p *apiProcess) do(method string, path string, body string) (int, string, error) {
	req, err := http.NewRequest(method, p.url+path, strings.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	reply, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(reply), err
}

func (p *apiProcess) waitForState(want string) {
	p.t.Helper()
	eventually(p.t, "state "+want, p.output.String, func() bool {
		_, body, _ := p.do(http.MethodGet, "/api/status", "")
		return strings.Contains(body, `"state": "`+want+`"`)
	})
}

func TestAPIStopsInOrderOnASignal(t *testing.T) {
	server, cli := newAPITest(t, map[string]string{"a.md": "a"})
	api := cli.startAPI()
	api.waitForState("live")

	uploading := make(chan struct{})
	server.SetHook(func(ev testserver.Event) testserver.Fault {
		if ev.Op != "chunk" {
			return testserver.Fault{}
		}
		return testserver.Fault{Before: func() { close(uploading) }, Delay: 300 * time.Millisecond}
	})
	type reply struct {
		status int
		body   string
		err    error
	}
	put := make(chan reply, 1)
	go func() {
		status, body, err := api.do(http.MethodPut, "/api/notes/new.md", "new")
		put <- reply{status, body, err}
	}()
	<-uploading
	api.signal(syscall.SIGTERM)
	api.waitForOutput("shutting down")
	if _, _, err := api.do(http.MethodGet, "/api/status", ""); err == nil {
		t.Fatal("the API takes new requests while shutting down")
	}
	if got := <-put; got.err != nil || got.status != http.StatusOK {
		t.Fatalf("the PUT in progress: %+v", got)
	}
	if code := api.wait(); code != 0 || !strings.Contains(api.output.String(), "api server stopped") {
		t.Fatalf("exit code %d:\n%s", code, api.output.String())
	}
	if body, _ := server.FileBody("new.md"); string(body) != "new" {
		t.Fatalf("the server has %q", body)
	}
	index, err := os.ReadFile(filepath.Join(".ob1", "api-cache", "index.json"))
	if err != nil || !strings.Contains(string(index), "new.md") {
		t.Fatalf("the index misses the last write: %v\n%s", err, index)
	}
}

func TestSecondSignalEndsTheAPIAtOnce(t *testing.T) {
	server, cli := newAPITest(t, map[string]string{"a.md": "a"})
	api := cli.startAPI()
	api.waitForState("live")
	uploading := make(chan struct{})
	server.SetHook(func(ev testserver.Event) testserver.Fault {
		if ev.Op != "chunk" {
			return testserver.Fault{}
		}
		return testserver.Fault{Silent: true, Before: func() { close(uploading) }}
	})
	go func() { _, _, _ = api.do(http.MethodPut, "/api/notes/new.md", "new") }()
	<-uploading
	api.signal(os.Interrupt)
	api.waitForOutput("shutting down")
	started := time.Now()
	api.signal(os.Interrupt)
	if code := api.wait(); code == 0 || time.Since(started) > 2*time.Second {
		t.Fatalf("exit code %d after %s", code, time.Since(started))
	}
}

func TestOnlyOneAPIPerDirectory(t *testing.T) {
	_, cli := newAPITest(t, map[string]string{"a.md": "a"})
	first := cli.startAPI()
	first.waitForState("live")
	logs := func() int {
		names, _ := filepath.Glob(filepath.Join(".ob1", "api-cache", "logs", "*"))
		return len(names)
	}
	before := logs()

	second := cli.start("api", "--listen", "127.0.0.1:0")
	if code := second.wait(); code == 0 || !strings.Contains(second.output.String(), "another `ob1 api` runs in this directory") {
		t.Fatalf("exit code %d:\n%s", code, second.output.String())
	}
	if logs() != before {
		t.Fatal("the second API has written something")
	}
	if status, body, err := first.do(http.MethodGet, "/api/notes/a.md", ""); err != nil || status != http.StatusOK || body != "a" {
		t.Fatalf("the first API: %d %s %v", status, body, err)
	}

	// A killed process leaves no lock behind.
	first.signal(os.Kill)
	first.wait()
	third := cli.startAPI()
	third.waitForState("live")
}

func TestPortInUseFailsBeforeSyncing(t *testing.T) {
	server, cli := newAPITest(t, map[string]string{"a.md": "a"})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	before, _ := server.Connections()
	result := cli.run("api", "--listen", listener.Addr().String())
	result.requireFailure(t)
	if !strings.Contains(result.stderr, "listen on") {
		t.Fatal(result.stderr)
	}
	if after, _ := server.Connections(); after != before {
		t.Fatal("it connected to the sync server")
	}
	if _, err := os.Stat(filepath.Join(".ob1", "api-cache", "files")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a mirror was created: %v", err)
	}
}

func TestAPIWithAVisibleMirror(t *testing.T) {
	server, cli := newAPITest(t, map[string]string{"a.md": "a"})
	cli.write("mine.md", "of the owner")
	before, _ := server.Connections()
	for _, dir := range []string{".", "mirror", "..", cli.workDir, ".ob1/mirror"} {
		result := cli.run("api", "--listen", "127.0.0.1:0", "--mirror", dir)
		result.requireFailure(t)
		if !strings.Contains(result.stderr, "--mirror "+dir) {
			t.Fatalf("--mirror %s: %s", dir, result.stderr)
		}
	}
	if after, _ := server.Connections(); after != before {
		t.Fatal("it connected to the sync server")
	}
	if cli.read("mine.md") != "of the owner" {
		t.Fatal("mine.md has changed")
	}

	mirror := filepath.Join(filepath.Dir(cli.workDir), "mirror")
	api := cli.startAPI("--mirror", "../mirror")
	api.waitForState("live")
	if body, err := os.ReadFile(filepath.Join(mirror, "a.md")); err != nil || string(body) != "a" {
		t.Fatalf("a.md in the mirror: %q, %v", body, err)
	}
	api.signal(syscall.SIGTERM)
	if code := api.wait(); code != 0 {
		t.Fatalf("exit code %d:\n%s", code, api.output.String())
	}
	result := cli.run("api", "--listen", "127.0.0.1:0")
	result.requireFailure(t)
	if !strings.Contains(result.stderr, "--mirror-moved") {
		t.Fatal(result.stderr)
	}
}

func TestAPIDoesNotStartDuringACommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("only the start of a command is protected there")
	}
	server, cli := newAPITest(t, map[string]string{"a.md": "a", "b.md": "b", "c.md": "c"})
	lock := filepath.Join(".ob1", "api-cache", "lock")
	cli.run("--dry-run", "pull").requireSuccess(t)
	if cli.exists(filepath.Dir(lock)) {
		t.Fatal("a dry run has created the cache directory of the API")
	}
	cli.run("get", "c.md").requireSuccess(t)
	cli.write("new.md", "new")

	for _, tc := range []struct {
		op   string
		args []string
	}{
		{"pull", []string{"get", "a.md"}},
		{"pull", []string{"pull"}},
		{"push", []string{"put", "new.md"}},
		{"push", []string{"experimental", "mv", "new.md", "moved.md"}},
		{"push", []string{"rm", "moved.md"}},
	} {
		started, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		server.SetHook(func(ev testserver.Event) testserver.Fault {
			if ev.Op == tc.op {
				once.Do(func() {
					close(started)
					<-release
				})
			}
			return testserver.Fault{}
		})
		command := cli.start(tc.args...)
		select {
		case <-started:
		case <-command.done:
			t.Fatalf("%q ended:\n%s", tc.args, command.output.String())
		}
		api := cli.start("api", "--listen", "127.0.0.1:0")
		code := api.wait()
		close(release)
		if output := api.output.String(); code != 1 || !strings.Contains(output, "such as put or pull, is running in this directory") {
			t.Fatalf("api during %q: exit code %d:\n%s", tc.args, code, output)
		}
		if names, _ := os.ReadDir(filepath.Dir(lock)); len(names) != 1 {
			t.Fatalf("the refused API has left something: %v", names)
		}
		if code := command.wait(); code != 0 {
			t.Fatalf("%q: exit code %d:\n%s", tc.args, code, command.output.String())
		}
	}

	// Two commands do not get in each other's way, and a killed one leaves nothing.
	pulling := make(chan struct{}, 10)
	server.SetHook(func(ev testserver.Event) testserver.Fault {
		if ev.Op == "pull" && ev.Path == "b.md" {
			pulling <- struct{}{}
			return testserver.Fault{Silent: true}
		}
		return testserver.Fault{}
	})
	if err := os.Remove("b.md"); err != nil {
		t.Fatal(err)
	}
	waiting := cli.start("get", "b.md")
	<-pulling
	if err := os.Remove("a.md"); err != nil {
		t.Fatal(err)
	}
	cli.run("get", "a.md").requireSuccess(t)
	waiting.signal(os.Kill)
	waiting.wait()
	server.SetHook(nil)
	cli.startAPI().waitForState("live")
}

func TestCommandsThatWouldWorkBehindTheAPI(t *testing.T) {
	server, cli := newAPITest(t, map[string]string{"a.md": "a", "b.md": "b"})
	cli.run("get", "a.md").requireSuccess(t)
	cli.write("a.md", "changed")
	api := cli.startAPI()
	api.waitForState("live")
	before, _ := server.Connections()
	for _, args := range [][]string{
		{"put", "a.md"}, {"rm", "a.md"}, {"experimental", "mv", "b.md", "c.md"}, {"get", "b.md"}, {"pull"},
	} {
		for _, args := range [][]string{args, append([]string{"--dry-run"}, args...)} {
			result := cli.run(args...)
			result.requireFailure(t)
			if !strings.Contains(result.stderr, "ob1 api") || !strings.Contains(result.stderr, "GET /api") {
				t.Fatalf("%q: %s", args, result.stderr)
			}
		}
		help := cli.run(append(args[:len(args):len(args)], "--help")...)
		if !strings.Contains(help.stdout, `while "ob1 api" runs in this directory`) {
			t.Fatalf("help of %q:\n%s", args, help.stdout)
		}
	}
	if after, _ := server.Connections(); after != before {
		t.Fatal("a refused command connected to the server")
	}
	if cli.exists("b.md") || cli.read("a.md") != "changed" {
		t.Fatal("a refused command changed the local files")
	}
	for path, want := range map[string]string{"a.md": "a", "b.md": "b"} {
		if body, _ := server.FileBody(path); string(body) != want {
			t.Fatalf("%s is %q on the server", path, body)
		}
	}
	for _, args := range [][]string{{"list"}, {"status"}, {"cat", "b.md"}} {
		cli.run(args...).requireSuccess(t)
	}
	if status, _, err := api.do(http.MethodPut, "/api/notes/new.md", "new"); err != nil || status != http.StatusOK {
		t.Fatalf("PUT through the API: %d %v", status, err)
	}

	api.signal(syscall.SIGTERM)
	api.wait()
	cli.run("put", "a.md").requireSuccess(t)
	if body, _ := server.FileBody("a.md"); string(body) != "changed" {
		t.Fatalf("a.md is %q on the server", body)
	}
}

func TestAPIWithAGitJournal(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	server, cli := newAPITest(t, map[string]string{"a.md": "a", "image.png": "\x89PNG\x00"})
	outside := filepath.Dir(cli.workDir)
	remote := filepath.Join(outside, "remote.git")
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"--git-dir", remote}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	git("init", "-q", "--bare")

	api := cli.startAPI("--git-repo", ".ob1/journal.git", "--git-branch", "ob1/here", "--git-push", remote, "--git-push-interval", "1h")
	api.waitForState("live")
	eventually(t, "the first commit", api.output.String, func() bool {
		_, body, _ := api.do(http.MethodGet, "/api/status", "")
		return strings.Contains(body, `"reconcile_pending": false`) && strings.Contains(body, `"branch": "ob1/here"`)
	})
	if status, body, err := api.do(http.MethodPut, "/api/notes/new.md", "new"); err != nil || status != http.StatusOK {
		t.Fatalf("PUT: %d %s %v", status, body, err)
	}
	// The end of the API records and pushes that at once.
	api.signal(syscall.SIGTERM)
	if code := api.wait(); code != 0 {
		t.Fatalf("exit code %d:\n%s", code, api.output.String())
	}
	if got := git("log", "--format=%an <%ae> %s", "ob1/here"); got != "ob1 <ob1@localhost> api: update new.md\nob1 <ob1@localhost> reconcile: update a.md\n" {
		t.Fatalf("log on the remote:\n%s\noutput of the API:\n%s", got, api.output.String())
	}
	if got := git("ls-tree", "-r", "--name-only", "ob1/here"); got != "a.md\nnew.md\n" {
		t.Fatalf("files on the remote:\n%s", got)
	}
	if body, _ := server.FileBody("new.md"); string(body) != "new" || len(server.Contents()) != 3 {
		t.Fatalf("the vault has %q", server.Contents())
	}
}

func TestAPIWithoutAGitJournal(t *testing.T) {
	_, cli := newAPITest(t, map[string]string{"a.md": "a"})
	api := cli.startAPI()
	if _, body, err := api.do(http.MethodGet, "/api/status", ""); err != nil || !regexp.MustCompile(`"journal": \{\s*"enabled": false\s*\}`).MatchString(body) {
		t.Fatalf("%v: %s", err, body)
	}
}

func TestGitFlagsThatAreRefused(t *testing.T) {
	server, cli := newAPITest(t, map[string]string{"a.md": "a"})
	outside := filepath.Dir(cli.workDir)
	if err := os.MkdirAll(filepath.Join(outside, "full", "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	key := func(name string, passphrase string, mode os.FileMode) string {
		t.Helper()
		_, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		block, err := ssh.MarshalPrivateKey(private, "")
		if passphrase != "" {
			block, err = ssh.MarshalPrivateKeyWithPassphrase(private, "", []byte(passphrase))
		}
		if err != nil {
			t.Fatal(err)
		}
		name = filepath.Join(outside, name)
		if err := os.WriteFile(name, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(name, mode); err != nil { // whatever the umask is
			t.Fatal(err)
		}
		return name
	}
	good, encrypted, open := key("good", "", 0o600), key("encrypted", "x", 0o600), key("open", "", 0o644)
	push := []string{"--git-repo", "../new.git", "--git-push", "ssh://git@127.0.0.1:1/x"}
	before, _ := server.Connections()
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--git-ssh-key", good}, "needs --git-repo"},
		{[]string{"--git-repo", "../new.git", "--git-ssh-key", good}, "--git-ssh-key needs --git-push"},
		{append(push[:4:4], "--git-ssh-key", ""), "must not be empty"},
		{append(push[:4:4], "--git-ssh-key", "../missing"), "ssh key file"},
		{append(push[:4:4], "--git-ssh-key", encrypted), "the private key is encrypted"},
		{append(push[:4:4], "--git-ssh-key", open), "chmod 600"},
		{[]string{"--git-repo", ""}, "must not be empty"},
		{[]string{"--git-repo", "../new.git", "--git-push", ""}, "must not be empty"},
		{[]string{"--git-all"}, "needs --git-repo"},
		{[]string{"--git-push", "origin"}, "needs --git-repo"},
		{[]string{"--git-repo", "../new.git", "--git-push-interval", "5m"}, "needs --git-push"},
		{[]string{"--git-repo", "../new.git", "--git-push", "x", "--git-push-interval", "0s"}, "at least 1s"},
		{[]string{"--git-repo", "."}, "contains the vault directory"},
		{[]string{"--git-repo", "journal.git"}, "is in the vault directory"},
		{[]string{"--git-repo", ".ob1/api-cache/files/journal.git"}, "is in the cache of the API"},
		{[]string{"--mirror", "../mirror", "--git-repo", "../mirror/journal.git"}, "is in the mirror folder"},
		{[]string{"--mirror", "../full/mirror", "--git-repo", "../full"}, "contains the mirror folder"},
		{[]string{"--git-repo", "../full"}, "repository does not exist"},
		{[]string{"--git-repo", "../new.git", "--git-branch", "a..b"}, "branch name"},
		{[]string{"--git-repo", "../new.git", "--git-author-name", "<x>"}, "author"},
		{[]string{"--dry-run", "--git-repo", "../new.git", "--git-branch", "x"}, "--dry-run is not supported"},
	} {
		result := cli.run(append([]string{"api", "--listen", "127.0.0.1:0"}, tc.args...)...)
		result.requireFailure(t)
		if !strings.Contains(result.stderr, tc.want) {
			t.Errorf("%q: %s, want %q", tc.args, result.stderr, tc.want)
		}
	}
	if after, _ := server.Connections(); after != before {
		t.Error("it connected to the sync server")
	}
	if _, err := os.Stat(filepath.Join(outside, "new.git")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a repository was created: %v", err)
	}

	// Only the repository tells what kind of remote this is.
	result := cli.run("api", "--listen", "127.0.0.1:0", "--git-repo", "../other.git", "--git-push", "../remote.git", "--git-ssh-key", good)
	result.requireFailure(t)
	if !strings.Contains(result.stderr, "is not an ssh URL") {
		t.Error(result.stderr)
	}

	// Only the repository tells that this remote does not exist.
	result = cli.run("api", "--listen", "127.0.0.1:0", "--git-repo", "../other.git", "--git-push", "origin")
	result.requireFailure(t)
	if !strings.Contains(result.stderr, "is not in the repository config") {
		t.Error(result.stderr)
	}
}
