package apiserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/wojas/ob1/internal/testserver"
	"github.com/wojas/ob1/internal/vaultcrypto"
)

func (h *apiHarness) post(path string, body string, headers ...string) apiResponse {
	h.t.Helper()
	all := map[string]string{"Authorization": "Bearer " + testAPIToken}
	for i := 0; i < len(headers); i += 2 {
		all[headers[i]] = headers[i+1]
	}
	return h.requestWithHeaders(http.MethodPost, path, strings.NewReader(body), all)
}

func (h *apiHarness) rename(from string, to string, etag string) apiResponse {
	h.t.Helper()
	body, err := json.Marshal(map[string]string{"from": from, "to": to})
	if err != nil {
		h.t.Fatal(err)
	}
	return h.post("/api/rename", string(body), "If-Match", etag)
}

// requireContents compares the files on the server, and in the mirror.
func (h *apiHarness) requireContents(want map[string]string) {
	h.t.Helper()
	h.sync()
	got := make(map[string]string)
	for path, body := range h.remote.Contents() {
		if !strings.HasSuffix(path, "/") {
			got[path] = body
			if file := h.get(escapePath(path)); file.body != body {
				h.t.Fatalf("%s is %q in the mirror, %q on the server", path, file.body, body)
			}
		}
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		h.t.Fatalf("the vault has %v, want %v", got, want)
	}
}

func (r apiResponse) require(t *testing.T, status int, parts ...string) {
	t.Helper()
	ok := r.status == status && (status < 400 || strings.Contains(r.body, `"hint"`))
	for _, part := range parts {
		ok = ok && strings.Contains(r.body, part)
	}
	if !ok {
		t.Fatalf("status %d, want %d with %q: %s", r.status, status, parts, r.body)
	}
}

func etagOf(body string) string { return vaultcrypto.PlaintextHash([]byte(body)) }

func TestAppendEndpoint(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"log.md": []byte("one"), "bin.md": {0xff, 0xfe}, "dir/x.md": []byte("x")})
	resp := h.post("/api/append/log.md", "two\n")
	resp.require(t, http.StatusOK, `"path": "log.md"`, `"size": 8`, `"created": false`, etagOf("one\ntwo\n"))
	if resp.header.Get("ETag") != quoteETag(etagOf("one\ntwo\n")) || resp.header.Get("X-Ob1-Path") != "log.md" || strings.Contains(resp.body, "repeated") {
		t.Fatalf("headers %v, body %s", resp.header, resp.body)
	}
	h.post("/api/append/log.md?newline=none", "three").require(t, http.StatusOK)
	h.post("/api/append/log.md?newline=none", "+").require(t, http.StatusOK)
	h.post("/api/append/log.md?newline=auto", "four", "If-Match", etagOf("one\ntwo\nthree+")).require(t, http.StatusOK)
	h.post("/api/append/new/day.md", "first").require(t, http.StatusOK, `"created": true`)
	want := map[string]string{"log.md": "one\ntwo\nthree+\nfour", "new/day.md": "first", "bin.md": "\xff\xfe", "dir/x.md": "x"}
	h.requireContents(want)

	h.post("/api/append/log.md", "x", "If-Match", etagOf("one")).require(t, http.StatusPreconditionFailed)
	h.post("/api/append/other.md", "x", "If-Match", etagOf("one")).require(t, http.StatusPreconditionFailed)
	h.post("/api/append/other.md?must_exist=true", "x").require(t, http.StatusNotFound)
	h.post("/api/append/bin.md", "x").require(t, http.StatusConflict, "UTF-8")
	h.post("/api/append/dir", "x").require(t, http.StatusConflict, "folder")
	h.post("/api/append/LOG.md", "x").require(t, http.StatusConflict, "/api/notes/log.md")
	h.post("/api/append/log.md/x.md", "x").require(t, http.StatusConflict)
	h.post("/api/append/log.md", "").require(t, http.StatusBadRequest, "nothing")
	h.post("/api/append/log.md", "\xff").require(t, http.StatusBadRequest, "UTF-8")
	h.post("/api/append/log.md?newline=maybe", "x").require(t, http.StatusBadRequest)
	h.post("/api/append/log.md?mustexist=true", "x").require(t, http.StatusBadRequest, "unknown parameter", "must_exist")
	h.post("/api/append/log.md", "x", "Idempotency-Key", strings.Repeat("k", 300)).require(t, http.StatusBadRequest)
	h.post("/api/append/a/.ob1/x.md", "x").require(t, http.StatusBadRequest, ".ob1")
	h.post("/api/append/", "x").require(t, http.StatusBadRequest)
	h.request(http.MethodPut, "/api/append/log.md", nil, testAPIToken).require(t, http.StatusMethodNotAllowed, "POST")
	h.request(http.MethodPost, "/api/append/log.md", nil, "").require(t, http.StatusUnauthorized)
	h.requireContents(want)
}

