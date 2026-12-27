package apiserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/wojas/ob1/internal/syncengine"
	"github.com/wojas/ob1/internal/testserver"
)

type args = map[string]any

// clientTransport adds the token, and can call the handler without a network.
type clientTransport struct {
	token   string
	handler http.Handler // nil for real HTTP
}

func (c clientTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+c.token)
	if c.handler == nil {
		return http.DefaultTransport.RoundTrip(req)
	}
	recorder := httptest.NewRecorder()
	c.handler.ServeHTTP(recorder, req)
	return recorder.Result(), nil
}

type mcpClient struct {
	t       *testing.T
	session *mcp.ClientSession
}

func (h *apiHarness) connect(transport clientTransport) (*mcp.ClientSession, error) {
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	return client.Connect(h.t.Context(), &mcp.StreamableClientTransport{
		Endpoint: h.httpServer.URL + "/mcp", HTTPClient: &http.Client{Transport: transport},
	}, nil)
}

func (h *apiHarness) mcp() *mcpClient {
	h.t.Helper()
	session, err := h.connect(clientTransport{token: testAPIToken})
	requireNoError(h.t, err)
	h.t.Cleanup(func() { _ = session.Close() })
	return &mcpClient{h.t, session}
}

// restWords are parts of HTTP requests, which would make an agent use curl.
var restWords = regexp.MustCompile(`\b(GET|PUT|POST|DELETE|If-Match|If-None-Match|E[Tt]ag|Retry-After|Idempotency-Key|ignore_case|max_count|request body)\b|/api\b|=true|"resume"`)

func (c *mcpClient) call(tool string, in args) *mcp.CallToolResult {
	c.t.Helper()
	result, err := c.session.CallTool(c.t.Context(), &mcp.CallToolParams{Name: tool, Arguments: in})
	if err != nil {
		c.t.Fatalf("%s: %v", tool, err)
	}
	if result.StructuredContent != nil {
		c.t.Errorf("%s %v: some clients show only the structured content: %v", tool, in, result.StructuredContent)
	}
	if text := resultText(result); text == "" || result.IsError && restWords.MatchString(text) {
		c.t.Errorf("%s %v: %q has %q", tool, in, text, restWords.FindString(text))
	}
	return result
}

