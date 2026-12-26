package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wojas/ob1/internal/testserver"
)

// These tests run the real command with its real limits, in the restart loop of a service
// manager that does not wait between two starts. internal/syncengine/gentle_test.go has the
// rest of the cases.

const restarts = 30

// maxConnections is the ceiling for any number of starts within the first 11 minutes: 11
// connections that did not last, and one more if the test starts with others.
const maxConnections = 12

// traffic returns what the server sees from now on.
func traffic(server *testserver.Server) func() testserver.Traffic {
	before := server.Traffic()
	return func() testserver.Traffic {
		now := server.Traffic()
		return testserver.Traffic{
			Attempts: now.Attempts - before.Attempts, FullListings: now.FullListings - before.FullListings, Resumes: now.Resumes - before.Resumes,
			Pings: now.Pings - before.Pings, Pulls: now.Pulls - before.Pulls, Pushes: now.Pushes - before.Pushes, Chunks: now.Chunks - before.Chunks,
		}
	}
}

func (h *cliHarness) killedRepeatedly(args ...string) {
	h.t.Helper()
	for range restarts {
		api := h.startAPI(args...)
		time.Sleep(20 * time.Millisecond)
		api.signal(os.Kill)
		api.wait()
	}
}

func skipIfRoot(t *testing.T) {
	if os.Geteuid() <= 0 {
		t.Skip("the mode of a folder does not stop this user")
	}
}

func testVault() map[string]string {
	return map[string]string{"a.md": "a", "b.md": "b", "dir/c.md": "c", "dir/d.md": "d"}
}

func TestRestartLoop(t *testing.T) {
	for _, first := range []bool{true, false} {
		name := "after a good run"
		if first {
			name = "from the first start"
		}
		t.Run(name, func(t *testing.T) {
			server, cli := newAPITest(t, testVault())
			if !first {
				api := cli.startAPI()
				api.waitForState("live")
				api.signal(os.Interrupt)
				api.wait()
			}
			seen := traffic(server)
			cli.killedRepeatedly()
			got := seen()
			t.Logf("the server has seen %+v", got)
			// Without an earlier run, a listing counts once it is complete and saved, which a
			// kill after 20 ms can prevent.
			listings, pulls := maxConnections, 2*len(testVault())
			if !first {
				listings, pulls = 0, 0
			}
			if got.Attempts > maxConnections || got.FullListings > listings || got.Pulls > pulls || got.Pushes != 0 || got.Pings > 2*restarts {
				t.Fatalf("too much in %d starts", restarts)
			}
			api := cli.startAPI()
			if _, body, err := api.do("GET", "/api/status", ""); err != nil || !strings.Contains(body, `"wait_reason": "the last `) || !strings.Contains(body, `"next_attempt"`) {
				t.Fatalf("the status does not say why it waits: %v\n%s", err, body)
			}
			if status, body, _ := api.do("GET", "/api/notes/a.md", ""); !first && (status != 200 || body != "a") {
				t.Fatalf("a.md: %d %s", status, body)
			}
		})
	}
}

func TestRestartLoopWithAStateThatCannotBeSaved(t *testing.T) {
	skipIfRoot(t)
	server, cli := newAPITest(t, testVault())
	api := cli.startAPI()
	api.waitForState("live")
	api.signal(os.Interrupt)
	api.wait()
	seen := traffic(server)
	cache := filepath.Join(".ob1", "api-cache")
	if err := os.Chmod(cache, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(cache, 0o700) })
	cli.killedRepeatedly()
	api = cli.startAPI()
	api.waitForState("mirror_error")
	if _, body, err := api.do("GET", "/api/notes/a.md", ""); err != nil || body != "a" {
		t.Fatalf("a.md: %q, %v", body, err)
	}
	if got := seen(); got != (testserver.Traffic{}) {
		t.Fatalf("the server has seen %+v, want nothing", got)
	}
}

func TestRestartLoopWithoutTheMirrorFolder(t *testing.T) {
	remove := func(t *testing.T, dir string) {
		t.Helper()
		makeWritable(t, dir)
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}
	firstRun := func(cli *cliHarness, args ...string) {
		api := cli.startAPI(args...)
		api.waitForState("live")
		api.signal(os.Interrupt)
		api.wait()
	}
	t.Run("visible", func(t *testing.T) {
		server, cli := newAPITest(t, testVault())
		firstRun(cli, "--mirror", "../mirror")
		remove(t, "../mirror")
		seen := traffic(server)
		for range restarts {
			p := cli.start("api", "--listen", "127.0.0.1:0", "--mirror", "../mirror")
			if code := p.wait(); code != 1 || !strings.Contains(p.output.String(), "--mirror-moved") {
				t.Fatalf("exit code %d:\n%s", code, p.output.String())
			}
		}
		if got := seen(); got != (testserver.Traffic{}) {
			t.Fatalf("the server has seen %+v, want nothing", got)
		}
	})
	t.Run("private", func(t *testing.T) {
		server, cli := newAPITest(t, testVault())
		firstRun(cli)
		remove(t, filepath.Join(".ob1", "api-cache", "files"))
		seen := traffic(server)
		cli.killedRepeatedly()
		got := seen()
		t.Logf("the server has seen %+v", got)
		if got.Attempts > maxConnections || got.FullListings > maxConnections || got.Pulls > 2*len(testVault()) || got.Pushes != 0 {
			t.Fatalf("too much in %d starts", restarts)
		}
	})
}

