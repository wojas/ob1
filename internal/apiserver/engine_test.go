package apiserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wojas/ob1/internal/syncengine"
	"github.com/wojas/ob1/internal/testserver"
)

// These tests cover how the behavior of the sync engine shows in HTTP. The
// engine has more detailed tests of its own.

func TestPutAfterUnseenRemoteEditIsRefused(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("old"), "b.md": []byte("old")})
	var once sync.Once
	h.remote.SetHook(func(ev testserver.Event) testserver.Fault {
		if ev.Op != "ping" {
			return testserver.Fault{}
		}
		return testserver.Fault{Before: func() {
			once.Do(func() {
				for _, path := range []string{"a.md", "b.md"} {
					if err := h.remote.SetFileBody(path, []byte("theirs")); err != nil {
						t.Error(err)
					}
				}
			})
		}}
	})
	etag := h.get("a.md").header.Get("ETag")
	if resp := h.put("a.md", "mine", map[string]string{"If-Match": etag}); resp.status != http.StatusPreconditionFailed {
		t.Fatalf("PUT: status=%d body=%s", resp.status, resp.body)
	}
	if resp := h.delete("b.md", etag); resp.status != http.StatusPreconditionFailed {
		t.Fatalf("DELETE: status=%d body=%s", resp.status, resp.body)
	}
	h.sync()
	for _, path := range []string{"a.md", "b.md"} {
		if body, _ := h.remote.FileBody(path); string(body) != "theirs" {
			t.Fatalf("%s is %q on the server", path, body)
		}
		if got := h.get(path); got.body != "theirs" {
			t.Fatalf("%s is %q in the mirror", path, got.body)
		}
		h.requireSameETag(path)
	}
}

func TestWriteStatusWhenTheConnectionFails(t *testing.T) {
	quick := func(cfg *syncengine.Config) {
		cfg.PingTimeout, cfg.RequestTimeout, cfg.TransferTimeout = 50*time.Millisecond, 50*time.Millisecond, 50*time.Millisecond
	}
	for _, tc := range []struct {
		name, op string
		fault    testserver.Fault
		status   int
	}{
		{"silent before the upload", "ping", testserver.Fault{Silent: true}, http.StatusServiceUnavailable},
		{"dropped before the upload", "ping", testserver.Fault{Drop: true}, http.StatusServiceUnavailable},
		{"silent during the upload", "chunk", testserver.Fault{Silent: true}, http.StatusGatewayTimeout},
		{"dropped during the upload", "chunk", testserver.Fault{Drop: true}, http.StatusBadGateway},
		{"dropped after the upload", "chunk", testserver.Fault{LoseReply: true}, http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newAPIHarness(t, map[string][]byte{"a.md": []byte("old")})
			h.stop()
			h.configure = quick
			if err := h.start(); err != nil {
				t.Fatal(err)
			}
			etag := h.get("a.md").header.Get("ETag")
			h.remote.SetHook(func(ev testserver.Event) testserver.Fault {
				if ev.Op == tc.op {
					return tc.fault
				}
				return testserver.Fault{}
			})
			resp := h.put("a.md", "new", map[string]string{"If-Match": etag})
			if resp.status != tc.status || !strings.Contains(resp.body, "hint") {
				t.Fatalf("status=%d want %d body=%s", resp.status, tc.status, resp.body)
			}
			if seconds, err := strconv.Atoi(resp.header.Get("Retry-After")); (err == nil && seconds > 0) != (tc.status == http.StatusServiceUnavailable) {
				t.Fatalf("Retry-After %q", resp.header.Get("Retry-After"))
			}
			h.remote.SetHook(nil)
			h.sync()
			want, _ := h.remote.FileBody("a.md")
			if got := h.get("a.md"); got.body != string(want) {
				t.Fatalf("mirror has %q, server %q", got.body, want)
			}
		})
	}
}

func TestPutOverTheServerLimit(t *testing.T) {
	h := newAPIHarnessWithOptions(t, testserver.Options{PerFileMax: 50})
	if resp := h.put("a.md", strings.Repeat("x", 50), nil); resp.status != http.StatusRequestEntityTooLarge {
		t.Fatalf("status=%d body=%s", resp.status, resp.body)
	}
	if resp := h.put("a.md", "x", nil); resp.status != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.status, resp.body)
	}
}

