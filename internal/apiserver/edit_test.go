package apiserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wojas/ob1/internal/syncengine"
	"github.com/wojas/ob1/internal/testserver"
)

func (h *apiHarness) edit(target string, old string, new string, headers ...string) apiResponse {
	h.t.Helper()
	body, err := json.Marshal(map[string]string{"old": old, "new": new})
	requireNoError(h.t, err)
	return h.post("/api/edit/"+target, string(body), headers...)
}

// editUntilConnected repeats a request while the API reconnects.
func (h *apiHarness) editUntilConnected(target string, old string, new string, headers ...string) apiResponse {
	h.t.Helper()
	var resp apiResponse
	waitFor(h.t, testTimeout, func() bool {
		resp = h.edit(target, old, new, headers...)
		return resp.status != http.StatusServiceUnavailable
	})
	return resp
}

func TestEditEndpoint(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{
		"a.md": []byte("one two\nthree two\n"), "bin.md": {0xff, 'x'}, "dir/x.md": []byte("x"),
		"crlf.md": []byte("a\r\nb\r\n"), "aaa.md": []byte("aaa"), "re.md": []byte("a.c abc $1"),
		"long.md": []byte(strings.Repeat("y", 1000)),
	})
	resp := h.edit("a.md", "one", "1")
	resp.require(t, http.StatusOK, `"path": "a.md"`, `"size": 16`, etagOf("1 two\nthree two\n"))
	if resp.header.Get("ETag") != quoteETag(etagOf("1 two\nthree two\n")) || strings.Contains(resp.body, "repeated") {
		t.Fatalf("headers %v, body %s", resp.header, resp.body)
	}
	h.edit("a.md", "three two\n", "", "If-Match", etagOf("1 two\nthree two\n")).require(t, http.StatusOK)
	h.edit("re.md", "a.c", "$1").require(t, http.StatusOK)
	h.edit("crlf.md", "a\r\nb", "c").require(t, http.StatusOK)
	h.edit("aaa.md", "aaa", "caf\u00e9 \ufffd").require(t, http.StatusOK)
	want := map[string]string{"a.md": "1 two\n", "bin.md": "\xffx", "dir/x.md": "x", "crlf.md": "c\r\n", "aaa.md": "caf\u00e9 \ufffd", "re.md": "$1 abc $1", "long.md": strings.Repeat("y", 1000)}
	h.requireContents(want)

	h.edit("a.md", "One", "x").require(t, http.StatusConflict, `"occurrences": 0`, "GET the note")
	h.edit("a.md", "1  two", "x").require(t, http.StatusConflict, `"occurrences": 0`)
	h.edit("re.md", "$1", "x").require(t, http.StatusConflict, `"occurrences": 2`, "more of the text")
	h.edit("long.md", "yyy", "x").require(t, http.StatusConflict, `"occurrences": 100`, "at least 100")
	h.edit("crlf.md", "c\n", "x").require(t, http.StatusConflict, `\\r\\n`)
	h.edit("a.md", "1 two\n", "").require(t, http.StatusBadRequest, "?empty=true")
	h.edit("a.md", "1", "2", "If-Match", etagOf("old")).require(t, http.StatusPreconditionFailed)
	h.edit("missing.md", "1", "2", "If-Match", etagOf("old")).require(t, http.StatusPreconditionFailed)
	h.edit("missing.md", "1", "2").require(t, http.StatusNotFound)
	h.edit("A.md", "1", "2").require(t, http.StatusConflict, "/api/notes/a.md")
	h.edit("dir", "1", "2").require(t, http.StatusConflict, "folder")
	h.edit("bin.md", "x", "2").require(t, http.StatusConflict, "UTF-8")
	h.edit("a.md", "", "2").require(t, http.StatusBadRequest, "old is empty")
	h.edit("a.md", "1", "1").require(t, http.StatusBadRequest, "same")
	h.edit("a/.ob1/x.md", "1", "2").require(t, http.StatusBadRequest, ".ob1")
	h.edit("a.md", "1", "2", "Idempotency-Key", strings.Repeat("k", 300)).require(t, http.StatusBadRequest)
	h.edit("a.md?all=true", "1", "2").require(t, http.StatusBadRequest, "unknown parameter")
	for _, body := range []string{"", "x", `{"old":"1"}`, `{"new":"2"}`, `{"old":"1","new":null}`, `{"old":"1","new":"2","all":true}`, `{"old":"1","new":"2"}{}`, "{\"old\":\"1\",\"new\":\"\xff\"}", `{"old":"1","new":"\ud83d"}`} {
		h.post("/api/edit/a.md", body).require(t, http.StatusBadRequest)
	}
	h.request(http.MethodPut, "/api/edit/a.md", nil, testAPIToken).require(t, http.StatusMethodNotAllowed, "/api/edit/")
	h.request(http.MethodPost, "/api/edit/a.md", nil, "").require(t, http.StatusUnauthorized)
	h.requireContents(want)

	h.edit("a.md?empty=true", "1 two\n", "").require(t, http.StatusOK, `"size": 0`)
	want["a.md"] = ""
	h.requireContents(want)
}