// A setup that cannot work ends the program before it connects, however often it starts.
func TestRestartLoopWithABrokenSetup(t *testing.T) {
	server, cli := newAPITest(t, testVault())
	seen := traffic(server)
	user, vault := filepath.Join(cli.homeDir, ".ob1", "user.json"), filepath.Join(cli.workDir, ".ob1", "vault.json")
	for _, name := range []string{user, vault} {
		good, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for what, change := range map[string]func() error{
			"missing":    func() error { return os.Remove(name) },
			"corrupt":    func() error { return os.WriteFile(name, []byte("{"), 0o600) },
			"unreadable": func() error { return os.Chmod(name, 0) },
		} {
			if what == "unreadable" && os.Geteuid() <= 0 {
				continue
			}
			if err := change(); err != nil {
				t.Fatal(err)
			}
			for range 5 {
				if p := cli.start("api", "--listen", "127.0.0.1:0"); p.wait() != 1 {
					t.Fatalf("%s %s:\n%s", filepath.Base(name), what, p.output.String())
				}
			}
			_ = os.Remove(name)
			if err := os.WriteFile(name, good, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got := seen(); got != (testserver.Traffic{}) {
		t.Fatalf("the server has seen %+v, want nothing", got)
	}
	cli.startAPI().waitForState("live") // everything is as before
}

// TestFullDisk needs a small disk of its own, which takes rights or tools that a test
// should not use by itself. OB1_TEST_SMALL_DISK is an empty folder on a disk of at most
// 20 MiB.
func TestFullDisk(t *testing.T) {
	t.Run("everything on it", func(t *testing.T) { testFullDisk(t, false) })
	t.Run("only the mirror on it", func(t *testing.T) { testFullDisk(t, true) })
}

func testFullDisk(t *testing.T, onlyMirror bool) {
	disk := os.Getenv("OB1_TEST_SMALL_DISK")
	if disk == "" {
		t.Skip("OB1_TEST_SMALL_DISK is not set")
	}
	server, cli := newAPITest(t, testVault())
	small, err := os.MkdirTemp(disk, "vault")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		makeWritable(t, small)
		_ = os.RemoveAll(small)
	})
	args := []string{"--mirror", filepath.Join(small, "mirror")}
	if !onlyMirror {
		args = nil
		t.Chdir(small)
		cli.workDir = small
		loginAndSetup(t, cli, server)
	}
	api := cli.startAPI(args...)
	api.waitForState("live")

	fill, err := os.Create(filepath.Join(small, "fill"))
	if err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{1 << 20, 4096, 1} {
		for written := 0; written < 64<<20; written += size {
			if _, err := fill.Write(make([]byte, size)); err != nil {
				break
			}
		}
	}
	_ = fill.Close()
	seen := traffic(server)
	for _, name := range []string{"new1.md", "new2.md", "new3.md"} {
		if err := server.SetFileBody(name, []byte(strings.Repeat("x", 100_000))); err != nil {
			t.Fatal(err)
		}
	}
	api.waitForState("mirror_error")
	api.signal(os.Kill)
	api.wait()
	t.Logf("while running, the server has seen %+v", seen())
	if got := seen(); got.Attempts != 0 || got.Pulls > 1 {
		t.Fatal("too much")
	}
	ended := 0
	for range restarts {
		p := cli.start(append([]string{"api", "--listen", "127.0.0.1:0"}, args...)...)
		select {
		case <-p.done:
			if ended++; ended == 1 {
				t.Logf("a start ends with:\n%s", p.output.String())
			}
		case <-time.After(200 * time.Millisecond):
			p.signal(os.Kill)
			p.wait()
		}
	}
	t.Logf("with %d starts, of which %d failed, the server has seen %+v", restarts, ended, seen())
	if got := seen(); got.Attempts > maxConnections || got.Pulls > 1 {
		t.Fatal("too much")
	}
	if err := os.Remove(filepath.Join(small, "fill")); err != nil {
		t.Fatal(err)
	}
	api = cli.startAPI(args...)
	api.waitForState("live")
	if status, body, err := api.do("GET", "/api/notes/a.md", ""); err != nil || status != 200 || body != "a" {
		t.Fatalf("a.md: %d %s %v", status, body, err)
	}
}

func makeWritable(t *testing.T, dir string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(name string, entry os.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			return os.Chmod(name, 0o700)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