func resultText(result *mcp.CallToolResult) string {
	var parts []string
	for _, content := range result.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			parts = append(parts, text.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func (c *mcpClient) check(refused bool, tool string, in args, want []string) string {
	c.t.Helper()
	result := c.call(tool, in)
	text := resultText(result)
	if result.IsError != refused {
		c.t.Fatalf("%s %v: refused is %v: %s", tool, in, result.IsError, text)
	}
	for _, part := range want {
		if !strings.Contains(text, part) {
			c.t.Fatalf("%s %v: no %q in: %s", tool, in, part, text)
		}
	}
	return text
}

func (c *mcpClient) ok(tool string, in args, want ...string) string {
	c.t.Helper()
	return c.check(false, tool, in, want)
}

func (c *mcpClient) refused(tool string, in args, want ...string) string {
	c.t.Helper()
	return c.check(true, tool, in, want)
}

func (c *mcpClient) tools() []*mcp.Tool {
	c.t.Helper()
	list, err := c.session.ListTools(c.t.Context(), nil)
	requireNoError(c.t, err)
	return list.Tools
}

var changingTools = []string{"append_to_note", "create_note", "delete_note", "edit_note", "get_upload_url", "rename_note", "replace_note", "set_properties"}

func TestMCPTools(t *testing.T) {
	requireRipgrep(t)
	for _, network := range []bool{true, false} {
		t.Run(fmt.Sprintf("network=%v", network), func(t *testing.T) {
			h := newAPIHarness(t, map[string][]byte{
				"projects/My plan.md": []byte("# Plan\n- [ ] call Ann\n"), "inbox/idea.md": []byte("idea\n"), "pic.png": {0xff, 0xfe, 0},
			})
			transport := clientTransport{token: testAPIToken}
			if !network {
				transport.handler = NewServer(testAPIToken, h.manager, h.logger).Handler()
			}
			session, err := h.connect(transport)
			requireNoError(t, err)
			defer session.Close()
			c := &mcpClient{t, session}

			if got := c.ok("find_notes", args{"regexp": "PLAN"}); got != "projects/My plan.md" {
				t.Fatalf("found %q", got)
			}
			c.ok("find_notes", args{"folder": "inbox"}, "inbox/idea.md")
			c.ok("find_notes", args{}, "inbox/\nprojects/\n", "pic.png  3 B", "projects/My plan.md")
			c.ok("find_notes", args{"regexp": "nowhere"}, "Nothing found")
			c.refused("find_notes", args{"regexp": "("}, "invalid regexp")
			c.refused("find_notes", args{"folder": "nowhere"}, "folder does not exist")

			if got := c.ok("search_notes", args{"query": "call (Ann|Bob)"}); got != "projects/My plan.md:2: - [ ] call Ann" {
				t.Fatalf("found %q", got)
			}
			c.ok("search_notes", args{"query": "[ ]", "fixed": true, "folder": "projects", "glob": "*plan*", "context": 1}, "plan.md-1- # Plan\n", "plan.md:2: - [ ]")
			c.ok("search_notes", args{"query": "CALL"}, "No matches")
			c.refused("search_notes", args{"query": ""}, "query is empty")
			c.refused("search_notes", args{"query": "("}, "fixed")
			c.refused("search_notes", args{"query": `a\nb`}, "within one line")
			c.refused("search_notes", args{"query": "x", "context": 6}, "between 0 and 5")
			c.refused("search_notes", args{"query": "x", "limit": 0}, "between 1 and 1000")
			c.refused("search_notes", args{"query": "x", "folder": "nowhere"}, "find_notes")

			c.ok("read_note", args{"path": "projects/My plan.md"}, "version: "+etagOf("# Plan\n- [ ] call Ann\n")+"\n", "text:\n# Plan\n- [ ] call Ann\n")
			c.refused("read_note", args{"path": "missing.md"}, "does not exist", "find_notes")
			c.refused("read_note", args{"path": "inbox"}, "path is a folder")
			c.refused("read_note", args{"path": ".ob1/vault.json"}, ".ob1")
			c.refused("read_note", args{"path": "../x"}, "invalid path")
			if text := c.ok("read_note", args{"path": "pic.png"}, "not text", "size: 3 bytes", etagOf("\xff\xfe\x00"), "Use get_download_url"); strings.Contains(text, "text:") || strings.Contains(text, h.root) {
				t.Fatalf("binary file: %s", text)
			}

			c.ok("append_to_note", args{"path": "daily/x.md", "text": "one"}, "Created daily/x.md", "version: "+etagOf("one"))
			c.ok("append_to_note", args{"path": "daily/x.md", "text": "two", "idempotency_key": "k"}, "Appended", etagOf("one\ntwo"))
			c.ok("append_to_note", args{"path": "daily/x.md", "text": "two", "idempotency_key": "k"}, "not made again")
			c.refused("append_to_note", args{"path": "daily/x.md", "text": "three", "idempotency_key": "k"}, "another call")
			c.refused("append_to_note", args{"path": "daily/y.md", "text": "x", "must_exist": true}, "does not exist")

			c.ok("edit_note", args{"path": "projects/My plan.md", "old": "[ ]", "new": "[x]", "idempotency_key": "e"}, etagOf("# Plan\n- [x] call Ann\n"))
			c.ok("edit_note", args{"path": "projects/My plan.md", "old": "[ ]", "new": "[x]", "idempotency_key": "e"}, "not made again")
			c.refused("edit_note", args{"path": "projects/My plan.md", "old": "[ ]", "new": "[x]"}, "not in the note", "occurrences: 0")
			c.refused("edit_note", args{"path": "projects/My plan.md", "old": "l", "new": "x"}, "3 times")
			c.refused("edit_note", args{"path": "projects/My plan.md", "old": "[x]"}, "new")
			c.refused("edit_note", args{"path": "projects/My plan.md", "old": "[x]", "new": "y", "all": true}, "all")

			c.ok("create_note", args{"path": "new/seeds.md", "text": "Buy beans.\n"}, "Created new/seeds.md", etagOf("Buy beans.\n"))
			c.refused("create_note", args{"path": "new/seeds.md", "text": "x"}, "the note exists")

			c.refused("replace_note", args{"path": "new/seeds.md", "text": "x", "version": etagOf("old")}, "not the version that you read", "read_note")
			c.refused("replace_note", args{"path": "new/seeds.md", "text": "x"}, "version")
			// This must not create a note.
			c.refused("replace_note", args{"path": "other.md", "text": "x", "version": ""}, "version is required")
			c.refused("replace_note", args{"path": "other.md", "text": "x", "version": etagOf("x")}, "does not exist")
			c.refused("replace_note", args{"path": "new/seeds.md", "text": "", "version": etagOf("Buy beans.\n")}, "no text")
			c.ok("replace_note", args{"path": "new/seeds.md", "text": "Buy peas.\n", "version": etagOf("Buy beans.\n")}, etagOf("Buy peas.\n"))

			c.refused("rename_note", args{"from": "inbox/idea.md", "to": "new/seeds.md", "version": etagOf("idea\n")}, "target exists")
			c.refused("rename_note", args{"from": "inbox/idea.md", "to": "idea.md", "version": ""}, "version is required")
			c.ok("rename_note", args{"from": "inbox/idea.md", "to": "new/idea.md", "version": etagOf("idea\n")},
				"Renamed inbox/idea.md to new/idea.md\nversion: "+etagOf("idea\n")+"\n", "Links in other notes were not updated")

			c.refused("delete_note", args{"path": "new/idea.md"}, "version is required")
			c.refused("delete_note", args{"path": "new/idea.md", "version": etagOf("x")}, "Nothing was deleted")
			c.refused("delete_note", args{"path": "new"}, "not empty", "entries: 2")
			c.ok("delete_note", args{"path": "new/idea.md", "version": etagOf("idea\n")}, "Deleted")
			c.ok("delete_note", args{"path": "inbox"}, "Deleted")

			if text := c.ok("notes_status", nil, "state: live", "last sync: ", "can change all files", "rejected changes in the last 24 hours: none"); strings.Contains(text, ".ob1") {
				t.Fatalf("status %s", text)
			}
			h.requireContents(map[string]string{
				"projects/My plan.md": "# Plan\n- [x] call Ann\n", "pic.png": "\xff\xfe\x00", "daily/x.md": "one\ntwo", "new/seeds.md": "Buy peas.\n",
			})
			if _, there := h.remote.Contents()["inbox/"]; there {
				t.Fatal("the folder is still there")
			}
		})
	}
}

// requireSameVersion compares the path and the version of a changed file in a reply of REST
// with those in the text of a tool.
func requireSameVersion(t *testing.T, resp apiResponse, text string) {
	t.Helper()
	var reply struct{ Etag string }
	if json.Unmarshal([]byte(resp.body), &reply) != nil || reply.Etag == "" {
		return // it has none: a list, a note, or a deletion
	}
	path, err := url.PathUnescape(resp.header.Get("X-Ob1-Path"))
	requireNoError(t, err)
	if !strings.Contains(text, " "+path+"\nversion: "+reply.Etag) || path == "" {
		t.Errorf("REST has version %s of %s, MCP %s", reply.Etag, path, text)
	}
}

// Every operation has the same outcome over REST and MCP, and the same error, unless the
// words are about HTTP.
func TestRESTAndMCPAgree(t *testing.T) {
	files := map[string][]byte{"a.md": []byte("one two two"), "crlf.md": []byte("a\r\nb"), "bin.md": {0xff}, "dir/b.md": []byte("b"), "x.md": []byte("x"), "same.md": []byte("x")}
	a, old := etagOf("one two two"), etagOf("old")
	put := func(path, body string, headers ...string) func(h *apiHarness) apiResponse {
		return func(h *apiHarness) apiResponse {
			set := map[string]string{}
			for i := 0; i < len(headers); i += 2 {
				set[headers[i]] = headers[i+1]
			}
			return h.put(path, body, set)
		}
	}
	post := func(path, body string, headers ...string) func(h *apiHarness) apiResponse {
		return func(h *apiHarness) apiResponse { return h.post(path, body, headers...) }
	}
	edit := func(path, old, new string, headers ...string) func(h *apiHarness) apiResponse {
		return func(h *apiHarness) apiResponse { return h.edit(path, old, new, headers...) }
	}
	rename := func(from, to, etag string) func(h *apiHarness) apiResponse {
		return func(h *apiHarness) apiResponse { return h.rename(from, to, etag) }
	}
	remove := func(path, etag string) func(h *apiHarness) apiResponse {
		return func(h *apiHarness) apiResponse { return h.delete(path, etag) }
	}
	get := func(path string) func(h *apiHarness) apiResponse {
		return func(h *apiHarness) apiResponse { return h.request(http.MethodGet, path, nil, testAPIToken) }
	}
	key := strings.Repeat("k", 300)
	cases := []struct {
		rest func(h *apiHarness) apiResponse
		tool string
		in   args
	}{
		{get("/api/notes/a.md"), "read_note", args{"path": "a.md"}},
		{get("/api/notes/none.md"), "read_note", args{"path": "none.md"}},
		{get("/api/notes/x/.OB1/y"), "read_note", args{"path": "x/.OB1/y"}},
		{get("/api/list?ignore_case=true&regexp=A"), "find_notes", args{"regexp": "A"}},
		{get("/api/list?ignore_case=true&regexp=%28"), "find_notes", args{"regexp": "("}},
		{get("/api/list?path=a.md"), "find_notes", args{"folder": "a.md"}},
		{get("/api/list?path=none"), "find_notes", args{"folder": "none"}},
		{get("/api/ripgrep?q=two"), "search_notes", args{"query": "two"}},
		{get("/api/ripgrep?q=two&path=none"), "search_notes", args{"query": "two", "folder": "none"}},
		{get("/api/ripgrep?q=two&context=9"), "search_notes", args{"query": "two", "context": 9}},
		{get("/api/ripgrep?q=two&limit=1001"), "search_notes", args{"query": "two", "limit": 1001}},
		{get("/api/ripgrep?q=two&glob=%21"), "search_notes", args{"query": "two", "glob": "!"}},
		{get("/api/ripgrep?q=%28"), "search_notes", args{"query": "("}},
		{get("/api/properties?missing=x"), "query_notes", args{"missing": []string{"x"}}},
		{get("/api/properties?folder=none"), "query_notes", args{"folder": "none"}},
		{get("/api/properties?folder=.ob1"), "query_notes", args{"folder": ".ob1"}},
		{get("/api/properties?glob=%5B"), "query_notes", args{"glob": "["}},
		{get("/api/properties?limit=0"), "query_notes", args{"limit": 0}},
		{get("/api/properties?where=x%3D"), "query_notes", args{"where": args{"x": ""}}},
		{get("/api/properties?has="), "query_notes", args{"has": []string{""}}},

		{put("a.md", "x", "If-None-Match", "*"), "create_note", args{"path": "a.md", "text": "x"}},
		{put("A.md", "x", "If-None-Match", "*"), "create_note", args{"path": "A.md", "text": "x"}},
		{put("a.md/c.md", "x", "If-None-Match", "*"), "create_note", args{"path": "a.md/c.md", "text": "x"}},
		{put("dir", "x", "If-None-Match", "*"), "create_note", args{"path": "dir", "text": "x"}},
		{put(".ob1/c.md", "x", "If-None-Match", "*"), "create_note", args{"path": ".ob1/c.md", "text": "x"}},
		{put("new.md", "", "If-None-Match", "*"), "create_note", args{"path": "new.md", "text": ""}},
		{put("a.md", "x", "If-Match", old), "replace_note", args{"path": "a.md", "text": "x", "version": old}},
		{put("a.md", "x"), "replace_note", args{"path": "a.md", "text": "x", "version": ""}},
		{put("a.md", "", "If-Match", a), "replace_note", args{"path": "a.md", "text": "", "version": a}},
		{put("none.md", "x", "If-Match", a), "replace_note", args{"path": "none.md", "text": "x", "version": a}},

		{post("/api/append/a.md", ""), "append_to_note", args{"path": "a.md", "text": ""}},
		{post("/api/append/bin.md", "x"), "append_to_note", args{"path": "bin.md", "text": "x"}},
		{post("/api/append/dir", "x"), "append_to_note", args{"path": "dir", "text": "x"}},
		{post("/api/append/a.md", "x", "Idempotency-Key", key), "append_to_note", args{"path": "a.md", "text": "x", "idempotency_key": key}},
		{post("/api/append/none.md?must_exist=true", "x"), "append_to_note", args{"path": "none.md", "text": "x", "must_exist": true}},

		{edit("a.md", "two", "x"), "edit_note", args{"path": "a.md", "old": "two", "new": "x"}},
		{edit("a.md", "none", "x"), "edit_note", args{"path": "a.md", "old": "none", "new": "x"}},
		{edit("crlf.md", "a\nb", "x"), "edit_note", args{"path": "crlf.md", "old": "a\nb", "new": "x"}},
		{edit("a.md", "", "x"), "edit_note", args{"path": "a.md", "old": "", "new": "x"}},
		{edit("a.md", "one", "one"), "edit_note", args{"path": "a.md", "old": "one", "new": "one"}},
		{edit("a.md", "one two two", ""), "edit_note", args{"path": "a.md", "old": "one two two", "new": ""}},
		{edit("bin.md", "a", "b"), "edit_note", args{"path": "bin.md", "old": "a", "new": "b"}},
		{edit("dir", "a", "b"), "edit_note", args{"path": "dir", "old": "a", "new": "b"}},
		{edit("a.md", "a", "b", "Idempotency-Key", key), "edit_note", args{"path": "a.md", "old": "a", "new": "b", "idempotency_key": key}},

		{post("/api/properties", `{"path":"a.md"}`), "set_properties", args{"path": "a.md"}},
		{post("/api/properties", `{"path":"none.md","remove":["x"]}`), "set_properties", args{"path": "none.md", "remove": []string{"x"}}},
		{post("/api/properties", `{"path":"A.md","set":{"x":1}}`), "set_properties", args{"path": "A.md", "set": args{"x": 1}}},
		{post("/api/properties", `{"path":"dir","set":{"x":1}}`), "set_properties", args{"path": "dir", "set": args{"x": 1}}},
		{post("/api/properties", `{"path":"a.md","set":{"x":null}}`), "set_properties", args{"path": "a.md", "set": args{"x": nil}}},
		{post("/api/properties", `{"path":"bin.md","set":{"x":1}}`), "set_properties", args{"path": "bin.md", "set": args{"x": 1}}},
		{post("/api/properties", `{"path":"a.md","remove":["x"]}`), "set_properties", args{"path": "a.md", "remove": []string{"x"}}},

		{rename("a.md", "c.md", ""), "rename_note", args{"from": "a.md", "to": "c.md", "version": ""}},
		{rename("a.md", "c.md", old), "rename_note", args{"from": "a.md", "to": "c.md", "version": old}},
		{rename("a.md", "dir", a), "rename_note", args{"from": "a.md", "to": "dir", "version": a}},
		{rename("a.md", "dir/", a), "rename_note", args{"from": "a.md", "to": "dir/", "version": a}},
		{rename("a.md", "", a), "rename_note", args{"from": "a.md", "to": "", "version": a}},
		{rename("a.md", "a.md", a), "rename_note", args{"from": "a.md", "to": "a.md", "version": a}},
		{rename("a.md", "x.md", a), "rename_note", args{"from": "a.md", "to": "x.md", "version": a}},
		{rename("x.md", "same.md", etagOf("x")), "rename_note", args{"from": "x.md", "to": "same.md", "version": etagOf("x")}},
		{rename("none.md", "x.md", etagOf("x")), "rename_note", args{"from": "none.md", "to": "x.md", "version": etagOf("x")}},
		{rename("none.md", "x.md", a), "rename_note", args{"from": "none.md", "to": "x.md", "version": a}},
		{rename("dir", "dir2", ""), "rename_note", args{"from": "dir", "to": "dir2", "version": ""}},

		{remove("a.md", ""), "delete_note", args{"path": "a.md"}},
		{remove("a.md", old), "delete_note", args{"path": "a.md", "version": old}},
		{remove("dir", ""), "delete_note", args{"path": "dir"}},
		{remove("dir", old), "delete_note", args{"path": "dir", "version": old}},
		{remove("none.md", a), "delete_note", args{"path": "none.md", "version": a}},

		// These change something.
		{put("a.md", "one two", "If-Match", a), "replace_note", args{"path": "a.md", "text": "one two", "version": a}},
		{edit("a.md", "two", "2"), "edit_note", args{"path": "a.md", "old": "two", "new": "2"}},
		{post("/api/append/a.md", "3\n"), "append_to_note", args{"path": "a.md", "text": "3\n"}},
		{put("sub/new.md", "n", "If-None-Match", "*"), "create_note", args{"path": "sub/new.md", "text": "n"}},
		{rename("sub/new.md", "sub/newer.md", etagOf("n")), "rename_note", args{"from": "sub/new.md", "to": "sub/newer.md", "version": etagOf("n")}},
		{post("/api/properties", `{"path":"crlf.md","set":{"y":"#a","x":[1.50,true,"5"]}}`), "set_properties", args{"path": "crlf.md", "set": args{"y": "#a", "x": []any{1.5, true, "5"}}}},
		{post("/api/properties", `{"path":"crlf.md","set":{"x":4},"remove":["Y"]}`), "set_properties", args{"path": "crlf.md", "set": args{"X": 4}, "remove": []string{"y"}}},
		{remove("dir/b.md", etagOf("b")), "delete_note", args{"path": "dir/b.md", "version": etagOf("b")}},
		{remove("dir", ""), "delete_note", args{"path": "dir"}},
	}
	requireRipgrep(t)
	rest, tools := newAPIHarness(t, files), newAPIHarness(t, files)
	c := tools.mcp()
	covered := map[string]bool{}
	for _, tc := range cases {
		resp, result := tc.rest(rest), c.call(tc.tool, tc.in)
		text := resultText(result)
		covered[tc.tool] = true
		if refused := resp.status >= 400; refused != result.IsError {
			t.Errorf("%s %v: REST %d %s, MCP %s", tc.tool, tc.in, resp.status, resp.body, text)
		} else if refused {
			var body struct{ Error, Hint string }
			requireNoError(t, json.Unmarshal([]byte(resp.body), &body))
			if !restWords.MatchString(body.Error) && !strings.HasPrefix(text, "Error: "+body.Error+"\n") && !strings.HasPrefix(tc.tool, "search") {
				t.Errorf("%s %v: REST %q, MCP %s", tc.tool, tc.in, body.Error, text)
			}
		} else {
			requireSameVersion(t, resp, text)
		}
		if want, got := fmt.Sprint(rest.remote.Contents()), fmt.Sprint(tools.remote.Contents()); want != got {
			t.Fatalf("%s %v: REST made %s, MCP %s", tc.tool, tc.in, want, got)
		}
	}
	for _, tool := range c.tools() {
		// TestTransfersAgreeWithREST compares the two for transfers.
		if !covered[tool.Name] && !slices.Contains([]string{"notes_status", "get_download_url", "get_upload_url"}, tool.Name) {
			t.Errorf("%s is not compared", tool.Name)
		}
	}
}

// What another device does at the same moment, and requests that are repeated, also have the
// same outcome over both.
func TestRESTAndMCPAgreeAboutOtherDevices(t *testing.T) {
	files := map[string][]byte{"a.md": []byte("one\ntwo\n")}
	etag := etagOf("one\ntwo\n")
	theirs := func(body string) func(h *apiHarness) {
		return func(h *apiHarness) {
			h.remote.SetDevice("phone")
			h.atTheEnd("a.md", func(n int) {
				if n == 1 {
					requireNoError(t, h.remote.SetFileBody("a.md", []byte(body)))
				}
			})
		}
	}
	theirDelete := func(h *apiHarness) {
		h.atTheEnd("a.md", func(int) { requireNoError(t, h.remote.DeleteFile("a.md")) })
	}
	// unresolved makes the first of two equal requests one with an unknown outcome, and
	// lets another device change the note before the second.
	unresolved := func(h *apiHarness) {
		var once sync.Once
		h.remote.SetHook(func(ev testserver.Event) (fault testserver.Fault) {
			if ev.Op == "chunk" {
				once.Do(func() { fault = testserver.Fault{LoseReply: true} })
			}
			return fault
		})
	}
	noKeys := func(h *apiHarness) {
		name := filepath.Join(h.root, ".ob1", "api-cache", "keys.json")
		requireNoError(t, os.RemoveAll(name))
		requireNoError(t, os.MkdirAll(filepath.Join(name, "x"), 0o700))
	}
	// refused lets the server take the folders of a new note, but not the note.
	refused := func(fault testserver.Fault) func(h *apiHarness) {
		return func(h *apiHarness) { h.remote.SetHook(faultOn("push", "new/deep/b.md", fault)) }
	}
	boom, drop := refused(testserver.Fault{Reply: `{"err":"boom"}`}), refused(testserver.Fault{Drop: true})
	create := func(h *apiHarness) apiResponse {
		return h.put("new/deep/b.md", "x", map[string]string{"If-None-Match": "*"})
	}
	ifMatch := map[string]string{"If-Match": etag}
	const folders = `created_folders: ["new","new/deep"]`
	const overwrote, merged = "overwrote", "merged_with_concurrent_change"
	const history = "It is still in the version history|Their version is still in the version history"
	for _, tc := range []struct {
		name    string
		prepare func(h *apiHarness)
		rest    func(h *apiHarness) apiResponse
		tool    string
		in      args
		fields  []string // of a reply, else the text of the error is compared
		words   []string // in the text of the tool
		again   bool
	}{
		{"replace", theirs("theirs"), func(h *apiHarness) apiResponse { return h.put("a.md", "x", ifMatch) },
			"replace_note", args{"path": "a.md", "text": "x", "version": etag}, []string{overwrote}, []string{"replaced it", history, `"phone"`, "Tell the user"}, false},
		{"create", func(h *apiHarness) {
			h.atTheEnd("b.md", func(int) { requireNoError(t, h.remote.SetFileBody("b.md", []byte("theirs"))) })
		}, func(h *apiHarness) apiResponse { return h.put("b.md", "x", map[string]string{"If-None-Match": "*"}) },
			"create_note", args{"path": "b.md", "text": "x"}, []string{overwrote}, []string{"replaced it", history}, false},
		{"delete", theirs("theirs"), func(h *apiHarness) apiResponse { return h.delete("a.md", etag) },
			"delete_note", args{"path": "a.md", "version": etag}, []string{overwrote}, []string{"Deleted a.md", "have not read", history}, false},
		{"rename", theirs("theirs"), func(h *apiHarness) apiResponse { return h.rename("a.md", "b.md", etag) },
			"rename_note", args{"from": "a.md", "to": "b.md", "version": etag}, []string{overwrote}, []string{"under its old name, a.md", history}, false},
		{"append", theirs("theirs"), func(h *apiHarness) apiResponse { return h.post("/api/append/a.md", "x") },
			"append_to_note", args{"path": "a.md", "text": "x"}, []string{merged}, []string{"on top of that version"}, false},
		{"append to a deleted note", theirDelete, func(h *apiHarness) apiResponse { return h.post("/api/append/a.md", "x") },
			"append_to_note", args{"path": "a.md", "text": "x"}, []string{overwrote}, []string{"exists again", "Tell the user"}, false},
		{"edit", theirs("1\ntwo\n"), func(h *apiHarness) apiResponse { return h.edit("a.md", "two", "2") },
			"edit_note", args{"path": "a.md", "old": "two", "new": "2"}, []string{merged}, []string{"on top of that version"}, false},
		{"edit of the same place", theirs("one\n2.0\n"), func(h *apiHarness) apiResponse { return h.edit("a.md", "two", "2") },
			"edit_note", args{"path": "a.md", "old": "two", "new": "2"}, []string{overwrote}, []string{"replaced it", history}, false},
		{"append with an unknown outcome", unresolved, func(h *apiHarness) apiResponse { return h.post("/api/append/a.md", "x", "Idempotency-Key", "k") },
			"append_to_note", args{"path": "a.md", "text": "x", "idempotency_key": "k"}, nil,
			[]string{"it cannot be determined whether the earlier append was stored", "Nothing was changed now", "read_note", "new idempotency_key"}, true},
		{"edit with an unknown outcome", unresolved, func(h *apiHarness) apiResponse { return h.edit("a.md", "two", "2", "Idempotency-Key", "k") },
			"edit_note", args{"path": "a.md", "old": "two", "new": "2", "idempotency_key": "k"}, nil,
			[]string{"it cannot be determined whether the earlier edit was stored", "Nothing was changed now", "read_note", "new idempotency_key"}, true},
		{"append without a record", noKeys, func(h *apiHarness) apiResponse { return h.post("/api/append/a.md", "x", "Idempotency-Key", "k") },
			"append_to_note", args{"path": "a.md", "text": "x", "idempotency_key": "k"}, nil, []string{"cannot be recorded", "Nothing was changed", "Without idempotency_key", "retry_after_seconds: 60"}, false},
		{"edit without a record", noKeys, func(h *apiHarness) apiResponse { return h.edit("a.md", "two", "2", "Idempotency-Key", "k") },
			"edit_note", args{"path": "a.md", "old": "two", "new": "2", "idempotency_key": "k"}, nil, []string{"cannot be recorded", "Nothing was changed", "Tell the user"}, false},
		{"refused create", boom, create, "create_note", args{"path": "new/deep/b.md", "text": "x"}, nil, []string{"boom", folders, createdFoldersHint}, false},
		{"create with an unknown outcome", drop, create, "create_note", args{"path": "new/deep/b.md", "text": "x"}, nil, []string{"OUTCOME UNKNOWN", "make the same call again", folders, createdFoldersHint}, false},
		{"refused append", boom, func(h *apiHarness) apiResponse { return h.post("/api/append/new/deep/b.md", "x") },
			"append_to_note", args{"path": "new/deep/b.md", "text": "x"}, nil, []string{"boom", folders, createdFoldersHint}, false},
		{"append with an unknown outcome and folders", drop, func(h *apiHarness) apiResponse { return h.post("/api/append/new/deep/b.md", "x") },
			"append_to_note", args{"path": "new/deep/b.md", "text": "x"}, nil, []string{"OUTCOME UNKNOWN", "look for your text", folders, createdFoldersHint}, false},
		{"refused rename", boom, func(h *apiHarness) apiResponse { return h.rename("a.md", "new/deep/b.md", etag) },
			"rename_note", args{"from": "a.md", "to": "new/deep/b.md", "version": etag}, nil, []string{"boom", folders, createdFoldersHint}, false},
		{"rename without a source", func(h *apiHarness) {
			requireNoError(t, h.remote.SetFileBody("b.md", files["a.md"]))
			requireNoError(t, h.remote.DeleteFile("a.md"))
		}, func(h *apiHarness) apiResponse { return h.rename("a.md", "b.md", etag) },
			"rename_note", args{"from": "a.md", "to": "b.md", "version": etag}, nil, []string{"source does not exist", "same contents", "Nothing was changed", "read_note"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rest, tools := newAPIHarness(t, files), newAPIHarness(t, files)
			c := tools.mcp()
			tc.prepare(rest)
			tc.prepare(tools)
			resp, result := tc.rest(rest), c.call(tc.tool, tc.in)
			if tc.again {
				if resp.status != http.StatusBadGateway || !strings.HasPrefix(resultText(result), "OUTCOME UNKNOWN: ") {
					t.Fatalf("REST %d %s, MCP %s", resp.status, resp.body, resultText(result))
				}
				for _, h := range []*apiHarness{rest, tools} {
					requireNoError(t, h.remote.SetFileBody("a.md", []byte("theirs")))
					h.sync()
				}
				resp, result = tc.rest(rest), c.call(tc.tool, tc.in)
			}
			text := resultText(result)
			if refused := resp.status >= 400; refused != result.IsError || refused != (tc.fields == nil) {
				t.Fatalf("REST %d %s, MCP %s", resp.status, resp.body, text)
			}
			if inREST, inMCP := strings.Contains(resp.body, `"created_folders"`), strings.Contains(text, "created_folders: "); inREST != inMCP {
				t.Errorf("created_folders: REST %s, MCP %s", resp.body, text)
			}
			if tc.again && resp.status != http.StatusConflict {
				t.Fatalf("REST %d %s", resp.status, resp.body)
			}
			if !result.IsError {
				requireSameVersion(t, resp, text)
				for _, name := range []string{overwrote, merged} {
					want := slices.Contains(tc.fields, name)
					if strings.Contains(resp.body, `"`+name+`"`) != want {
						t.Errorf("%s is not %v in %s", name, want, resp.body)
					}
					if strings.Contains(text, "\n"+name+": ") != want {
						t.Errorf("%s is not %v in %s", name, want, text)
					}
				}
			}
			for _, words := range tc.words {
				if !slices.ContainsFunc(strings.Split(words, "|"), func(word string) bool { return strings.Contains(text, word) }) {
					t.Errorf("no %q in: %s", words, text)
				}
			}
			if restWords.MatchString(text) || strings.Contains(text, tools.root) || strings.Contains(text, "keys.json") {
				t.Errorf("not for an agent: %s", text)
			}
			rest.remote.SetHook(nil)
			tools.remote.SetHook(nil)
			if want, got := fmt.Sprint(rest.remote.Contents()), fmt.Sprint(tools.remote.Contents()); want != got {
				t.Fatalf("REST made %s, MCP %s", want, got)
			}
		})
	}
}

func TestMCPAccess(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("alpha")})
	for _, token := range []string{"", "wrong"} {
		if _, err := h.connect(clientTransport{token: token}); err == nil {
			t.Errorf("token %q works", token)
		}
	}
	request := func(method, token, origin string) apiResponse {
		headers := map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
		if token != "" {
			headers["Authorization"] = "Bearer " + token
		}
		if origin != "" {
			headers["Origin"] = origin
		}
		return h.requestWithHeaders(method, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read_note","arguments":{"path":"a.md"}}}`), headers)
	}
	request("POST", "", "").require(t, http.StatusUnauthorized, "bearer token")
	request("POST", "wrong", "").require(t, http.StatusUnauthorized)
	request("GET", "", "").require(t, http.StatusUnauthorized)
	for _, origin := range []string{"", "http://localhost:3000", "http://127.0.0.1", "http://[::1]:80"} {
		request("POST", testAPIToken, origin).require(t, http.StatusOK, "alpha")
	}
	for _, origin := range []string{"https://example.com", "null", "http://localhost.example.com", "http://127.0.0.1.example.com", "http://192.0.2.1", "://"} {
		resp := request("POST", testAPIToken, origin)
		resp.require(t, http.StatusForbidden)
		if strings.Contains(resp.body, "alpha") {
			t.Fatalf("%s: %s", origin, resp.body)
		}
	}
	if resp := request("GET", testAPIToken, ""); resp.status != http.StatusMethodNotAllowed {
		t.Fatalf("GET: %d %s", resp.status, resp.body)
	}
	h.request(http.MethodPost, "/mcp/x", nil, testAPIToken).require(t, http.StatusNotFound)
}

// What the MCP client of Hermes Agent sends when it connects. Before the handshake it probes
// the URL, and gives up if that does not look like an MCP server.
func TestMCPConnectionOfHermes(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("alpha")})
	const initialize = `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"hermes","version":"1"}}}`
	isMCP := func(resp apiResponse) bool {
		kind, _, _ := strings.Cut(resp.header.Get("Content-Type"), ";")
		return kind == "application/json" || kind == "text/event-stream"
	}
	for _, token := range []string{testAPIToken, "wrong"} {
		send := func(method string, body string, headers ...string) apiResponse {
			set := map[string]string{"Authorization": "Bearer " + token}
			for i := 0; i < len(headers); i += 2 {
				set[headers[i]] = headers[i+1]
			}
			return h.requestWithHeaders(method, "/mcp", strings.NewReader(body), set)
		}
		post := func(body string) apiResponse {
			return send(http.MethodPost, body, "Content-Type", "application/json", "Accept", "application/json, text/event-stream", "MCP-Protocol-Version", "2025-06-18")
		}
		probe := func() bool {
			resp := send(http.MethodHead, "")
			if resp.status == http.StatusMethodNotAllowed || resp.status == http.StatusNotImplemented {
				resp = send(http.MethodGet, "")
			}
			if resp.status/100 != 2 || isMCP(resp) {
				return true // a server that refuses this can still be one
			}
			resp = send(http.MethodPost, initialize, "Content-Type", "application/json", "Accept", "application/json, text/event-stream")
			return resp.status/100 == 2 && isMCP(resp)
		}
		if !probe() {
			t.Fatalf("token %q: the probe fails", token)
		}
		// The handshake. The first request has no version in a header yet.
		first := send(http.MethodPost, initialize, "Content-Type", "application/json", "Accept", "application/json, text/event-stream")
		if token != testAPIToken {
			first.require(t, http.StatusUnauthorized, "invalid bearer token")
			post(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`).require(t, http.StatusUnauthorized)
			continue
		}
		first.require(t, http.StatusOK, `"protocolVersion":"2025-06-18"`, `"instructions"`)
		if !isMCP(first) || first.header.Get("Mcp-Session-Id") != "" {
			t.Fatalf("initialize: %v", first.header)
		}
		if resp := post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`); resp.status != http.StatusAccepted {
			t.Fatalf("initialized: %d %s", resp.status, resp.body)
		}
		post(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`).require(t, http.StatusOK, `"read_note"`)
		post(`{"jsonrpc":"2.0","id":2,"method":"ping"}`).require(t, http.StatusOK, `"result":{}`)
		post(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"read_note","arguments":{"path":"a.md"}}}`).require(t, http.StatusOK, "alpha")
	}
}