func TestAppendAgainWithAKey(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"log.md": []byte("one")})
	var once sync.Once
	h.remote.SetHook(func(ev testserver.Event) (fault testserver.Fault) {
		if ev.Op == "chunk" {
			once.Do(func() { fault = testserver.Fault{LoseReply: true} })
		}
		return fault
	})
	h.post("/api/append/log.md", "two", "Idempotency-Key", "k1").require(t, http.StatusBadGateway, "same Idempotency-Key")
	var resp apiResponse
	waitFor(t, testTimeout, func() bool {
		resp = h.post("/api/append/log.md", "two", "Idempotency-Key", "k1")
		return resp.status != http.StatusServiceUnavailable
	})
	resp.require(t, http.StatusOK, `"repeated": true`, etagOf("one\ntwo"))
	h.post("/api/append/log.md", "three", "Idempotency-Key", "k1").require(t, http.StatusConflict, "another request")
	h.requireContents(map[string]string{"log.md": "one\ntwo"})

	h.remote.SetHook(faultOn("chunk", "log.md", testserver.Fault{Drop: true}))
	h.post("/api/append/log.md", "four", "Idempotency-Key", "k2").require(t, http.StatusBadGateway)
	h.remote.SetHook(nil)
	requireNoError(t, h.remote.DeleteFile("log.md"))
	waitFor(t, testTimeout, func() bool {
		resp = h.post("/api/append/log.md", "four", "Idempotency-Key", "k2")
		return resp.status != http.StatusServiceUnavailable
	})
	resp.require(t, http.StatusConflict, "deleted or renamed", "/api/list")
	h.requireContents(map[string]string{})
}

