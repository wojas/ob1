package apiserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wojas/ob1/internal/testserver"
)

func TestPutFailsWhenUploadPieceIsNotAcknowledged(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("old")})
	etag := h.get("a.md").header.Get("ETag")

	replies := map[string]int{
		// Nobody knows what the server did.
		`{}`:              http.StatusBadGateway,
		`{"res":"weird"}`: http.StatusBadGateway,
		`{"op":"other"}`:  http.StatusBadGateway,
	}
	for _, reply := range testserver.ErrorReplies {
		replies[reply] = http.StatusInternalServerError
	}
	for reply, status := range replies {
		h.remote.SetHook(faultOn("chunk", "a.md", testserver.Fault{Reply: reply}))
		resp := h.put("a.md", "new", map[string]string{"If-Match": etag})
		if resp.status != status {
			t.Fatalf("PUT with ack %s: status=%d want %d body=%s", reply, resp.status, status, resp.body)
		}
		h.sync()
		if got := h.get("a.md"); got.body != "old" || got.header.Get("ETag") != etag {
			t.Fatalf("mirror changed after ack %s: %q", reply, got.body)
		}
	}

	// The same for changes without a body.
	for _, reply := range testserver.ErrorReplies {
		h.remote.SetHook(faultOn("push", "a.md", testserver.Fault{Reply: reply}))
		if resp := h.delete("a.md", etag); resp.status != http.StatusInternalServerError {
			t.Fatalf("DELETE with reply %s: status=%d body=%s", reply, resp.status, resp.body)
		}
		h.remote.SetHook(faultOn("push", "dir", testserver.Fault{Reply: reply}))
		if resp := h.put("dir/b.md", "b", nil); resp.status != http.StatusInternalServerError {
			t.Fatalf("PUT with reply %s to the folder: status=%d body=%s", reply, resp.status, resp.body)
		}
	}
	h.sync()
	if got := h.get("a.md"); got.body != "old" || h.get("dir").status != http.StatusNotFound {
		t.Fatalf("mirror changed after a refused change: %q", got.body)
	}

	h.remote.SetHook(nil)
	if resp := h.put("a.md", "new", map[string]string{"If-Match": etag}); resp.status != http.StatusOK {
		t.Fatalf("PUT after recovery status=%d body=%s", resp.status, resp.body)
	}
}

func TestStartupReplacesDamagedMirrorFiles(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("alpha"), "dir/b.md": []byte("beta"), "c.md": []byte("gamma")})
	h.stop()
	h.tamper("a.md", "ALPHA") // same size
	h.tamper("dir/b.md", "")
	outside := filepath.Join(h.root, "outside")
	makeWritable(h.mirrorPath(""))
	if err := os.Rename(h.mirrorPath("c.md"), outside); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, h.mirrorPath("c.md")); err != nil {
		t.Fatal(err)
	}

	if err := h.start(); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{"a.md": "alpha", "dir/b.md": "beta", "c.md": "gamma"} {
		if got := h.get(path); got.status != http.StatusOK || got.body != want {
			t.Fatalf("%s after restart: status=%d body=%q", path, got.status, got.body)
		}
		h.requireSameETag(path)
	}
}

func TestStartupSetsCorruptIndexAside(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("alpha")})
	cacheDir := filepath.Join(h.root, ".ob1", "api-cache")
	for i, corrupt := range []string{"", "{\"version\": 1, \"entr", "[]"} {
		h.stop()
		if err := os.WriteFile(filepath.Join(cacheDir, "index.json"), []byte(corrupt), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := h.start(); err != nil {
			t.Fatalf("start with index %q: %v", corrupt, err)
		}
		if got := h.get("a.md"); got.body != "alpha" {
			t.Fatalf("note after start with index %q: %q", corrupt, got.body)
		}
		kept, err := filepath.Glob(filepath.Join(cacheDir, "index.json.corrupt-*"))
		if err != nil || len(kept) != i+1 {
			t.Fatalf("kept indexes %v, err=%v", kept, err)
		}
		if body, err := os.ReadFile(kept[i]); err != nil || string(body) != corrupt {
			t.Fatalf("kept index has %q, err=%v", body, err)
		}
	}
}