// Clients can ask before every call of a tool that is not marked as read-only.
func TestReadOnlyHints(t *testing.T) {
	h := newAPIHarness(t, nil)
	var marked []string
	for _, tool := range h.mcp().tools() {
		if tool.Annotations != nil && tool.Annotations.ReadOnlyHint {
			marked = append(marked, tool.Name)
		}
	}
	slices.Sort(marked)
	if want := []string{"find_notes", "get_download_url", "notes_status", "query_notes", "read_note", "search_notes"}; !slices.Equal(marked, want) {
		t.Fatalf("read-only are %v", marked)
	}
}

// argumentsFor fills in what a tool requires, for a change of a.md.
func argumentsFor(t *testing.T, tool *mcp.Tool) args {
	t.Helper()
	schema, err := json.Marshal(tool.InputSchema)
	requireNoError(t, err)
	var parsed struct{ Properties map[string]any }
	requireNoError(t, json.Unmarshal(schema, &parsed))
	in := args{}
	for name := range parsed.Properties {
		switch name {
		case "path", "from":
			in[name] = "a.md"
		case "to", "text", "new":
			in[name] = "b.md"
		case "old":
			in[name] = "alpha"
		case "version":
			in[name] = etagOf("alpha")
		case "set":
			in[name] = args{"a": "b"}
		case "idempotency_key", "must_exist", "local_file", "remove":
		default:
			t.Fatalf("%s has the new argument %s; adapt the test", tool.Name, name)
		}
	}
	return in
}

