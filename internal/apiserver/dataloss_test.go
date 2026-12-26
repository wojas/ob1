package apiserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/wojas/ob1/internal/testserver"
)

func TestPutFailsWhenUploadPieceIsNotAcknowledged(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("old")})
	etag := h.get("a.md").header.Get("ETag")

	replies := append([]string{`{}`, `{"res":"weird"}`, `{"op":"other"}`, `{"res":"ok","err":"boom"}`}, testserver.ErrorReplies...)
	for _, reply := range replies {
		h.remote.SetHook(faultOn("chunk", "a.md", testserver.Fault{Reply: reply}))
		resp := h.put("a.md", "new", map[string]string{"If-Match": etag})
		if resp.status != http.StatusInternalServerError {
			t.Fatalf("PUT with ack %s: status=%d body=%s", reply, resp.status, resp.body)
		}
		if got := h.get("a.md"); got.body != "old" || got.header.Get("ETag") != etag {
			t.Fatalf("mirror changed after ack %s: %q", reply, got.body)
		}
	}

	h.remote.SetHook(nil)
	if resp := h.put("a.md", "new", map[string]string{"If-Match": etag}); resp.status != http.StatusOK {
		t.Fatalf("PUT after recovery status=%d body=%s", resp.status, resp.body)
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
		if err := h.manager.Refresh(context.Background()); err == nil {
			t.Fatalf("refresh succeeded with pull reply %s", reply)
		}
		if got := h.get("a.md"); got.body != "old" {
			t.Fatalf("mirror has %q after pull reply %s", got.body, reply)
		}
	}

	h.remote.SetHook(nil)
	if err := h.manager.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := h.get("a.md"); !strings.HasPrefix(got.body, "new ") {
		t.Fatalf("mirror has %q after recovery", got.body)
	}
}

func TestFailedDownloadAtStartupIsRetried(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("old")})
	h.stop()
	if err := h.remote.SetFileBody("a.md", []byte("precious")); err != nil {
		t.Fatal(err)
	}
	for _, reply := range badPulls {
		h.remote.SetHook(faultOn("pull", "a.md", testserver.Fault{Reply: reply}))
		if err := h.start(); err == nil {
			t.Fatalf("start succeeded with pull reply %s", reply)
		}
	}

	h.remote.SetHook(nil)
	if err := h.start(); err != nil {
		t.Fatal(err)
	}
	if got := h.get("a.md"); got.body != "precious" {
		t.Fatalf("mirror has %q after recovery", got.body)
	}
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
	if got := h.put("new-empty.md", "", nil); got.status != http.StatusOK {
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
	manager := NewManager(h.root, h.logger, h.userToken, h.vaultState)
	if err := manager.Start(context.Background()); err != nil {
		return err
	}
	h.manager = manager
	h.httpServer = httptest.NewServer(NewServer(testAPIToken, manager, h.logger).Handler())
	h.t.Cleanup(func() {
		h.httpServer.Close()
		_ = manager.Close()
	})
	return nil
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
