package apiserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/wojas/ob1/internal/syncengine"
	"github.com/wojas/ob1/internal/testserver"
)

var readPaths = []string{"/api/notes/a.md", "/api/notes", "/api/list", "/api/ripgrep?q=alpha", "/api/properties"}

func refuseConnections(ev testserver.Event) testserver.Fault {
	return testserver.Fault{Drop: ev.Op == "init"}
}

func (h *apiHarness) status() StatusReport {
	h.t.Helper()
	resp := h.request(http.MethodGet, "/api/status", nil, testAPIToken)
	var report StatusReport
	if err := json.Unmarshal([]byte(resp.body), &report); err != nil || resp.status != http.StatusOK {
		h.t.Fatalf("GET /api/status: %d %v\n%s", resp.status, err, resp.body)
	}
	if got := resp.header.Get("X-Ob1-Sync-State"); got == "" {
		h.t.Fatal("GET /api/status has no state header")
	}
	return report
}

func (h *apiHarness) waitForState(want syncengine.State) {
	h.t.Helper()
	waitFor(h.t, 10*time.Second, func() bool { return h.status().State == want })
}

// requireReads checks the status and the state headers of every kind of read.
func (h *apiHarness) requireReads(status int, state syncengine.State) {
	h.t.Helper()
	for _, path := range readPaths {
		resp := h.request(http.MethodGet, path, nil, testAPIToken)
		if resp.status != status || resp.header.Get("X-Ob1-Sync-State") != string(state) {
			h.t.Fatalf("GET %s: status=%d headers=%v body=%s", path, resp.status, resp.header, resp.body)
		}
		if status == http.StatusOK {
			if _, err := time.Parse(time.RFC3339, resp.header.Get("X-Ob1-Last-Sync")); err != nil {
				h.t.Fatalf("GET %s: X-Ob1-Last-Sync: %v", path, err)
			}
		}
	}
}

func (h *apiHarness) requireRefusedWrite(hint string) {
	h.t.Helper()
	resp := h.put("new.md", "x", nil)
	seconds, _ := strconv.Atoi(resp.header.Get("Retry-After"))
	if resp.status != http.StatusServiceUnavailable || seconds <= 0 || !strings.Contains(resp.body, hint) {
		h.t.Fatalf("PUT: status=%d headers=%v body=%s", resp.status, resp.header, resp.body)
	}
}

func requireRipgrep(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("rg is required for ripgrep API tests")
	}
}

func TestStatesInStatusAndHeaders(t *testing.T) {
	requireRipgrep(t)
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("alpha"), "dir/b.md": []byte("beta")})
	h.stop()
	h.configure = func(cfg *syncengine.Config) { cfg.StaleAfter = 400 * time.Millisecond }
	if err := h.start(); err != nil {
		t.Fatal(err)
	}
	h.waitForState(syncengine.StateLive)
	h.requireReads(http.StatusOK, syncengine.StateLive)
	report := h.status()
	if !report.Sync.Connected || !report.Sync.CaughtUp || report.Sync.InitialSync || report.Sync.Cursor == 0 ||
		report.Sync.LastSync.IsZero() || report.Sync.LastFullSync.IsZero() || report.Sync.Connections.Used == 0 ||
		report.Mirror.Files != 2 || report.Mirror.Folders != 1 || report.Mirror.Path != h.manager.CacheFilesDir() ||
		report.Version == "" || report.StartedAt.IsZero() || report.Journal != nil {
		t.Fatalf("status %+v", report)
	}

	// Starting without a connection.
	h.stop()
	h.remote.SetHook(refuseConnections)
	if err := h.startOffline(); err != nil {
		t.Fatal(err)
	}
	h.waitForState(syncengine.StateStale)
	h.requireReads(http.StatusOK, syncengine.StateStale)
	h.requireRefusedWrite("not changed")
	if report := h.status(); report.Sync.Connected || report.Sync.LastError == "" || report.Sync.LastSync.IsZero() {
		t.Fatalf("status %+v", report)
	}

	h.remote.SetHook(nil)
	h.waitForState(syncengine.StateLive)
	h.remote.SetHook(refuseConnections)
	h.remote.DropConnections()
	h.waitForState(syncengine.StateOffline)

	h.remote.SetHook(func(ev testserver.Event) testserver.Fault {
		if ev.Op == "init" {
			return testserver.Fault{Reply: `{"status":"err","msg":"please log in"}`}
		}
		return testserver.Fault{}
	})
	h.waitForState(syncengine.StateAuthRejected)
	h.requireReads(http.StatusOK, syncengine.StateAuthRejected)
	h.requireRefusedWrite("ob1 login")
	if report := h.status(); !report.Sync.AuthRejected || !strings.Contains(report.Sync.LastError, "please log in") {
		t.Fatalf("status %+v", report)
	}

	h.remote.SetHook(faultOn("pull", "dir/b.md", testserver.Fault{Silent: true}))
	h.waitForState(syncengine.StateLive)
	if err := h.remote.SetFileBody("dir/b.md", []byte("beta 2")); err != nil {
		t.Fatal(err)
	}
	h.waitForState(syncengine.StateSyncing)
	h.requireReads(http.StatusOK, syncengine.StateSyncing)
	if report := h.status(); report.Mirror.Pending.Count != 1 || report.Mirror.Pending.Files[0].Path != "dir/b.md" {
		t.Fatalf("status %+v", report)
	}
}