// A body that is not the listed version must not be served: an agent could
// combine it with the ETag from the listing and overwrite a version it has
// never seen.
func TestDamagedMirrorFileIsNotServed(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("alpha")})
	h.tamper("a.md", "")
	got := h.get("a.md")
	if got.status != http.StatusServiceUnavailable || got.header.Get("ETag") != "" || !strings.Contains(got.body, "hint") {
		t.Fatalf("GET damaged file: status=%d etag=%q body=%s", got.status, got.header.Get("ETag"), got.body)
	}
	h.sync()
	h.requireSameETag("a.md")
	makeWritable(h.mirrorPath(""))
	if err := os.Remove(h.mirrorPath("a.md")); err != nil {
		t.Fatal(err)
	}
	if got := h.get("a.md"); got.status != http.StatusServiceUnavailable {
		t.Fatalf("GET removed file: status=%d body=%s", got.status, got.body)
	}
	h.sync()
	h.requireSameETag("a.md")
}

// A download that fails must not hold up others, and a note that then returns
// to its older version must have that version in the mirror.
func TestMirrorFollowsNoteThatRevertsAfterFailedSync(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("one"), "b.md": []byte("one")})
	h.remote.SetHook(faultOn("pull", "b.md", testserver.Fault{Reply: `{"err":"boom"}`}))
	for _, path := range []string{"a.md", "b.md"} {
		if err := h.remote.SetFileBody(path, []byte("two")); err != nil {
			t.Fatal(err)
		}
	}
	h.sync()
	if got := h.get("a.md"); got.body != "two" {
		t.Fatalf("a.md is %q while b.md cannot be downloaded", got.body)
	}
	h.requireSameETag("a.md")
	if got := h.get("b.md"); got.body != "one" {
		t.Fatalf("b.md is %q, want the previous version", got.body)
	}
	h.requireSameETag("b.md")

	h.remote.SetHook(nil)
	if err := h.remote.SetFileBody("a.md", []byte("one")); err != nil {
		t.Fatal(err)
	}
	h.sync()
	if got := h.get("a.md"); got.body != "one" {
		t.Fatalf("a.md is %q, status %d", got.body, got.status)
	}
	h.requireSameETag("a.md")
	waitFor(t, 5*time.Second, func() bool { return h.get("b.md").body == "two" })
	h.requireSameETag("b.md")
}

func TestPutPreconditionsOnExistence(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"gone.md": []byte("text"), "moved.md": []byte("text"), "there.md": []byte("text")})
	etag := h.get("gone.md").header.Get("ETag")
	if err := h.remote.DeleteFile("gone.md"); err != nil {
		t.Fatal(err)
	}
	if err := h.remote.RenameFile("moved.md", "new-name.md"); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{"gone.md", "moved.md"} {
		resp := h.put(path, "zombie", map[string]string{"If-Match": etag})
		if resp.status != http.StatusPreconditionFailed || !strings.Contains(resp.body, "deleted or renamed") {
			t.Fatalf("PUT If-Match on missing %s: status=%d body=%s", path, resp.status, resp.body)
		}
		if _, exists := h.remote.FileBody(path); exists {
			t.Fatalf("%s was recreated", path)
		}
	}
	if resp := h.put("gone.md", "again", nil); resp.status != http.StatusOK {
		t.Fatalf("PUT without If-Match on a missing path: status=%d body=%s", resp.status, resp.body)
	}

	for _, tc := range []struct {
		path    string
		headers map[string]string
		status  int
	}{
		{"there.md", map[string]string{"If-None-Match": "*"}, http.StatusPreconditionFailed},
		{"there.md", map[string]string{"If-None-Match": etag}, http.StatusBadRequest},
		{"there.md", map[string]string{"If-None-Match": "*", "If-Match": etag}, http.StatusBadRequest},
		{"created.md", map[string]string{"If-None-Match": "*"}, http.StatusOK},
		{"created.md", map[string]string{"If-None-Match": "*"}, http.StatusPreconditionFailed},
	} {
		if resp := h.put(tc.path, "body of "+tc.path, tc.headers); resp.status != tc.status {
			t.Fatalf("PUT %s with %v: status=%d want %d body=%s", tc.path, tc.headers, resp.status, tc.status, resp.body)
		}
	}
	if body, _ := h.remote.FileBody("there.md"); string(body) != "text" {
		t.Fatalf("there.md was overwritten with %q", body)
	}
}