// This has to hold for every tool that is ever added.
func TestEveryChangingToolIsLimited(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("alpha"), "in/b.md": []byte("beta")})
	names := func(tools []*mcp.Tool) (all []string, changing []*mcp.Tool) {
		for _, tool := range tools {
			all = append(all, tool.Name)
			if !tool.Annotations.ReadOnlyHint {
				changing = append(changing, tool)
			}
		}
		slices.Sort(all)
		return all, changing
	}
	all, changing := names(h.mcp().tools())
	if _, rest := slices.BinarySearch(all, "notes_status"); len(all) != 14 || len(changing) != len(changingTools) || !rest {
		t.Fatalf("tools %v", all)
	}
	noPush := func(ev testserver.Event) testserver.Fault {
		if ev.Op == "push" {
			t.Errorf("a change of %s was sent", ev.Path)
		}
		return testserver.Fault{}
	}

	h.limitWrites(true)
	h.remote.SetHook(noPush)
	c := h.mcp()
	if left, changes := names(c.tools()); len(left) != 6 || len(changes) != 0 {
		t.Fatalf("read-only: %v", left)
	}
	for _, tool := range changing {
		if _, err := c.session.CallTool(t.Context(), &mcp.CallToolParams{Name: tool.Name, Arguments: argumentsFor(t, tool)}); err == nil || !strings.Contains(err.Error(), "unknown tool") {
			t.Errorf("%s: %v", tool.Name, err)
		}
	}
	c.ok("read_note", args{"path": "a.md"}, "alpha")
	c.ok("notes_status", nil, "read-only by configuration")
	if text := c.session.InitializeResult().Instructions; !strings.Contains(text, "read-only by configuration") {
		t.Errorf("instructions %s", text)
	}

	h.limitWrites(false, "in", "projects/agent")
	c = h.mcp()
	_, changing = names(c.tools())
	if len(changing) != len(changingTools) {
		t.Fatalf("%d changing tools", len(changing))
	}
	for _, tool := range changing {
		if !strings.Contains(tool.Description, `"in/", "projects/agent/"`) {
			t.Errorf("%s: %s", tool.Name, tool.Description)
		}
		in := argumentsFor(t, tool)
		c.refused(tool.Name, in, `may not change "a.md"`, `"in/", "projects/agent/"`, "tell the operator")
		if tool.Name == "delete_note" {
			c.refused(tool.Name, args{"path": "in"}, "may not change")
		}
		for name := range in { // whatever else is wrong, this comes first
			if name != "path" && name != "from" && name != "to" && name != "set" {
				in[name] = ""
				c.refused(tool.Name, in, `may not change "a.md"`)
			}
		}
	}
	c.refused("rename_note", args{"from": "in/b.md", "to": "b.md", "version": etagOf("beta")}, `may not change "b.md"`)
	h.remote.SetHook(nil)
	h.requireContents(map[string]string{"a.md": "alpha", "in/b.md": "beta"})
	c.ok("append_to_note", args{"path": "in/b.md", "text": "more"})
	h.requireContents(map[string]string{"a.md": "alpha", "in/b.md": "beta\nmore"})
}