func TestReadsBeforeTheFirstSync(t *testing.T) {
	requireRipgrep(t)
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("alpha"), "b.md": []byte("beta")})
	h.stop()
	h.root = t.TempDir()
	h.remote.SetHook(refuseConnections)
	if err := h.startOffline(); err != nil {
		t.Fatal(err)
	}
	h.waitForState(syncengine.StateOffline)
	h.requireReads(http.StatusServiceUnavailable, syncengine.StateOffline)
	if got := h.get("a.md"); !strings.Contains(got.body, "initial sync in progress") || !strings.Contains(got.body, "/api/status") || got.header.Get("Retry-After") == "" {
		t.Fatalf("GET: headers=%v body=%s", got.header, got.body)
	}
	h.requireRefusedWrite("not changed")
	if report := h.status(); !report.Sync.InitialSync || !report.Sync.LastSync.IsZero() {
		t.Fatalf("status %+v", report)
	}

	// The listing is known, but not every body.
	h.remote.SetHook(faultOn("pull", "b.md", testserver.Fault{Silent: true}))
	waitFor(t, 10*time.Second, func() bool { return h.get("a.md").body == "alpha" })
	if got := h.get("missing.md"); got.status != http.StatusNotFound {
		t.Fatalf("missing.md: %d %s", got.status, got.body)
	}
	for _, path := range []string{"/api/ripgrep?q=beta", "/api/properties"} {
		if got := h.request(http.MethodGet, path, nil, testAPIToken); got.status != http.StatusServiceUnavailable {
			t.Fatalf("%s: %d %s", path, got.status, got.body)
		}
	}
	if report := h.status(); report.Mirror.Files != 2 || report.Mirror.Pending.Count != 1 {
		t.Fatalf("progress %+v", report.Mirror)
	}
}

func TestStatusNeedsAuthAndShowsTheJournal(t *testing.T) {
	h := newAPIHarness(t, nil)
	if got := h.request(http.MethodGet, "/api/status", nil, ""); got.status != http.StatusUnauthorized || got.header.Get("X-Ob1-Sync-State") != "" {
		t.Fatalf("without a token: %d %v", got.status, got.header)
	}
	if got := h.request(http.MethodPost, "/api/status", nil, testAPIToken); got.status != http.StatusMethodNotAllowed {
		t.Fatalf("POST: %d", got.status)
	}
	h.manager.SetJournalStatus(func() any { return map[string]string{"branch": "b"} })
	if got := h.request(http.MethodGet, "/api/status", nil, testAPIToken); !strings.Contains(got.body, `"branch": "b"`) {
		t.Fatalf("status %s", got.body)
	}
}

func TestSecondManagerIsRefused(t *testing.T) {
	h := newAPIHarness(t, nil)
	other := newTestManager(h.root, h.logger, h.userToken, h.vaultState)
	if err := other.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "another `ob1 api`") {
		t.Fatalf("start: %v", err)
	}
	h.stop()
	if err := other.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
}

// The lock comes before everything that a start does with the files of another
// daemon: setting the index aside, pruning, and hashing.
func TestSecondManagerTouchesNothing(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("alpha")})
	cacheDir := filepath.Join(h.root, ".ob1", "api-cache")
	makeWritable(h.mirrorPath(""))
	index, stray := filepath.Join(cacheDir, "index.json"), filepath.Join(cacheDir, "collisions", "stray")
	for _, name := range []string{index, stray, h.mirrorPath("newer.md")} {
		if err := os.WriteFile(name, []byte("not json"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	other := newTestManager(h.root, h.logger, h.userToken, h.vaultState)
	if err := other.Start(context.Background()); err == nil {
		t.Fatal("two managers run")
	}
	for _, name := range []string{index, stray, h.mirrorPath("newer.md")} {
		if body, err := os.ReadFile(name); err != nil || string(body) != "not json" {
			t.Fatalf("%s: %q, %v", name, body, err)
		}
	}
	if h.get("a.md").body != "alpha" {
		t.Fatal("a.md is gone")
	}
	h.stop()
	if err := h.start(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stray); !os.IsNotExist(err) || h.mirrorHas("newer.md") {
		t.Fatalf("a start leaves these files alone, so this test checks nothing: %v", err)
	}
}

func TestLockIsHeldUntilTheEnd(t *testing.T) {
	for _, inTime := range []bool{true, false} {
		h := newAPIHarness(t, map[string][]byte{"a.md": []byte("alpha")})
		h.stop()
		blocked, release := make(chan struct{}), make(chan struct{})
		h.configure = func(cfg *syncengine.Config) {
			if !inTime {
				cfg.CloseGrace = 20 * time.Millisecond
			}
			cfg.Observer = func([]syncengine.Change) {
				close(blocked)
				<-release
			}
		}
		if err := h.start(); err != nil {
			t.Fatal(err)
		}
		if err := h.remote.SetFileBody("a.md", []byte("beta")); err != nil {
			t.Fatal(err)
		}
		<-blocked

		other := newTestManager(h.root, h.logger, h.userToken, h.vaultState)
		closed := make(chan error, 1)
		go func() { closed <- h.manager.Close() }()
		if !inTime {
			if err := <-closed; !errors.Is(err, syncengine.ErrStillRunning) {
				t.Fatalf("Close: %v", err)
			}
		}
		for range 20 {
			if err := other.Lock(); err == nil {
				t.Fatal("the lock is free while the engine still runs")
			}
			time.Sleep(5 * time.Millisecond)
		}
		close(release)
		if !inTime {
			continue
		}
		waitFor(t, 5*time.Second, func() bool { return other.Lock() == nil })
		if body, err := os.ReadFile(filepath.Join(h.root, ".ob1", "api-cache", "index.json")); err != nil || !strings.Contains(string(body), `"clean": true`) {
			t.Fatalf("the index was not final when the lock was free: %v", err)
		}
		if err := errors.Join(<-closed, other.Close()); err != nil {
			t.Fatal(err)
		}
	}
}