// A folder is a change of its own, and stays if the file in it is refused.
func TestFoldersOfARefusedWrite(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("a"), "old/x.md": []byte("x")})
	writes := []struct {
		name  string
		write func(path string) apiResponse
	}{
		{"put", func(path string) apiResponse { return h.put(path, "new", nil) }},
		{"append", func(path string) apiResponse { return h.post("/api/append/"+path, "new") }},
		{"rename", func(path string) apiResponse { return h.rename("a.md", path, etagOf("a")) }},
	}
	for _, tc := range writes {
		folder := "old/" + tc.name
		path := folder + "/deep/new.md"
		h.remote.SetHook(faultOn("push", path, testserver.Fault{Reply: `{"err":"boom"}`}))
		resp := tc.write(path)
		resp.require(t, http.StatusInternalServerError, "boom", createdFoldersHint)
		var reply struct {
			Folders []string `json:"created_folders"`
		}
		requireNoError(t, json.Unmarshal([]byte(resp.body), &reply))
		if fmt.Sprint(reply.Folders) != fmt.Sprint([]string{folder, folder + "/deep"}) {
			t.Fatalf("%s: %s", tc.name, resp.body)
		}
		// They exist now, so another refusal does not name them.
		if resp := tc.write(path); resp.status != http.StatusInternalServerError || strings.Contains(resp.body, "created_folders") {
			t.Fatalf("%s: %s", tc.name, resp.body)
		}
		// An unknown outcome names them too, also where the API has other words for it.
		h.remote.SetHook(faultOn("push", folder+"/2/new.md", testserver.Fault{Drop: true}))
		tc.write(folder+"/2/new.md").require(t, http.StatusBadGateway, createdFoldersHint, `"created_folders"`)
		h.remote.SetHook(nil)
		h.sync()
	}
	h.requireContents(map[string]string{"a.md": "a", "old/x.md": "x"})
}

func TestPutThatCannotBeMirrored(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("old")})
	// Something foreign is in the way, and it cannot be moved aside.
	rejected := filepath.Join(h.root, ".ob1", "api-cache", "rejected")
	requireNoError(t, os.WriteFile(rejected, nil, 0o600))
	h.tamper("dir", "in the way")
	h.put("dir/new.md", "new", nil).require(t, http.StatusOK, `"mirror": "pending"`)
	h.get("dir/new.md").require(t, http.StatusServiceUnavailable)
	h.get("a.md").require(t, http.StatusOK, "old")
	requireNoError(t, os.Remove(rejected))
	waitFor(t, 5*time.Second, func() bool { return h.get("dir/new.md").body == "new" })
	h.requireSameETag("dir/new.md")
}

func TestFileWithoutACopy(t *testing.T) {
	h := newAPIHarness(t, nil)
	h.remote.SetHook(faultOn("pull", "a.md", testserver.Fault{Reply: `{"err":"boom"}`}))
	if err := h.remote.SetFileBody("a.md", []byte("text")); err != nil {
		t.Fatal(err)
	}
	h.sync()
	got := h.get("a.md")
	if got.status != http.StatusServiceUnavailable || !strings.Contains(got.body, "boom") || got.header.Get("Retry-After") == "" || got.header.Get("ETag") != "" {
		t.Fatalf("status=%d headers=%v body=%s", got.status, got.header, got.body)
	}
	if list := h.request(http.MethodGet, "/api/list", nil, testAPIToken); !strings.Contains(list.body, "a.md") || strings.Contains(list.body, "etag") {
		t.Fatalf("listing %s", list.body)
	}
	if resp := h.put("a.md", "x", nil); resp.status != http.StatusPreconditionRequired {
		t.Fatalf("PUT status=%d body=%s", resp.status, resp.body)
	}
	h.remote.SetHook(nil)
	waitFor(t, 5*time.Second, func() bool { return h.get("a.md").body == "text" })
}

func TestPathInAnotherUnicodeForm(t *testing.T) {
	const nfc, nfd = "caf\u00e9/a.md", "cafe\u0301/a.md"
	h := newAPIHarness(t, map[string][]byte{nfc: []byte("text")})
	got := h.get(url.PathEscape(nfd))
	exact := got.header.Get("X-Ob1-Path")
	if got.status != http.StatusOK || got.body != "text" || exact != "caf%C3%A9/a.md" {
		t.Fatalf("GET status=%d path=%q body=%s", got.status, exact, got.body)
	}
	if list := h.get(url.PathEscape("cafe\u0301")); list.status != http.StatusOK || !strings.Contains(list.body, nfc) || list.header.Get("X-Ob1-Path") != "caf%C3%A9" {
		t.Fatalf("folder status=%d headers=%v body=%s", list.status, list.header, list.body)
	}
	etag := map[string]string{"If-Match": got.header.Get("ETag")}
	for _, resp := range []apiResponse{h.put(url.PathEscape(nfd), "new", etag), h.put(url.PathEscape(nfd), "new", nil), h.delete(url.PathEscape(nfd), etag["If-Match"])} {
		if resp.status != http.StatusConflict || !strings.Contains(resp.body, "/api/notes/"+exact) {
			t.Fatalf("write status=%d body=%s", resp.status, resp.body)
		}
	}
	if resp := h.put(exact, "new", etag); resp.status != http.StatusOK || !strings.Contains(resp.body, nfc) {
		t.Fatalf("PUT status=%d body=%s", resp.status, resp.body)
	}
	if body, _ := h.remote.FileBody(nfc); string(body) != "new" {
		t.Fatalf("server has %q", body)
	}
}

func (h *apiHarness) delete(path string, etag string) apiResponse {
	h.t.Helper()
	return h.requestWithHeaders(http.MethodDelete, "/api/notes/"+path, nil, map[string]string{
		"Authorization": "Bearer " + testAPIToken, "If-Match": etag,
	})
}