func TestReadNoteInParts(t *testing.T) {
	var long, wide strings.Builder
	for i := range 5000 {
		fmt.Fprintf(&long, "line %d\n", i+1)
	}
	wide.WriteString("first\n")
	wide.WriteString(strings.Repeat("\u00e9", maxReadBytes))
	wide.WriteString("\nlast")
	h := newAPIHarness(t, map[string][]byte{"long.md": []byte(long.String()), "wide.md": []byte(wide.String()), "empty.md": {}, "crlf.md": []byte("a\r\nb\r\n")})
	c := h.mcp()
	var got strings.Builder
	for offset := 1; offset <= 5000; offset += maxReadLines {
		in := args{"path": "long.md", "offset": offset}
		if offset == 1 {
			delete(in, "offset")
		}
		last := min(offset+maxReadLines-1, 5000)
		text := c.ok("read_note", in, fmt.Sprintf("PART of the note: lines %d to %d of 5000", offset, last), "version: "+etagOf(long.String()))
		if strings.Contains(text, "Go on with offset") != (last < 5000) {
			t.Fatalf("%.300s", text)
		}
		_, part, _ := strings.Cut(text, "\ntext:\n")
		got.WriteString(part)
	}
	if got.String() != long.String() {
		t.Fatal("the parts are not the note")
	}
	if text := c.ok("read_note", args{"path": "long.md", "offset": 10, "limit": 2}); !strings.HasSuffix(text, "text:\nline 10\nline 11\n") {
		t.Fatalf("%s", text)
	}
	c.refused("read_note", args{"path": "long.md", "offset": 5001}, "5000 lines")
	c.refused("read_note", args{"path": "long.md", "offset": 0}, "counted from 1")
	c.refused("read_note", args{"path": "long.md", "limit": 0}, "at least 1")

	c.ok("read_note", args{"path": "wide.md"}, "lines 1 to 1 of 3", "offset 2")
	text := c.ok("read_note", args{"path": "wide.md", "offset": 2}, "Line 2 is too long and was cut", "offset 3")
	if _, part, _ := strings.Cut(text, "\ntext:\n"); part != strings.Repeat("\u00e9", maxReadBytes/2) {
		t.Fatalf("%d bytes", len(part))
	}
	if text := c.ok("read_note", args{"path": "wide.md", "offset": 3}); !strings.HasSuffix(text, "\ntext:\nlast") {
		t.Fatalf("%s", text)
	}
	c.ok("read_note", args{"path": "empty.md"}, "The note is empty.", etagOf(""))
	c.ok("read_note", args{"path": "crlf.md"}, `end with \r\n`, "a\r\nb\r\n")
}