func TestRenameEndpoint(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("a"), "b.md": []byte("b"), "copy.md": []byte("a"), "dir/x.md": []byte("x"), "spaced caf\u00e9.md": []byte("s")})
	resp := h.rename("a.md", "new/a.md", quoteETag(etagOf("a")))
	resp.require(t, http.StatusOK, `"from": "a.md"`, `"to": "new/a.md"`, etagOf("a"))
	if resp.header.Get("ETag") != quoteETag(etagOf("a")) || resp.header.Get("X-Ob1-Path") != "new/a.md" || strings.Contains(resp.body, "resumed") {
		t.Fatalf("headers %v, body %s", resp.header, resp.body)
	}
	h.rename("a.md", "new/a.md", etagOf("a")).require(t, http.StatusOK, `"resumed": true`)
	h.rename("spaced caf\u00e9.md", "Spaced caf\u00e9.md", etagOf("s")).require(t, http.StatusOK)
	want := map[string]string{"new/a.md": "a", "b.md": "b", "copy.md": "a", "dir/x.md": "x", "Spaced caf\u00e9.md": "s"}
	h.requireContents(want)

	h.rename("b.md", "copy.md", etagOf("b")).require(t, http.StatusConflict, "target exists")
	h.rename("b.md", "dir", etagOf("b")).require(t, http.StatusConflict, "target is a folder", "dir/b.md")
	h.rename("dir", "dir2", "").require(t, http.StatusConflict, "folder", "one by one")
	h.rename("b.md", strings.Repeat("x", 64<<10), etagOf("b")).require(t, http.StatusRequestEntityTooLarge, "64 KiB")
	h.rename("dir", "dir2", etagOf("b")).require(t, http.StatusConflict, "folder", "one by one")
	h.rename("b.md", "b.md", etagOf("b")).require(t, http.StatusConflict, "same path")
	h.rename("B.md", "c.md", etagOf("b")).require(t, http.StatusConflict, "/api/notes/b.md")
	h.rename("b.md", "c.md", "").require(t, http.StatusPreconditionRequired)
	h.rename("b.md", "c.md", etagOf("a")).require(t, http.StatusPreconditionFailed)
	h.rename("missing.md", "c.md", etagOf("a")).require(t, http.StatusNotFound)
	h.rename("missing.md", "b.md", etagOf("a")).require(t, http.StatusNotFound)
	h.rename("b.md", ".ob1/vault.json", etagOf("b")).require(t, http.StatusBadRequest, ".ob1")
	h.rename("x/.OB1/vault.json", "c.md", etagOf("b")).require(t, http.StatusBadRequest, ".ob1")
	h.rename("b.md", "../c.md", etagOf("b")).require(t, http.StatusBadRequest)
	h.rename("b.md", "archive/", etagOf("b")).require(t, http.StatusBadRequest, "file name")
	h.rename("b.md", "", etagOf("b")).require(t, http.StatusBadRequest, "to is required")
	for _, body := range []string{"", "x", `{"from":"b.md","to":"c.md","force":true}`, `{"from":"b.md","to":"c.md"}{}`} {
		h.post("/api/rename", body, "If-Match", etagOf("b")).require(t, http.StatusBadRequest)
	}
	h.post("/api/rename?from=b.md", `{"from":"b.md","to":"c.md"}`, "If-Match", etagOf("b")).require(t, http.StatusBadRequest)
	h.request(http.MethodGet, "/api/rename", nil, testAPIToken).require(t, http.StatusMethodNotAllowed, "POST")
	h.requireContents(want)

	// Two notes with the same text.
	h.rename("new/a.md", "copy.md", etagOf("a")).require(t, http.StatusConflict, "same contents", "DELETE", "resume")
	h.requireContents(want)
	h.post("/api/rename", `{"from":"new/a.md","to":"copy.md","resume":true}`, "If-Match", etagOf("a")).require(t, http.StatusOK, `"resumed": true`)
	delete(want, "new/a.md")
	h.requireContents(want)

	// Another device deletes the source, and there is an unrelated note with its text.
	requireNoError(t, h.remote.SetFileBody("mine.md", []byte("a")))
	h.sync()
	requireNoError(t, h.remote.DeleteFile("mine.md"))
	h.rename("mine.md", "copy.md", etagOf("a")).require(t, http.StatusNotFound, "source does not exist", "same contents", "Nothing was changed", "resume")
	h.post("/api/rename", `{"from":"mine.md","to":"copy.md","resume":true}`, "If-Match", etagOf("a")).require(t, http.StatusOK, `"resumed": true`)
	h.requireContents(want)
}

func TestInterruptedRenameSaysWhatExists(t *testing.T) {
	for _, tc := range []struct {
		path   string
		fault  testserver.Fault
		status int
		want   []string
	}{
		{"b.md", testserver.Fault{Reply: `{"err":"boom"}`}, http.StatusInternalServerError, []string{"boom"}},
		{"b.md", testserver.Fault{LoseReply: true}, http.StatusBadGateway, []string{`"a.md": "exists"`, `"b.md": "unknown"`, "same request", `resume\": true`}},
		{"a.md", testserver.Fault{Reply: `{"err":"boom"}`}, http.StatusInternalServerError, []string{`"a.md": "exists"`, `"b.md": "exists"`, "same request", `resume\": true`}},
		{"a.md", testserver.Fault{Drop: true}, http.StatusBadGateway, []string{`"a.md": "unknown"`, `"b.md": "exists"`, "same request", `resume\": true`}},
	} {
		h := newAPIHarness(t, map[string][]byte{"a.md": []byte("text")})
		h.remote.SetHook(faultOn("push", tc.path, tc.fault))
		h.rename("a.md", "b.md", etagOf("text")).require(t, tc.status, tc.want...)
		h.remote.SetHook(nil)
		var resp apiResponse
		waitFor(t, testTimeout, func() bool {
			resp = h.rename("a.md", "b.md", etagOf("text"))
			return resp.status != http.StatusServiceUnavailable
		})
		resp.require(t, http.StatusOK)
		h.requireContents(map[string]string{"b.md": "text"})
	}

	// Another device edits the source in between.
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("text")})
	var mu sync.Mutex
	pushed := false
	h.remote.SetHook(func(ev testserver.Event) testserver.Fault {
		mu.Lock()
		defer mu.Unlock()
		if ev.Op == "ping" && pushed {
			pushed = false
			return testserver.Fault{Before: func() { requireNoError(t, h.remote.SetFileBody("a.md", []byte("theirs"))) }}
		}
		pushed = pushed || ev.Op == "push"
		return testserver.Fault{}
	})
	h.rename("a.md", "b.md", etagOf("text")).require(t, http.StatusConflict, "both", `"a.md": "exists"`, `"b.md": "exists"`)
	h.requireContents(map[string]string{"a.md": "theirs", "b.md": "text"})
}