func TestStatePathsAreRefused(t *testing.T) {
	const plugin = ".obsidian/plugins/p/main.js"
	h := newAPIHarness(t, map[string][]byte{
		".ob1/vault.json": []byte("planted"), ".OB1/x": []byte("planted"), "a/.ob1/x": []byte("planted"),
		plugin: []byte("v1"),
	})

	if list := h.request(http.MethodGet, "/api/list", nil, testAPIToken); strings.Contains(strings.ToLower(list.body), ".ob1") {
		t.Fatalf("listing shows state paths: %s", list.body)
	}
	for _, path := range []string{".ob1", ".ob1/vault.json", ".OB1/x", "a/.ob1/x", "a/%2Eob1/new"} {
		if h.mirrorHas(strings.ReplaceAll(path, "%2E", ".")) {
			t.Fatalf("%s was mirrored", path)
		}
		if resp := h.get(path); resp.status != http.StatusBadRequest || !strings.Contains(resp.body, "private ob1 state") {
			t.Fatalf("GET %s: status=%d body=%s", path, resp.status, resp.body)
		}
		if resp := h.put(path, "x", nil); resp.status != http.StatusBadRequest {
			t.Fatalf("PUT %s: status=%d", path, resp.status)
		}
		resp := h.requestWithHeaders(http.MethodDelete, "/api/notes/"+path, nil, map[string]string{
			"Authorization": "Bearer " + testAPIToken, "If-Match": "x",
		})
		if resp.status != http.StatusBadRequest {
			t.Fatalf("DELETE %s: status=%d", path, resp.status)
		}
	}
	if body, _ := h.remote.FileBody(".ob1/vault.json"); string(body) != "planted" {
		t.Fatalf("remote state path changed to %q", body)
	}

	etag := h.get(plugin).header.Get("ETag")
	if resp := h.put(plugin, "v2", map[string]string{"If-Match": etag}); resp.status != http.StatusOK {
		t.Fatalf("PUT %s: status=%d body=%s", plugin, resp.status, resp.body)
	}
	if got := h.get(plugin); got.body != "v2" {
		t.Fatalf("GET %s: %q", plugin, got.body)
	}
}

// badPulls are replies that must never end up as a file: all known error
// shapes, an empty file, and a size that does not match the pieces.
var badPulls = append([]string{
	`{"size":0,"pieces":0}`,
	`{"size":5,"pieces":0}`,
	`{}`,
}, testserver.ErrorReplies...)

func TestFailedDownloadNeverReachesTheMirror(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("old")})
	for _, reply := range badPulls {
		h.remote.SetHook(faultOn("pull", "a.md", testserver.Fault{Reply: reply}))
		if err := h.remote.SetFileBody("a.md", []byte("new "+reply)); err != nil {
			t.Fatal(err)
		}
		h.sync()
		if unavailable := h.manager.Status().Unavailable; unavailable.Count != 1 || unavailable.List[0].Path != "a.md" {
			t.Fatalf("unavailable files after pull reply %s: %+v", reply, unavailable)
		}
		if got := h.get("a.md"); got.body != "old" {
			t.Fatalf("mirror has %q after pull reply %s", got.body, reply)
		}
	}

	h.remote.SetHook(nil)
	waitFor(t, 5*time.Second, func() bool { return strings.HasPrefix(h.get("a.md").body, "new ") })
	h.requireSameETag("a.md")
}

// One file that cannot be downloaded must not prevent the start.
func TestFailedDownloadAtStartupIsRetried(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("old"), "b.md": []byte("old")})
	for i, reply := range badPulls {
		h.stop()
		h.remote.SetHook(faultOn("pull", "a.md", testserver.Fault{Reply: reply}))
		for _, path := range []string{"a.md", "b.md"} {
			if err := h.remote.SetFileBody(path, fmt.Appendf(nil, "precious %d", i)); err != nil {
				t.Fatal(err)
			}
		}
		if err := h.start(); err != nil {
			t.Fatalf("start with pull reply %s: %v", reply, err)
		}
		if got := h.get("a.md"); got.body != "old" {
			t.Fatalf("a.md after pull reply %s: status=%d body=%q", reply, got.status, got.body)
		}
		if got := h.get("b.md"); got.body != fmt.Sprintf("precious %d", i) {
			t.Fatalf("b.md after pull reply %s: status=%d body=%q", reply, got.status, got.body)
		}
	}

	h.remote.SetHook(nil)
	want := fmt.Sprintf("precious %d", len(badPulls)-1)
	waitFor(t, 5*time.Second, func() bool { return h.get("a.md").body == want })
}