func TestNoToolLeavesANoteWithoutText(t *testing.T) {
	files := map[string][]byte{"a.md": []byte("alpha\n"), "blank.md": []byte(" \n"), "empty.md": {}, "more.md": []byte("alpha\nmore")}
	h := newAPIHarness(t, files)
	c := h.mcp()
	a := etagOf("alpha\n")
	for _, text := range []string{"", "\n", " \t\r\n\u00a0"} {
		c.refused("create_note", args{"path": "new.md", "text": text}, "Error: the note would have no text\nNothing was changed.", "An empty note is a mistake", "delete_note")
		c.refused("replace_note", args{"path": "a.md", "text": text, "version": a}, "the note would have no text")
		c.refused("replace_note", args{"path": "empty.md", "text": text, "version": etagOf("")}, "the note would have no text")
		c.refused("edit_note", args{"path": "a.md", "old": "alpha\n", "new": text}, "the note would have no text")
		if text == "" {
			c.refused("append_to_note", args{"path": "a.md", "text": text}, "nothing to append", "text is empty")
			c.refused("append_to_note", args{"path": "new.md", "text": text}, "nothing to append", "text is empty")
			continue
		}
		c.refused("append_to_note", args{"path": "new.md", "text": text}, "the note would have no text")
		c.refused("append_to_note", args{"path": "blank.md", "text": text}, "the note would have no text")
	}
	c.refused("append_to_note", args{"path": "new.md", "text": "\n", "must_exist": true}, "does not exist")
	h.requireContents(map[string]string{"a.md": "alpha\n", "blank.md": " \n", "empty.md": "", "more.md": "alpha\nmore"})

	// A change that would be made again in the version of another device.
	for _, tc := range []struct {
		path, theirs, tool string
		in                 args
	}{
		{"more.md", "alpha\n", "edit_note", args{"path": "more.md", "old": "alpha", "new": ""}},
		{"a.md", " ", "append_to_note", args{"path": "a.md", "text": "\n"}},
	} {
		h.atTheEnd(tc.path, func(n int) {
			if n == 1 {
				requireNoError(t, h.remote.SetFileBody(tc.path, []byte(tc.theirs)))
			}
		})
		if text := c.ok(tc.tool, tc.in, "overwrote: "); strings.Contains(text, "merged") {
			t.Fatal(text)
		}
	}
	h.remote.SetHook(nil)
	c.ok("append_to_note", args{"path": "empty.md", "text": "x"})
	h.requireContents(map[string]string{"a.md": "alpha\n\n", "blank.md": " \n", "empty.md": "x", "more.md": "\nmore"})
}

// What REST has recorded for a key does not count for the tools, which demand more.
func TestAKeyOfRESTDoesNotLeaveANoteWithoutText(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("alpha"), "blank.md": []byte(" ")})
	c := h.mcp()
	h.edit("a.md", "alpha", " ", "Idempotency-Key", "e").require(t, http.StatusOK)
	h.post("/api/append/blank.md", "\n", "Idempotency-Key", "a").require(t, http.StatusOK)
	c.refused("edit_note", args{"path": "a.md", "old": "alpha", "new": " ", "idempotency_key": "e"}, "another call", "Nothing was changed")
	c.refused("append_to_note", args{"path": "blank.md", "text": "\n", "idempotency_key": "a"}, "another call", "Nothing was changed")
	h.edit("a.md", "alpha", " ", "Idempotency-Key", "e").require(t, http.StatusOK, `"repeated": true`)
	h.post("/api/append/blank.md", "\n", "Idempotency-Key", "a").require(t, http.StatusOK, `"repeated": true`)
	h.requireContents(map[string]string{"a.md": " ", "blank.md": " \n\n"})
}

func TestReadNoteThatIsNotText(t *testing.T) {
	png := "\x89PNG\r\n\x1a\n\x00\x00"
	files := map[string][]byte{
		"a.png": []byte(png), "a.jpg": []byte("\xff\xd8\xff\xe0"), "a.gif": []byte("GIF89a\x01\x00\x01\x00"), "a.webp": []byte("RIFF\x01\x00\x00\x00WEBPVP8 "),
		"most.png": []byte(png + strings.Repeat("x", maxImageBytes-len(png))), "big.png": []byte(png + strings.Repeat("x", maxImageBytes-len(png)+1)),
		"a.pdf": []byte("%PDF-1.4\n\xff"), "a.bin": {0xff, 1}, "gif.md": []byte("GIF89a is a format"), "nul.md": []byte("a\x00b"),
	}
	h := newAPIHarness(t, files)
	c := h.mcp()
	for path, kind := range map[string]string{"a.png": "image/png", "a.jpg": "image/jpeg", "a.gif": "image/gif", "a.webp": "image/webp", "most.png": "image/png"} {
		result := c.call("read_note", args{"path": path})
		if result.IsError || len(result.Content) != 2 {
			t.Fatalf("%s: %d parts: %.300s", path, len(result.Content), resultText(result))
		}
		image, ok := result.Content[1].(*mcp.ImageContent)
		if !ok || image.MIMEType != kind || !bytes.Equal(image.Data, files[path]) {
			t.Errorf("%s is not the image", path)
		}
		c.ok("read_note", args{"path": path}, "version: "+etagOf(string(files[path])), "type: "+kind, fmt.Sprintf("size: %d bytes", len(files[path])))
	}
	for path, want := range map[string]string{"big.png": "type: image/png", "a.pdf": "type: application/pdf", "a.bin": "type: application/octet-stream"} {
		c.ok("read_note", args{"path": path}, want, "size: ", "Use get_download_url", "version: ")
		if result := c.call("read_note", args{"path": path}); len(result.Content) != 1 {
			t.Errorf("%s has %d parts", path, len(result.Content))
		}
	}
	c.ok("read_note", args{"path": "gif.md"}, "text:\nGIF89a is a format")
	c.ok("read_note", args{"path": "nul.md"}, "text:\na\x00b")
}