func TestPutWithoutABody(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("text"), "empty.md": {}})
	put := func(target string, headers ...string) apiResponse {
		all := map[string]string{"Authorization": "Bearer " + testAPIToken}
		for i := 0; i < len(headers); i += 2 {
			all[headers[i]] = headers[i+1]
		}
		return h.requestWithHeaders(http.MethodPut, "/api/notes/"+target, nil, all)
	}
	put("a.md", "If-Match", etagOf("text")).require(t, http.StatusBadRequest, "?empty=true")
	put("a.md?empty=false", "If-Match", etagOf("text")).require(t, http.StatusBadRequest, "?empty=true")
	put("a.md?force=true", "If-Match", etagOf("text")).require(t, http.StatusBadRequest, "unknown parameter")
	put("a.md?empty=true").require(t, http.StatusPreconditionRequired)
	put("a.md?empty=true", "If-Match", etagOf("old")).require(t, http.StatusPreconditionFailed)
	h.requireContents(map[string]string{"a.md": "text", "empty.md": ""})

	// Every write that leaves an empty file needs the parameter.
	put("new.md").require(t, http.StatusBadRequest, "no text", "?empty=true")
	put("new.md", "If-None-Match", "*").require(t, http.StatusBadRequest, "no text", "?empty=true")
	put("empty.md", "If-Match", etagOf("")).require(t, http.StatusBadRequest, "?empty=true")
	h.post("/api/append/new.md", "").require(t, http.StatusBadRequest, "nothing to append", "?empty=true")
	h.post("/api/append/a.md", "").require(t, http.StatusBadRequest, "nothing to append")
	h.requireContents(map[string]string{"a.md": "text", "empty.md": ""})

	put("new.md?empty=true", "If-None-Match", "*").require(t, http.StatusOK)
	put("empty.md?empty=true", "If-Match", etagOf("")).require(t, http.StatusOK)
	h.post("/api/append/b.md?empty=true&must_exist=true", "").require(t, http.StatusNotFound)
	h.post("/api/append/b.md?empty=true", "", "Idempotency-Key", "k").require(t, http.StatusOK, `"created": true`, `"size": 0`)
	h.post("/api/append/b.md?empty=true", "", "Idempotency-Key", "k").require(t, http.StatusOK, `"repeated": true`)
	h.post("/api/append/a.md?empty=true", "").require(t, http.StatusBadRequest, "nothing to append")
	h.requireContents(map[string]string{"a.md": "text", "b.md": "", "empty.md": "", "new.md": ""})
	put("a.md?empty=true", "If-Match", etagOf("text")).require(t, http.StatusOK, `"size": 0`)
	h.requireContents(map[string]string{"a.md": "", "b.md": "", "empty.md": "", "new.md": ""})
}

func TestHintsOfErrors(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("text")})
	for _, path := range []string{"/api/search", "/api/note/a.md", "/notes/a.md"} {
		resp := h.request(http.MethodGet, path, nil, testAPIToken)
		resp.require(t, http.StatusNotFound, "/api/ripgrep", "/api/append/", "GET /api (")
		if strings.Contains(resp.body, "vault paths") {
			t.Fatalf("%s: %s", path, resp.body)
		}
	}
	h.request(http.MethodGet, "/api/append", nil, testAPIToken).require(t, http.StatusMethodNotAllowed, "POST only with /api/append/")
	h.get("missing.md").require(t, http.StatusNotFound, "ignore_case=true")
	h.post("/api/append/", "x").require(t, http.StatusBadRequest, "after /api/append/")
	big := h.put("a.md", strings.Repeat("x", maxBodySize+1), map[string]string{"If-Match": etagOf("text")})
	big.require(t, http.StatusRequestEntityTooLarge, "64 MiB")

	h.remote.SetHook(faultOn("ping", "", testserver.Fault{Drop: true}))
	resp := h.put("a.md", "x", map[string]string{"If-Match": etagOf("text")})
	resp.require(t, http.StatusServiceUnavailable, `"retry_after_seconds": `+resp.header.Get("Retry-After"))
	h.remote.SetHook(nil)
	h.requireContents(map[string]string{"a.md": "text"})
}
