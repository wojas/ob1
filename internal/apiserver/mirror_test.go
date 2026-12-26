package apiserver

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wojas/ob1/internal/syncengine"
	"github.com/wojas/ob1/internal/testserver"
)

func TestMirrorFolderThatIsGone(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("alpha")})
	h.stop()
	h.root = t.TempDir()
	dir := filepath.Join(t.TempDir(), "mirror")
	h.configure = func(cfg *syncengine.Config) { cfg.MirrorDir, cfg.ScanInterval = dir, 20*time.Millisecond }
	requireNoError(t, h.start())
	h.waitForState(syncengine.StateLive)
	if report := h.status().Mirror; report.Error != "" || !report.RetryAt.IsZero() || !report.Readable {
		t.Fatalf("status %+v", report)
	}

	makeWritable(dir)
	requireNoError(t, os.Rename(dir, dir+".away"))
	h.waitForState(syncengine.StateMirrorError)
	if report := h.status().Mirror; !strings.Contains(report.Error, dir) || report.RetryAt.IsZero() || report.ScanError == "" || report.Readable {
		t.Fatalf("status %+v", report)
	}
	h.put("b.md", "beta", nil).require(t, http.StatusOK, `"mirror": "pending"`)
	h.get("b.md").require(t, http.StatusServiceUnavailable, "does not exist any more")
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("the folder was created: %v", err)
	}
	if _, err := findRipgrep(); err == nil {
		// Another folder must not be searched either.
		requireNoError(t, os.Mkdir(dir, 0o700))
		requireNoError(t, os.WriteFile(filepath.Join(dir, "a.md"), []byte("needle"), 0o600))
		h.rawSearch("q", "needle").require(t, http.StatusServiceUnavailable, "replaced", "operator")
		requireNoError(t, os.RemoveAll(dir))
	}

	requireNoError(t, os.Rename(dir+".away", dir))
	h.waitForState(syncengine.StateLive)
	h.requireContents(map[string]string{"a.md": "alpha", "b.md": "beta"})
}