func TestEditsAtTheSameTime(t *testing.T) {
	const n = 8
	body, want := "", ""
	for i := range n {
		body += fmt.Sprintf("- [ ] task %d\n", i)
		want += fmt.Sprintf("- [x] task %d\n", i)
	}
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte(body)})
	replies := make([]apiResponse, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			replies[i] = h.edit("a.md", fmt.Sprintf("[ ] task %d", i), fmt.Sprintf("[x] task %d", i))
		})
	}
	wg.Wait()
	for _, resp := range replies {
		resp.require(t, http.StatusOK)
	}
	h.requireContents(map[string]string{"a.md": want})
}

// The remote change arrives right before the check, or during the upload.
func TestEditWhileAnotherDeviceWrites(t *testing.T) {
	big := strings.Repeat("x", 5<<20)
	for _, tc := range []struct {
		name, op, new, theirs, want string
		chunk, status               int
	}{
		{"another place", "ping", "mine", "their first\nsecond\n", "their first\nmine\n", 0, http.StatusOK},
		{"the same place", "ping", "mine", "first\ntheir 2nd\n", "first\ntheir 2nd\n", 0, http.StatusConflict},
		{"another place during the upload", "chunk", big, "their first\nsecond\n", "their first\n" + big + "\n", 1, http.StatusOK},
		{"the same place during the upload", "chunk", big, "first\ntheir 2nd\n", "first\ntheir 2nd\n", 1, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newAPIHarness(t, map[string][]byte{"a.md": []byte("first\nsecond\n")})
			var once sync.Once
			h.remote.SetHook(func(ev testserver.Event) testserver.Fault {
				if ev.Op != tc.op || ev.Chunk != tc.chunk {
					return testserver.Fault{}
				}
				return testserver.Fault{Before: func() {
					once.Do(func() { requireNoError(t, h.remote.SetFileBody("a.md", []byte(tc.theirs))) })
				}}
			})
			resp := h.edit("a.md", "second", tc.new)
			resp.require(t, tc.status)
			if tc.status == http.StatusConflict && !strings.Contains(resp.body, `"occurrences": 0`) {
				t.Fatal(resp.body)
			}
			h.remote.SetHook(nil)
			h.requireContents(map[string]string{"a.md": tc.want})
		})
	}
}

func TestEditWithoutTheNewestVersion(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("old text")})
	h.manager.editWait = 100 * time.Millisecond
	h.remote.SetHook(faultOn("pull", "a.md", testserver.Fault{Reply: `{"err":"boom"}`}))
	requireNoError(t, h.remote.SetFileBody("a.md", []byte("newer text")))
	resp := h.edit("a.md", "text", "mine")
	resp.require(t, http.StatusServiceUnavailable, "newest version", "retry_after_seconds")
	h.remote.SetHook(nil)
	h.editUntilConnected("a.md", "text", "mine").require(t, http.StatusOK)
	h.requireContents(map[string]string{"a.md": "newer mine"})
}