// The machine can have little memory, and files can be large.
func TestReadNoteDoesNotLoadWhatItDoesNotReturn(t *testing.T) {
	line := strings.Repeat("x", 99) + "\n"
	note := strings.Repeat(line, maxNoteBytes/len(line))
	big := strings.Repeat("x", 20<<20)
	files := map[string][]byte{"big.png": []byte(big), "Big.PDF": []byte(big), "big.md": []byte(big), "big": []byte(big), "most.md": []byte(note)}
	h := newAPIHarness(t, files)
	c := h.mcp()
	version := "version: " + etagOf(big)
	for path, want := range map[string]string{
		"big.png": "type: image/png\nsize: 20971520 bytes\nThis image is larger than 2 MiB",
		"Big.PDF": "type: application/pdf\nsize: 20971520 bytes\nThis file is not text",
		"big.md":  "size: 20971520 bytes\nThis file is too large for this tool: it has 20971520 bytes, the limit is 8388608. Nothing of it was read.",
		"big":     "too large for this tool",
	} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		text := c.ok("read_note", args{"path": path}, want, version)
		runtime.ReadMemStats(&after)
		if used := after.TotalAlloc - before.TotalAlloc; used > 5<<20 {
			t.Errorf("%s: %d bytes allocated", path, used)
		}
		if strings.Contains(text, "text:") || strings.Contains(text, "xxx") {
			t.Errorf("%s: %.300s", path, text)
		}
	}
	lines := len(note) / len(line)
	text := c.ok("read_note", args{"path": "most.md", "offset": lines, "limit": 1}, fmt.Sprintf("lines %d to %d of %d", lines, lines, lines), "version: "+etagOf(note))
	if !strings.HasSuffix(text, "text:\n"+line) {
		t.Fatalf("%.300s", text)
	}

	// Something puts a large file in the place of a small one.
	h.put("a.md", "alpha", nil).require(t, http.StatusOK)
	h.tamper("a.md", big)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	waitFor(t, testTimeout, func() bool { return !c.call("read_note", args{"path": "a.md"}).IsError })
	runtime.ReadMemStats(&after)
	if used := after.TotalAlloc - before.TotalAlloc; used > 5<<20 {
		t.Errorf("a.md: %d bytes allocated", used)
	}
	c.ok("read_note", args{"path": "a.md"}, "version: "+etagOf("alpha"), "text:\nalpha")
}

// Errors of the filesystem have the names of folders in them.
func TestMCPNamesNoPlaceOnDisk(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("alpha")})
	dir := h.manager.engine.FilesDir()
	tool := reads("x", "x")
	gone := &syncengine.MirrorGoneError{Dir: dir, Reason: "does not exist any more"}
	for _, err := range []error{gone, &os.PathError{Op: "open", Path: filepath.Join(dir, "a.md"), Err: os.ErrPermission}, &os.PathError{Op: "open", Path: filepath.Join(h.manager.config.Dir, "x"), Err: os.ErrPermission}} {
		result := h.manager.toolResult(tool, answer{}, err, nil)
		if text := resultText(result); !result.IsError || strings.Contains(text, h.root) || strings.Contains(text, "api-cache") || strings.Contains(text, "mirror") {
			t.Errorf("%v: %s", err, text)
		}
	}
	c := h.mcp()
	list, err := json.Marshal(c.tools())
	requireNoError(t, err)
	for _, text := range []string{string(list), c.session.InitializeResult().Instructions} {
		for _, place := range []string{"mirror", ".ob1", "disk", h.root} {
			if strings.Contains(strings.ToLower(text), strings.ToLower(place)) {
				t.Errorf("%q in %s", place, text)
			}
		}
	}
}

func TestLongResultsAreCut(t *testing.T) {
	requireRipgrep(t)
	files := map[string][]byte{"big.md": []byte(strings.Repeat("needle "+strings.Repeat("x", 1000)+"\n", 90))}
	for i := range maxFound {
		files[fmt.Sprintf("notes/%03d.md", i)] = []byte("pin\n")
	}
	h := newAPIHarness(t, files)
	c := h.mcp()
	if text := c.ok("find_notes", args{"regexp": "md"}, "INCOMPLETE: only the first 200 of 201"); strings.Count(text, "\n") != maxFound {
		t.Fatalf("%d lines", strings.Count(text, "\n"))
	}
	if text := c.ok("search_notes", args{"query": "pin"}, "INCOMPLETE"); strings.Count(text, ": pin") != defaultLimit {
		t.Fatalf("%d matches", strings.Count(text, ": pin"))
	}
	if text := c.ok("search_notes", args{"query": "needle"}, "INCOMPLETE"); len(text) > maxSearchBytes+4096 || len(text) < maxSearchBytes/2 {
		t.Fatalf("%d bytes", len(text))
	}
}

func TestMCPEditsAtTheSameTime(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("- [ ] one\n- [ ] two\n")})
	c := h.mcp()
	var wg sync.WaitGroup
	for _, what := range []string{"one", "two"} {
		wg.Go(func() {
			result, err := c.session.CallTool(t.Context(), &mcp.CallToolParams{Name: "edit_note", Arguments: args{"path": "a.md", "old": "[ ] " + what, "new": "[x] " + what}})
			if err != nil || result.IsError {
				t.Errorf("%s: %v %+v", what, err, result)
			}
		})
	}
	wg.Wait()
	h.requireContents(map[string]string{"a.md": "- [x] one\n- [x] two\n"})
}

func TestMCPUnknownOutcome(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("alpha")})
	c := h.mcp()
	settle := func() {
		h.remote.SetHook(nil)
		h.sync()
	}
	for _, tc := range []struct {
		tool, hint string
		in         args
	}{
		{"create_note", "it was stored", args{"path": "new.md", "text": "x"}},
		{"replace_note", "still has the old version", args{"path": "a.md", "text": "x", "version": etagOf("alpha")}},
		{"append_to_note", "look for your text", args{"path": "a.md", "text": "x"}},
		{"append_to_note", "same idempotency_key", args{"path": "a.md", "text": "x", "idempotency_key": "1"}},
		{"edit_note", "only if your change is not there", args{"path": "a.md", "old": "alpha", "new": "x"}},
		{"edit_note", "same idempotency_key", args{"path": "a.md", "old": "alpha", "new": "x", "idempotency_key": "2"}},
		{"rename_note", "make the same call again", args{"from": "a.md", "to": "b.md", "version": etagOf("alpha")}},
	} {
		h.remote.SetHook(func(ev testserver.Event) testserver.Fault {
			return testserver.Fault{Drop: ev.Op == "chunk" || ev.Op == "push" && tc.tool == "rename_note"}
		})
		c.refused(tc.tool, tc.in, "OUTCOME UNKNOWN: ", "may or may not be stored", "ten seconds", tc.hint)
		settle()
		h.requireContents(map[string]string{"a.md": "alpha"})
	}
	h.remote.SetHook(func(ev testserver.Event) testserver.Fault { return testserver.Fault{LoseReply: ev.Op == "push"} })
	c.refused("delete_note", args{"path": "a.md", "version": etagOf("alpha")}, "OUTCOME UNKNOWN: ", "find_notes")
	settle()
	h.requireContents(map[string]string{})

	// The repeated rename completes the first one.
	c.ok("create_note", args{"path": "a.md", "text": "alpha"})
	in := args{"from": "a.md", "to": "b.md", "version": etagOf("alpha")}
	h.remote.SetHook(faultOn("push", "b.md", testserver.Fault{LoseReply: true}))
	c.refused("rename_note", in, "OUTCOME UNKNOWN: ", "paths: ")
	settle()
	c.ok("rename_note", in, "Renamed a.md to b.md")
	h.requireContents(map[string]string{"b.md": "alpha"})
}