func TestMirrorOutsideOfTheStateDirectory(t *testing.T) {
	requireRipgrep(t)
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("alpha"), "dir/b.md": []byte("beta")})
	if report := h.status(); report.Mirror.Readable {
		t.Fatalf("status %+v", report.Mirror)
	}
	h.stop()
	h.root = t.TempDir()
	// A git repository around the mirror that ignores it.
	around := t.TempDir()
	for _, name := range []string{".gitignore", ".ignore"} {
		if err := os.WriteFile(filepath.Join(around, name), []byte("*\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(around, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(around, "mirror")
	h.configure = func(cfg *syncengine.Config) {
		cfg.MirrorDir = dir
		cfg.ScanInterval = 20 * time.Millisecond
		// As on a filesystem that ignores letter case.
		cfg.ProbeNames = func(*os.Root) (syncengine.NameRules, error) { return syncengine.NameRules{FoldsCase: true}, nil }
	}
	if err := h.start(); err != nil {
		t.Fatal(err)
	}

	h.waitForState(syncengine.StateLive)
	h.requireReads(http.StatusOK, syncengine.StateLive)
	search := func(q string) string {
		return h.request(http.MethodGet, "/api/ripgrep?q="+q, nil, testAPIToken).body
	}
	if got := search("beta"); !strings.Contains(got, "dir/b.md") {
		t.Fatalf("search %s", got)
	}
	if resp := h.put("A.md", "collides", nil); resp.status != http.StatusConflict || !strings.Contains(resp.body, "/api/notes/a.md") {
		t.Fatalf("PUT: %d %s", resp.status, resp.body)
	}
	if err := h.remote.SetFileBody("A.md", []byte("collides")); err != nil {
		t.Fatal(err)
	}
	h.sync()
	if h.get("A.md").body != "collides" || h.get("a.md").body != "alpha" {
		t.Fatal("one of two colliding files is wrong")
	}
	report := h.status().Mirror
	if !report.Readable || filepath.Base(report.Path) != "mirror" || report.Collisions.Count != 1 || report.LastScan.IsZero() || report.ScanError != "" {
		t.Fatalf("status %+v", report)
	}

	name := filepath.Join(dir, "dir", "b.md")
	if err := os.WriteFile(name, []byte("agent"), 0o600); !os.IsPermission(err) && os.Getuid() != 0 {
		t.Fatalf("writing to the mirror: %v", err)
	}
	draft := filepath.Join(around, "draft")
	if err := os.WriteFile(draft, []byte("agent"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(draft, name); !os.IsPermission(err) && os.Getuid() != 0 {
		t.Fatalf("replacing a file in the mirror: %v", err)
	}
	makeWritable(dir)
	if err := os.Rename(draft, name); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, func() bool { return h.status().Mirror.Foreign.Count == 1 })
	h.sync()
	if h.get("dir/b.md").body != "beta" || strings.Contains(search("agent"), "b.md") {
		t.Fatal("the edit is still visible")
	}
	foreign := h.status().Mirror.Foreign
	change := foreign.Recent[0]
	if body, err := os.ReadFile(change.KeptAs); err != nil || string(body) != "agent" || change.Path != "dir/b.md" ||
		change.Kind != syncengine.ForeignChanged || !strings.HasPrefix(change.KeptAs, foreign.RejectedDir) ||
		foreign.RejectedDir != filepath.Join(h.root, ".ob1", "api-cache", "rejected") {
		t.Fatalf("foreign changes %+v: %q %v", foreign, body, err)
	}
	if body, _ := h.remote.FileBody("dir/b.md"); string(body) != "beta" {
		t.Fatalf("the server has %q", body)
	}
}

func TestMirrorIsReadableOnceItIsComplete(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("alpha"), "b.md": []byte("beta"), "broken.md": []byte("x")})
	h.stop()
	h.root = t.TempDir()
	dir := filepath.Join(t.TempDir(), "mirror")
	h.configure = func(cfg *syncengine.Config) {
		cfg.MirrorDir, cfg.RequestTimeout = dir, time.Minute
	}
	// Downloads go in the order of the paths. broken.md fails, and b.md hangs.
	release := make(chan struct{})
	block := func(ev testserver.Event) testserver.Fault {
		switch {
		case ev.Op == "pull" && ev.Path == "b.md":
			return testserver.Fault{Before: func() { <-release }}
		case ev.Op == "pull" && ev.Path == "broken.md":
			return testserver.Fault{Reply: `{"err":"boom"}`}
		}
		return testserver.Fault{}
	}
	h.remote.SetHook(block)
	requireNoError(t, h.startOffline())
	waitFor(t, testTimeout, func() bool { return h.get("a.md").body == "alpha" })
	if report := h.status(); report.Mirror.Readable || !report.Sync.InitialSync {
		t.Fatalf("status during the first sync: %+v", report)
	}
	close(release)
	waitFor(t, testTimeout, func() bool { return h.status().Mirror.Readable })
	if report := h.status().Mirror; report.Pending.Count != 0 || report.Unavailable.Count != 1 {
		t.Fatalf("status %+v", report)
	}

	// Without a connection, and after a restart, nothing is missing.
	h.remote.SetHook(refuseConnections)
	h.remote.DropConnections()
	h.waitForState(syncengine.StateOffline)
	if !h.status().Mirror.Readable {
		t.Fatal("not readable without a connection")
	}
	h.stop()
	requireNoError(t, h.startOffline())
	if !h.status().Mirror.Readable {
		t.Fatal("not readable after a restart")
	}

	// A new and empty folder does not have the files of the index.
	h.stop()
	dir = filepath.Join(t.TempDir(), "mirror")
	h.configure = func(cfg *syncengine.Config) { cfg.MirrorDir, cfg.MirrorMoved = dir, true }
	requireNoError(t, h.startOffline())
	if h.status().Mirror.Readable {
		t.Fatal("an empty mirror is readable")
	}
	h.remote.SetHook(nil)
	waitFor(t, testTimeout, func() bool { return h.status().Mirror.Readable })
	if body, err := os.ReadFile(filepath.Join(dir, "b.md")); err != nil || string(body) != "beta" {
		t.Fatalf("b.md: %q, %v", body, err)
	}
}

func TestMirrorIsNotReadableUntilALostFileIsBack(t *testing.T) {
	for name, whileRunning := range map[string]bool{"while stopped": false, "while running": true} {
		t.Run(name, func(t *testing.T) {
			h := newAPIHarness(t, map[string][]byte{"a.md": []byte("alpha"), "b.md": []byte("beta")})
			h.stop()
			h.root = t.TempDir()
			dir := filepath.Join(t.TempDir(), "mirror")
			h.configure = func(cfg *syncengine.Config) { cfg.MirrorDir, cfg.ScanInterval = dir, 20*time.Millisecond }
			requireNoError(t, h.startOffline())
			waitFor(t, testTimeout, func() bool { return h.status().Mirror.Readable })
			h.remote.SetHook(refuseConnections)
			h.remote.DropConnections()
			h.waitForState(syncengine.StateOffline)

			remove := func() {
				requireNoError(t, os.Chmod(dir, 0o755))
				requireNoError(t, os.Remove(filepath.Join(dir, "b.md")))
			}
			if whileRunning {
				remove()
				waitFor(t, testTimeout, func() bool { return !h.status().Mirror.Readable })
			}
			h.stop()
			if !whileRunning {
				remove()
			}
			for start := 1; start <= 3; start++ {
				requireNoError(t, h.startOffline())
				if h.status().Mirror.Readable {
					t.Fatalf("readable without b.md at offline start %d", start)
				}
				h.stop()
			}

			h.remote.SetHook(nil)
			requireNoError(t, h.startOffline())
			waitFor(t, testTimeout, func() bool { return h.status().Mirror.Readable })
			if body, err := os.ReadFile(filepath.Join(dir, "b.md")); err != nil || string(body) != "beta" {
				t.Fatalf("b.md: %q, %v", body, err)
			}

			// That is not forgotten either.
			h.remote.SetHook(refuseConnections)
			h.stop()
			requireNoError(t, h.startOffline())
			if !h.status().Mirror.Readable {
				t.Fatal("not readable after the repair")
			}
		})
	}
}

func TestRejectedChangesAreInTheReplies(t *testing.T) {
	const header, field = "X-Ob1-Rejected-Changes", `"rejected_changes"`
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("alpha"), "b.md": []byte("beta"), "docs/c.md": []byte("c")})
	for _, resp := range []apiResponse{h.get("a.md"), h.put("new.md", "1", nil), h.put("a.md", "x", nil), h.request(http.MethodGet, "/api/status", nil, testAPIToken)} {
		if resp.header.Get(header) != "" || strings.Contains(resp.body, field) {
			t.Fatalf("without rejected changes: %v %s", resp.header, resp.body)
		}
	}

	// This write finds the change itself.
	h.tamper("a.md", "secret text of the agent")
	resp := h.put("a.md", "alpha 2", map[string]string{"If-Match": etagOf("alpha")})
	resp.require(t, http.StatusOK, field, `"count": 1`, "send changes through this API")
	if resp.header.Get(header) != "1" {
		t.Fatalf("headers %v", resp.header)
	}
	for _, resp := range []apiResponse{
		h.put("a.md", "x", nil), h.put("a.md", "x", map[string]string{"If-Match": "old"}), h.put("", "x", nil),
		h.post("/api/append/a.md", "more"), h.edit("a.md", "more", "less"), h.edit("a.md", "none", "x"), h.delete("docs", ""), h.rename("none.md", "c.md", "x"), h.delete("b.md", ""), h.post("/api/list", ""),
	} {
		if !strings.Contains(resp.body, field) || resp.header.Get(header) != "1" {
			t.Errorf("status %d, headers %v: %s", resp.status, resp.header, resp.body)
		}
	}
	reads := append([]apiResponse{h.delete("b.md", etagOf("beta")), h.get("a.md"), h.get("none.md")}, h.request(http.MethodGet, "/api", nil, testAPIToken))
	for _, resp := range reads {
		if resp.header.Get(header) != "1" || strings.Contains(resp.body, field) {
			t.Errorf("status %d, headers %v: %s", resp.status, resp.header, resp.body)
		}
	}
	if resp := h.request(http.MethodGet, "/api/list", nil, "wrong"); resp.header.Get(header) != "" {
		t.Error("it is told without a token")
	}
	resp = h.request(http.MethodGet, "/api/status", nil, testAPIToken)
	if foreign := h.status().Mirror.Foreign; foreign.LastDay != 1 || foreign.Recent[0].Size != 24 || foreign.Recent[0].At.IsZero() || strings.Contains(resp.body, "secret") {
		t.Fatalf("status %s", resp.body)
	}
}