func TestEditAgainWithAKey(t *testing.T) {
	quick := func(cfg *syncengine.Config) { cfg.TransferTimeout = 50 * time.Millisecond }
	lost := testserver.Fault{LoseReply: true}
	dropped := testserver.Fault{Drop: true}
	for _, tc := range []struct {
		name  string
		fault testserver.Fault
		then  func(h *apiHarness) error
		// Of the repeated request.
		status int
		part   string
		want   string // empty if the note is gone
	}{
		{"stored", lost, nil, http.StatusOK, `"repeated": true`, "one two!"},
		{"not stored", dropped, nil, http.StatusOK, `"ok": true`, "one two!"},
		{"stored, and changed elsewhere", lost, func(h *apiHarness) error { return h.remote.SetFileBody("a.md", []byte("1 two!")) }, http.StatusConflict, "cannot be determined", "1 two!"},
		{"stored, and undone", lost, func(h *apiHarness) error { return h.remote.SetFileBody("a.md", []byte("one two")) }, http.StatusConflict, "cannot be determined", "one two"},
		{"not stored, and changed elsewhere", dropped, func(h *apiHarness) error { return h.remote.SetFileBody("a.md", []byte("1 two")) }, http.StatusConflict, "cannot be determined", "1 two"},
		{"not stored, and the new text elsewhere", dropped, func(h *apiHarness) error { return h.remote.SetFileBody("a.md", []byte("two! one two")) }, http.StatusConflict, "cannot be determined", "two! one two"},
		{"stored, and deleted", lost, func(h *apiHarness) error { return h.remote.DeleteFile("a.md") }, http.StatusConflict, "deleted or renamed", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newAPIHarness(t, map[string][]byte{"a.md": []byte("one two")})
			h.stop()
			h.configure = quick
			requireNoError(t, h.start())
			h.sync()
			var once sync.Once
			h.remote.SetHook(func(ev testserver.Event) (fault testserver.Fault) {
				if ev.Op == "chunk" {
					once.Do(func() { fault = tc.fault })
				}
				return fault
			})
			// The old text is in the new one, so nothing but the key stops a second time.
			h.edit("a.md", "two", "two!", "Idempotency-Key", "k").require(t, http.StatusBadGateway, "same Idempotency-Key")
			if tc.then != nil {
				time.Sleep(2 * time.Millisecond) // for another modification time
				requireNoError(t, tc.then(h))
			}
			resp := h.editUntilConnected("a.md", "two", "two!", "Idempotency-Key", "k")
			resp.require(t, tc.status, tc.part)
			if tc.status == http.StatusOK {
				h.edit("a.md", "two", "two!", "Idempotency-Key", "k").require(t, http.StatusOK, `"repeated": true`)
				h.edit("a.md", "two", "2", "Idempotency-Key", "k").require(t, http.StatusConflict, "another request")
			}
			want := map[string]string{}
			if tc.want != "" {
				want["a.md"] = tc.want
			}
			h.requireContents(want)
		})
	}
}

// The API restarts before the request is repeated.
func TestEditAgainAfterARestart(t *testing.T) {
	for _, tc := range []struct {
		name         string
		fault        testserver.Fault
		theirs, want string
		status       int
	}{
		{"stored", testserver.Fault{LoseReply: true}, "", "one two!", http.StatusOK},
		{"not stored", testserver.Fault{Drop: true}, "", "one two!", http.StatusOK},
		{"stored, and changed since", testserver.Fault{LoseReply: true}, "1 two!", "1 two!", http.StatusConflict},
		{"not stored, and changed since", testserver.Fault{Drop: true}, "two! one two", "two! one two", http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newAPIHarness(t, map[string][]byte{"a.md": []byte("one two")})
			var once sync.Once
			h.remote.SetHook(func(ev testserver.Event) (fault testserver.Fault) {
				if ev.Op == "chunk" {
					once.Do(func() { fault = tc.fault })
				}
				return fault
			})
			h.edit("a.md", "two", "two!", "Idempotency-Key", "k").require(t, http.StatusBadGateway)
			h.stop()
			if tc.theirs != "" {
				requireNoError(t, h.remote.SetFileBody("a.md", []byte(tc.theirs)))
			}
			requireNoError(t, h.start())
			for range 2 {
				h.edit("a.md", "two", "two!", "Idempotency-Key", "k").require(t, tc.status)
			}
			h.edit("a.md", "two", "2", "Idempotency-Key", "k").require(t, http.StatusConflict, "another request")
			h.edit("b.md", "two", "two!", "Idempotency-Key", "k").require(t, http.StatusConflict, "another request")
			h.post("/api/append/a.md", "two!", "Idempotency-Key", "k").require(t, http.StatusConflict, "another request")
			h.requireContents(map[string]string{"a.md": tc.want})
		})
	}
}

// atTheEnd runs what another device does right before the server stores a change of a
// path: after the check, and after the last piece was sent. change gets the number of the
// attempt, starting at 1.
func (h *apiHarness) atTheEnd(path string, change func(n int)) {
	var mu sync.Mutex
	n := 0
	h.remote.SetHook(func(ev testserver.Event) testserver.Fault {
		if ev.Path != path || ev.Op != "chunk" && !(ev.Op == "push" && ev.Deleted) {
			return testserver.Fault{}
		}
		return testserver.Fault{Before: func() {
			mu.Lock()
			defer mu.Unlock()
			n++
			change(n)
		}}
	})
}