func TestEmptyNotes(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"empty.md": {}})
	const emptyETag = `"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"`
	if got := h.get("empty.md"); got.status != http.StatusOK || got.body != "" || got.header.Get("ETag") != emptyETag {
		t.Fatalf("GET empty note status=%d body=%q etag=%s", got.status, got.body, got.header.Get("ETag"))
	}
	if got := h.put("empty.md", "text", map[string]string{"If-Match": emptyETag}); got.status != http.StatusOK {
		t.Fatalf("PUT over empty note status=%d body=%s", got.status, got.body)
	}
	if got := h.put("new-empty.md?empty=true", "", nil); got.status != http.StatusOK {
		t.Fatalf("PUT empty note status=%d body=%s", got.status, got.body)
	}

	h.stop()
	if err := h.start(); err != nil {
		t.Fatal(err)
	}
	if got := h.get("new-empty.md"); got.status != http.StatusOK || got.body != "" || got.header.Get("ETag") != emptyETag {
		t.Fatalf("GET after restart status=%d body=%q", got.status, got.body)
	}
	if got := h.get("empty.md"); got.body != "text" {
		t.Fatalf("GET filled note after restart: %q", got.body)
	}
}

func faultOn(op string, path string, fault testserver.Fault) testserver.Hook {
	return func(ev testserver.Event) testserver.Fault {
		if ev.Op == op && ev.Path == path {
			return fault
		}
		return testserver.Fault{}
	}
}

// stop ends the current manager; start runs a new one on the same directory.
func (h *apiHarness) stop() {
	h.t.Helper()
	h.httpServer.Close()
	if err := h.manager.Close(); err != nil {
		h.t.Fatalf("close manager: %v", err)
	}
}

func (h *apiHarness) start() error {
	h.t.Helper()
	if err := h.startOffline(); err != nil {
		return err
	}
	h.sync()
	return nil
}

// startOffline does not wait for the first sync.
func (h *apiHarness) startOffline() error {
	h.t.Helper()
	manager := newTestManager(h.root, h.logger, h.userToken, h.vaultState)
	manager.writes, manager.config.AllowWrite = h.limit, h.limit.Check
	if h.configure != nil {
		h.configure(&manager.config)
	}
	if err := manager.Start(context.Background()); err != nil {
		return err
	}
	h.manager = manager
	h.httpServer = httptest.NewServer(NewServer(testAPIToken, manager, h.logger).Handler())
	h.t.Cleanup(func() {
		defer func() {
			makeWritable(h.root)
			makeWritable(manager.engine.FilesDir())
		}()
		h.httpServer.Close()
		_ = manager.Close()
	})
	return nil
}

func (h *apiHarness) mirrorPath(path string) string {
	return filepath.Join(h.root, ".ob1", "api-cache", "files", filepath.FromSlash(path))
}

func (h *apiHarness) mirrorHas(path string) bool {
	_, err := os.Lstat(h.mirrorPath(path))
	return err == nil
}

func (h *apiHarness) tamper(path string, body string) {
	h.t.Helper()
	makeWritable(h.mirrorPath(""))
	_ = os.Chmod(h.mirrorPath(path), 0o600)
	if err := os.WriteFile(h.mirrorPath(path), []byte(body), 0o600); err != nil {
		h.t.Fatal(err)
	}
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

// meddle makes one change in a mirror. If a scan makes the folders read-only again just
// before it, it is tried again.
func meddle(t *testing.T, dir string, change func() error) {
	t.Helper()
	var err error
	for range 100 {
		makeWritable(dir)
		if err = change(); !os.IsPermission(err) {
			break
		}
	}
	requireNoError(t, err)
}

// requireSameETag checks that GET and the listing agree on the ETag.
func (h *apiHarness) requireSameETag(path string) {
	h.t.Helper()
	resp := h.request(http.MethodGet, "/api/list", nil, testAPIToken)
	var list struct{ Entries []EntryDTO }
	if err := json.Unmarshal([]byte(resp.body), &list); err != nil {
		h.t.Fatal(err)
	}
	for _, entry := range list.Entries {
		if entry.Path != path {
			continue
		}
		got := h.get(path)
		if etag := got.header.Get("X-Ob1-ETag"); got.status != http.StatusOK || etag == "" || etag != entry.ETag {
			h.t.Fatalf("%s: GET status=%d etag=%q, listing etag=%q", path, got.status, etag, entry.ETag)
		}
		return
	}
	h.t.Fatalf("%s is not listed", path)
}

func (h *apiHarness) get(path string) apiResponse {
	h.t.Helper()
	return h.request(http.MethodGet, "/api/notes/"+path, nil, testAPIToken)
}

func (h *apiHarness) put(path string, body string, headers map[string]string) apiResponse {
	h.t.Helper()
	all := map[string]string{"Authorization": "Bearer " + testAPIToken}
	for key, value := range headers {
		all[key] = value
	}
	return h.requestWithHeaders(http.MethodPut, "/api/notes/"+path, strings.NewReader(body), all)
}