func TestMCPNotices(t *testing.T) {
	requireRipgrep(t)
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("alpha"), "pic.png": {0xff}})
	h.stop()
	h.root = t.TempDir()
	dir := filepath.Join(t.TempDir(), "mirror")
	h.configure = func(cfg *syncengine.Config) { cfg.MirrorDir = dir }
	requireNoError(t, h.start())
	c := h.mcp()
	waitFor(t, testTimeout, func() bool { return h.status().Mirror.Readable })

	file := filepath.Join(h.manager.engine.FilesDir(), "a.md")
	requireNoError(t, os.Chmod(file, 0o600))
	requireNoError(t, os.WriteFile(file, []byte("by the agent"), 0o600))
	const notice = "rejected_changes: 1 in the last 24 hours"
	result := c.call("replace_note", args{"path": "a.md", "text": "beta", "version": etagOf("alpha")})
	if text := resultText(result); !strings.HasPrefix(text, notice+". "+rejectedToolHint+"\n") {
		t.Fatal(text)
	}
	c.refused("create_note", args{"path": "a.md", "text": "x"}, notice)
	c.ok("notes_status", nil, "rejected changes in the last 24 hours: 1", "a.md (changed)")
	for _, tool := range []string{"read_note", "notes_status"} {
		result := c.call(tool, map[string]args{"read_note": {"path": "pic.png"}}[tool])
		all, _ := json.Marshal(result)
		for _, place := range []string{"mirror", "files", ".ob1", filepath.Base(filepath.Dir(dir))} {
			if place == "files" && tool == "notes_status" {
				continue // it says how many there are
			}
			if strings.Contains(string(all), place) {
				t.Errorf("%s has %q: %s", tool, place, all)
			}
		}
	}
	if text := c.ok("read_note", args{"path": "a.md"}); strings.Contains(text, "rejected") || strings.Contains(text, "Sync state") {
		t.Fatalf("%s", text)
	}

	h.remote.SetHook(refuseConnections)
	h.remote.DropConnections()
	waitFor(t, testTimeout, func() bool { state, _ := h.manager.State(); return state != syncengine.StateLive })
	for _, tool := range []string{"find_notes", "notes_status"} {
		c.ok(tool, nil, "Sync state: ", "The last sync was ")
	}
	c.ok("search_notes", args{"query": "beta"}, "Sync state: ", "a.md:1: beta")
	c.ok("read_note", args{"path": "a.md"}, "Sync state: ", "text:\nbeta")
	c.refused("append_to_note", args{"path": "a.md", "text": "x"}, "Sync state: ", "retry_after_seconds: ", "not changed")
}

// The JSON packages replace wrong text silently.
func TestMCPRefusesDamagedText(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("alpha")})
	for _, text := range []string{`\ud83d`, "\xff"} {
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"append_to_note","arguments":{"path":"a.md","text":"` + text + `"}}}`
		resp := h.requestWithHeaders(http.MethodPost, "/mcp", strings.NewReader(body), map[string]string{
			"Authorization": "Bearer " + testAPIToken, "Content-Type": "application/json", "Accept": "application/json, text/event-stream",
		})
		if resp.status == http.StatusOK && !strings.Contains(resp.body, `"isError":true`) {
			t.Errorf("%q: %d %s", text, resp.status, resp.body)
		}
	}
	// A U+FFFD that is meant does not hide another one.
	for _, body := range []string{
		`{"name":"create_note","arguments":{"path":"new.md","text":"\ufffd \ud800"}}`,
		`{"name":"create_note","arguments":{"path":"new.md","text":"` + "\ufffd" + ` \uDC00\uD800"}}`,
		`{"name":"rename_note","arguments":{"from":"a.md","version":"` + etagOf("alpha") + `","text":"","to":"\ufffd\ud800x.md"}}`,
	} {
		name := "text"
		if strings.Contains(body, "rename") {
			name, body = "to", strings.Replace(body, `"text":"",`, "", 1)
		}
		resp := h.requestWithHeaders(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":`+body+`}`), map[string]string{
			"Authorization": "Bearer " + testAPIToken, "Content-Type": "application/json", "Accept": "application/json, text/event-stream",
		})
		if !strings.Contains(resp.body, `"isError":true`) || !strings.Contains(resp.body, "escape in "+name+": ") {
			t.Errorf("%s: %d %s", body, resp.status, resp.body)
		}
	}
	h.post("/api/edit/a.md", `{"old":"alpha","new":"\ufffd \ud800"}`).require(t, http.StatusBadRequest, "escape in new: ")
	h.post("/api/rename", `{"from":"a.md","to":"\ufffd\ud800.md"}`, "If-Match", etagOf("alpha")).require(t, http.StatusBadRequest, "escape in to: ")
	h.post("/api/rename", `{"from":"a.md","to":"`+"\xff"+`.md"}`, "If-Match", etagOf("alpha")).require(t, http.StatusBadRequest, "UTF-8")
	h.requireContents(map[string]string{"a.md": "alpha"})
	h.mcp().ok("append_to_note", args{"path": "a.md", "text": "\U0001f600 \ufffd <&>\u2028"})
	h.requireContents(map[string]string{"a.md": "alpha\n\U0001f600 \ufffd <&>\u2028"})
}

func TestCheckEscapes(t *testing.T) {
	for encoded, bad := range map[string]string{
		`{}`: "", `{"a":"\ud83d\ude00 \uD83D\uDE00"}`: "", `{"a":"\\ud800"}`: "", `{"a":"\"\\","b":"\u0041\ufffd"}`: "",
		`{"a":"\ud83d"}`: "a", `{"a":"x","b":"\ude00"}`: "b", `{"a":"\ud83d\ud83d\ude00"}`: "a", `{"a":"\ud83d\n"}`: "a", `{"a":"\\\ud83d"}`: "a",
		`{ "a" : "x\"" , "b" : [ {"c": "\ud83dx"} ] }`: "b", `{"a":"\ud83d\u0041"}`: "a", `{"a":"\ud83d\\ude00"}`: "a",
	} {
		err := checkEscapes([]byte(encoded))
		if (err != nil) != (bad != "") || err != nil && !strings.Contains(err.Error(), "escape in "+bad+": ") {
			t.Errorf("%s: %v", encoded, err)
		}
	}
}

// A panic outside of the goroutine of the request would end the process.
func TestAPanicOfAToolIsAnError(t *testing.T) {
	h := newAPIHarness(t, nil)
	s := NewServer(testAPIToken, h.manager, h.logger)
	server := mcp.NewServer(&mcp.Implementation{Name: "x"}, nil)
	addTool(s, server, reads("boom", "x"), func(context.Context, struct{}) (answer, error) { panic("secret") })
	near, far := mcp.NewInMemoryTransports()
	_, err := server.Connect(t.Context(), near, nil)
	requireNoError(t, err)
	session, err := mcp.NewClient(&mcp.Implementation{Name: "x"}, nil).Connect(t.Context(), far, nil)
	requireNoError(t, err)
	defer session.Close()
	if text := (&mcpClient{t, session}).refused("boom", nil, "internal error"); strings.Contains(text, "secret") {
		t.Fatal(text)
	}
}

// An agent has the tools and the instructions in its context all the time.
func TestMCPContextBudget(t *testing.T) {
	h := newAPIHarness(t, nil)
	c := h.mcp()
	tools := h.requestWithHeaders(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`), map[string]string{
		"Authorization": "Bearer " + testAPIToken, "Content-Type": "application/json", "Accept": "application/json, text/event-stream",
	}).body
	if strings.Contains(tools, "outputSchema") {
		t.Errorf("a tool promises structured content: %s", tools)
	}
	if strings.Contains(tools, `"null"`) {
		t.Errorf("a type is a union: %s", tools)
	}
	instructions := c.session.InitializeResult().Instructions
	t.Logf("tools/list %d bytes, instructions %d bytes", len(tools), len(instructions))
	if size := len(tools) + len(instructions); size > 9728 {
		t.Errorf("%d bytes; shorten the descriptions", size)
	}
	if lines := strings.Count(instructions, "\n") + 1; lines > 15 {
		t.Errorf("the instructions have %d lines", lines)
	}
	for _, tool := range c.tools() {
		if strings.Contains(tool.Description, "\n") || bytes.ContainsAny([]byte(tool.Name), "- ") {
			t.Errorf("%s: %s", tool.Name, tool.Description)
		}
		if tool.Annotations.ReadOnlyHint == slices.Contains(changingTools, tool.Name) || !tool.Annotations.ReadOnlyHint && tool.Annotations.DestructiveHint == nil {
			t.Errorf("%s: %+v", tool.Name, tool.Annotations)
		}
	}
}