func TestEditMergesAnOverwrittenVersion(t *testing.T) {
	const merged, over = `"merged_with_concurrent_change": true`, `"overwrote"`
	for _, tc := range []struct {
		name     string
		old, new string
		theirs   []string // one for each attempt
		want     string
		parts    []string
		without  string
	}{
		{"another place", "second", "mine", []string{"their first\nsecond\n"}, "their first\nmine\n", []string{merged}, over},
		{"another place, twice", "second", "mine", []string{"their first\nsecond\n", "their 1st\nsecond\n"}, "their 1st\nmine\n", []string{merged}, over},
		{"without end", "second", "mine", []string{"1\nsecond\n", "2\nsecond\n", "3\nsecond\n"}, "2\nmine\n", []string{merged, over}, ""},
		{"the same place", "second", "mine", []string{"first\ntheir 2nd\n"}, "first\nmine\n", []string{over, "version history", `"device": "phone"`}, merged},
		{"twice in their text", "second", "mine", []string{"second\nsecond\n"}, "first\nmine\n", []string{over}, merged},
		// The second one is based on the edit, which must not be made again.
		{"the new text has the old", "second", "second!", []string{"1\nsecond\n", "1\nsecond!\nmore\n"}, "1\nsecond!\n", []string{merged, over}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newAPIHarness(t, map[string][]byte{"a.md": []byte("first\nsecond\n")})
			h.remote.SetDevice("phone")
			h.atTheEnd("a.md", func(n int) {
				if n <= len(tc.theirs) {
					requireNoError(t, h.remote.SetFileBody("a.md", []byte(tc.theirs[n-1])))
				}
			})
			for _, repeated := range []bool{false, true} {
				resp := h.edit("a.md", tc.old, tc.new, "Idempotency-Key", "k")
				resp.require(t, http.StatusOK, append(tc.parts, etagOf(tc.want))...)
				if tc.without != "" && strings.Contains(resp.body, tc.without) || strings.Contains(resp.body, `"repeated": true`) != repeated {
					t.Fatalf("reply %s", resp.body)
				}
			}
			h.remote.SetHook(nil)
			h.requireContents(map[string]string{"a.md": tc.want})
			if report := h.status().Sync.Overwrites; report.Count != len(tc.theirs) || report.Recent[0].Path != "a.md" || report.Recent[0].Merged != (tc.parts[0] == merged) {
				t.Fatalf("status %+v", report)
			}
		})
	}
}

func TestRepliesOfAWriteThatReplacedAVersion(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("a"), "b.md": []byte("b"), "c.md": []byte("c"), "d.md": []byte("d")})
	theirs := func(path string) {
		h.atTheEnd(path, func(n int) {
			if n == 1 {
				requireNoError(t, h.remote.SetFileBody(path, []byte("theirs")))
			}
		})
	}
	history := []string{`"overwrote"`, "at the same moment", "version history", `"device": "test-server"`, `"uid": 1`}
	theirs("a.md")
	h.put("a.md", "mine", map[string]string{"If-Match": etagOf("a")}).require(t, http.StatusOK, append(history, `"path": "a.md"`)...)
	theirs("b.md")
	resp := h.delete("b.md", etagOf("b"))
	resp.require(t, http.StatusOK, append(history, `"path": "b.md"`, "deleted a version that you have not read")...)
	theirs("c.md")
	h.rename("c.md", "c2.md", etagOf("c")).require(t, http.StatusOK, append(history, `"path": "c.md"`, "old name")...)
	theirs("d.md")
	resp = h.post("/api/append/d.md", "mine")
	resp.require(t, http.StatusOK, `"merged_with_concurrent_change": true`)
	h.atTheEnd("d.md", func(int) { requireNoError(t, h.remote.DeleteFile("d.md")) })
	h.post("/api/append/d.md", "more").require(t, http.StatusOK, `"overwrote"`, "exists again", `"deleted": true`)
	h.remote.SetHook(nil)
	h.requireContents(map[string]string{"a.md": "mine", "c2.md": "c", "d.md": "theirs\nmine\nmore"})
	if report := h.status().Sync.Overwrites; report.Count != 5 || len(report.Recent) != 5 || !report.Recent[3].Merged {
		t.Fatalf("status %+v", report)
	}
	// Without a concurrent change, nothing is different.
	if resp := h.delete("a.md", etagOf("mine")); resp.status != http.StatusNoContent || resp.body != "" {
		t.Fatalf("DELETE: %d %s", resp.status, resp.body)
	}
	if resp := h.put("a.md", "x", nil); resp.status != http.StatusOK || strings.Contains(resp.body, "overwrote") {
		t.Fatalf("PUT: %d %s", resp.status, resp.body)
	}
}
