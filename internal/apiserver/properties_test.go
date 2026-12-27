package apiserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/wojas/ob1/internal/syncengine"
	"github.com/wojas/ob1/internal/testserver"
)

func (h *apiHarness) rawQuery(params ...string) apiResponse {
	h.t.Helper()
	query := url.Values{}
	for i := 0; i < len(params); i += 2 {
		query.Add(params[i], params[i+1])
	}
	return h.request(http.MethodGet, "/api/properties?"+query.Encode(), nil, testAPIToken)
}

type queryReply struct {
	Notes []struct {
		Path       string
		Properties map[string]any
	}
	Truncated bool
	Hint      string
	Warnings  []string
}

func (h *apiHarness) query(params ...string) queryReply {
	h.t.Helper()
	resp := h.rawQuery(params...)
	var reply queryReply
	if err := json.Unmarshal([]byte(resp.body), &reply); err != nil || resp.status != http.StatusOK {
		h.t.Fatalf("query %q: %d %v\n%s", params, resp.status, err, resp.body)
	}
	return reply
}

func (r queryReply) paths() string {
	var paths []string
	for _, note := range r.Notes {
		paths = append(paths, note.Path)
	}
	return strings.Join(paths, " ")
}

func properties(lines string) []byte {
	return []byte("---\n" + lines + "\n---\n# Title\nstatus: body\n")
}

func newQueryHarness(t *testing.T) *apiHarness {
	return newAPIHarness(t, map[string][]byte{
		"books/a.md":           properties("status: reading\npages: 400\ntags: [book, \"#fiction\"]\nauthor: \"[[people/Ann Bee|Ann]]\"\nstarted: 2026-12-25"),
		"books/b.md":           properties("Status: \" Reading \"\npages: 400.0\ntags:\n  - Book\nauthor: \"[[Ann Bee#Life]]\"\nrating:"),
		"books/c.md":           properties("status: 'done'\npages: 1e2\ntags: book\nauthor: Ann Bee\nrating: 5\nowned: true"),
		"books/old/d.md":       properties("status: [done, reading]\nrating: \"\"\nshop: {status: reading}\nauthor: \"[[people/Ann Bee.md]]\""),
		"books/old/e.MD":       []byte("\ufeff---\r\nstatus: next\r\npages: 7\r\nlinks: []\r\n---\r\ntext\r\n---\r\nstatus: body\r\n"),
		"books/plain.md":       []byte("# Plain\n---\nstatus: reading\n---\n#book\n"),
		"books/none.md":        properties("# only a comment"),
		"books/data.txt":       properties("status: reading"),
		".hidden/x.md":         properties("status: reading"),
		"notes/.hidden/y.md":   properties("status: reading"),
		"templates/book.md":    properties("status: next\ntitle: {{title}}"),
		"broken/open.md":       []byte("---\nstatus: reading\n\ntext\n"),
		"broken/list.md":       properties("- status"),
		"broken/yaml.md":       properties("status: reading\n  x: \"y"),
		"broken/twice.md":      properties("status: reading\nstatus: done"),
		"broken/big.md":        []byte("---\nstatus: reading\nx: " + strings.Repeat("x", maxFrontmatter) + "\n---\n"),
		"broken/two docs.md":   properties("status: reading\n--- # another\nx: 1"),
		"broken/not a line.md": []byte("---\nstatus: reading\n--- \n"),
	})
}

const allBooks = "books/a.md books/b.md books/c.md books/none.md books/old/d.md books/old/e.MD books/plain.md"

// REST and the tool have to find the same notes.
func TestQueryConditions(t *testing.T) {
	h := newQueryHarness(t)
	c := h.mcp()
	type list = []any
	for _, tc := range []struct {
		params []string // apart from folder=books
		in     args
		want   string
	}{
		{nil, args{}, allBooks},
		{[]string{"where", "status=reading"}, args{"where": args{"status": "reading"}}, "books/a.md books/b.md books/old/d.md"},
		{[]string{"where", "STATUS= READING "}, args{"where": args{" STATUS ": " READING "}}, "books/a.md books/b.md books/old/d.md"},
		{[]string{"where", "status=read"}, args{"where": args{"status": "read"}}, ""},
		{[]string{"where", "status=body"}, args{"where": args{"status": "body"}}, ""},
		{[]string{"where", "status=done", "where", "Status=next"}, args{"where": args{"status": list{"done", "next"}}}, "books/c.md books/old/d.md books/old/e.MD"},
		{[]string{"where", "status=reading", "where", "pages=400"}, args{"where": args{"status": "reading", "pages": 400}}, "books/a.md books/b.md"},
		{[]string{"where", "pages=+400.00"}, args{"where": args{"pages": "4e2"}}, "books/a.md books/b.md"},
		{[]string{"where", "Status=done", "where", "status=next"}, args{"where": args{"Status": "done", "status": "next"}}, "books/c.md books/old/d.md books/old/e.MD"},
		{[]string{"where", "pages=100"}, args{"where": args{"pages": 100.0}}, "books/c.md"},
		{[]string{"where", "owned=true"}, args{"where": args{"owned": true}}, "books/c.md"},
		{[]string{"where", "started=2026-12-25"}, args{"where": args{"started": "2026-12-25"}}, "books/a.md"},
		{[]string{"where", "tags=#book"}, args{"where": args{"tags": "#book"}}, "books/a.md books/b.md books/c.md"},
		{[]string{"where", "tags=Fiction"}, args{"where": args{"tags": "Fiction"}}, "books/a.md"},
		{[]string{"where", "status=#done"}, args{"where": args{"status": "#done"}}, ""},
		{[]string{"where", "author=ann bee"}, args{"where": args{"author": "ann bee"}}, "books/a.md books/b.md books/c.md books/old/d.md"},
		{[]string{"where", "author=[[Ann Bee]]"}, args{"where": args{"author": "[[Ann Bee]]"}}, "books/a.md books/b.md books/c.md books/old/d.md"},
		{[]string{"where", "author=people/Ann Bee"}, args{"where": args{"author": "[[people/Ann Bee|x]]"}}, "books/a.md books/old/d.md"},
		{[]string{"where", "author=people/Ann Bee.md"}, args{"where": args{"author": "people/Ann Bee.md"}}, "books/a.md books/old/d.md"},
		{[]string{"where", "author=ann"}, args{"where": args{"author": "[[Ann]]"}}, "books/a.md"},
		{[]string{"where", "author=others/Ann Bee"}, args{"where": args{"author": "[[others/Ann Bee]]"}}, ""},
		{[]string{"where", "shop=reading"}, args{"where": args{"shop": "reading"}}, ""},
		{[]string{"not", "status=reading"}, args{"not": args{"status": "reading"}}, "books/c.md books/none.md books/old/e.MD books/plain.md"},
		{[]string{"not", "status=reading", "not", "status=next", "not", "pages=5"}, args{"not": args{"status": list{"reading", "next"}, "pages": 5}}, "books/c.md books/none.md books/plain.md"},
		{[]string{"not", "shop=reading", "has", "shop"}, args{"not": args{"shop": "reading"}, "has": list{"shop"}}, "books/old/d.md"},
		{[]string{"has", "Rating"}, args{"has": list{"Rating"}}, "books/c.md"},
		{[]string{"has", "rating", "has", "started"}, args{"has": list{"rating", "started"}}, ""},
		{[]string{"missing", "rating"}, args{"missing": list{"rating"}}, "books/a.md books/b.md books/none.md books/old/d.md books/old/e.MD books/plain.md"},
		{[]string{"missing", "links", "has", "pages"}, args{"missing": list{"links"}, "has": list{"pages"}}, "books/a.md books/b.md books/c.md books/old/e.MD"},
		{[]string{"where", "status=reading", "not", "author=ann", "has", "tags", "missing", "rating"}, args{"where": args{"status": "reading"}, "not": args{"author": "ann"}, "has": list{"tags"}, "missing": list{"rating"}}, "books/b.md"},
	} {
		reply := h.query(append([]string{"folder", "books"}, tc.params...)...)
		if got := reply.paths(); got != tc.want || reply.Truncated || len(reply.Warnings) != 0 {
			t.Errorf("%q:\n got %s\nwant %s\n%+v", tc.params, got, tc.want, reply)
		}
		tc.in["folder"] = "books"
		var paths []string
		for line := range strings.Lines(c.ok("query_notes", tc.in)) {
			if line = strings.TrimSpace(line); strings.HasPrefix(line, "books/") {
				paths = append(paths, line)
			}
		}
		if got := strings.Join(paths, " "); got != tc.want {
			t.Errorf("%v:\n got %s\nwant %s", tc.in, got, tc.want)
		}
	}
}

func TestQueryScope(t *testing.T) {
	h := newQueryHarness(t)
	for _, tc := range []struct{ folder, glob, want string }{
		{"", "books/*.md", "books/a.md books/b.md books/c.md books/none.md books/plain.md"},
		{"", "a.md", "books/a.md"},
		{"", "A.md", ""},
		{"books", "!books/old/**", "books/a.md books/b.md books/c.md books/none.md books/plain.md"},
		{"books/", "!old", "books/a.md books/b.md books/c.md books/none.md books/plain.md"},
		{"books", "!old/", "books/a.md books/b.md books/c.md books/none.md books/plain.md"},
		{"books", "*.txt", ""},
		{"books/old", "", "books/old/d.md books/old/e.MD"},
		{"books/a.md", "", "books/a.md"},
		{".hidden", "", ".hidden/x.md"},
		{"notes", "", ""},
		{"templates", "", "templates/book.md"},
	} {
		if got := h.query("folder", tc.folder, "glob", tc.glob); got.paths() != tc.want {
			t.Errorf("%+v: %s", tc, got.paths())
		}
	}
	// ripgrep has the same opinion of the globs, if every note has a match.
	requireRipgrep(t)
	for _, glob := range []string{"*", "a.md", "A.md", "books/**", "/books/*.md", "!books/**", "!old", "!old/", "!books/old/", "!Books/**", "**/old/*", "*.{MD,txt}", "[ab].md", "!books/?.md", "b*/*.md"} {
		found := h.search("q", "^", "files_only", "true", "glob", glob).Files
		found = slices.DeleteFunc(found, func(path string) bool { return strings.HasPrefix(path, "broken/") })
		slices.Sort(found)
		if got := h.query("glob", glob).paths(); got != strings.Join(found, " ") {
			t.Errorf("glob %s: %s, but the search has %s", glob, got, found)
		}
	}
}

func TestQueryOutput(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": properties(strings.Join([]string{
		"zero: 0", "int: 400", "float: 4.50", "exp: 1e3", "plus: +5", "dot: .5", "hex: 0x1F", "padded: 007", "big: 12345678901234567890123", "inf: .inf",
		"yes: true", "No: FALSE", "on: on", "nothing: null", "tilde: ~", "blank:", `empty: ""`,
		"date: 2026-12-25", "time: 2026-12-25T10:00:00", `quoted: "400"`, "link: '[[A, B|c]]'",
		`list: [1, two, "a, b", "[[X]]", null, [3]]`, "block:\n  - x\n  - y z", "map:\n  a: 1\n  b: [true]", "none: []",
		`lines: "one\nother.md\n  status: done"`, "folded: >\n  a\n  b", "&n anchor: &v word", "alias: *v", "{{title}}: t", "Tab\u00e9: \u00e9 # comment",
	}, "\n"))})
	reply := h.query()
	got, err := json.Marshal(reply.Notes[0].Properties)
	requireNoError(t, err)
	want := `{"No":false,"Tab\u00e9":"\u00e9","alias":"word","anchor":"word","big":1.2345678901234568e+22,"blank":null,"block":["x","y z"],"date":"2026-12-25","dot":0.5,"empty":"","exp":1000,"float":4.5,"folded":"a b\n","hex":"0x1F","inf":".inf","int":400,"lines":"one\nother.md\n  status: done","link":"[[A, B|c]]","list":[1,"two","a, b","[[X]]",null,[3]],"map":{"a":1,"b":[true]},"none":[],"nothing":null,"on":"on","padded":"007","plus":5,"quoted":"400","tilde":null,"time":"2026-12-25T10:00:00","yes":true,"zero":0,"{\"{title: \\\"\\\"}\": \"\"}":"t"}`
	want = strings.ReplaceAll(want, `\u00e9`, "\u00e9")
	if string(got) != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	// The numbers are those of the note, not rounded, and the order is, too.
	resp := h.rawQuery()
	resp.require(t, http.StatusOK, `"float": 4.50`, `"exp": 1e3`, `"big": 12345678901234567890123`)
	if strings.Index(resp.body, `"zero"`) > strings.Index(resp.body, `"date"`) {
		t.Errorf("order: %s", resp.body)
	}

	wantText := `a.md
  zero: 0
  int: 400
  float: 4.50
  exp: 1e3
  plus: +5
  dot: .5
  hex: 0x1F
  padded: 007
  big: 12345678901234567890123
  inf: .inf
  yes: true
  No: FALSE
  on: on
  nothing: null
  tilde: ~
  blank:
  empty:
  date: 2026-12-25
  time: 2026-12-25T10:00:00
  quoted: 400
  link: [[A, B|c]]
  list: [1, two, "a, b", "[[X]]", null, [3]]
  block: [x, y z]
  map: {a: 1, b: [true]}
  none: []
  lines: "one\nother.md\n  status: done"
  folded: a b
  anchor: word
  alias: word
  {"{title: \"\"}": ""}: t
  Tab` + "\u00e9: \u00e9"
	c := h.mcp()
	if text := c.ok("query_notes", nil); text != wantText {
		t.Errorf("got\n%s\nwant\n%s", text, wantText)
	}
	if text := c.ok("query_notes", args{"fields": []string{"INT", "absent", "list"}}); text != "a.md\n  int: 400\n  list: [1, two, \"a, b\", \"[[X]]\", null, [3]]" {
		t.Errorf("fields: %s", text)
	}
	h.rawQuery("field", "int", "field", "Date").require(t, http.StatusOK, "\"properties\": {\n        \"int\": 400,\n        \"date\": \"2026-12-25\"\n      }")
	h.rawQuery("field", "absent").require(t, http.StatusOK, `"properties": {}`)
	h.rawQuery("where", "int=1").require(t, http.StatusOK, `"notes": []`, `"truncated": false`)
	c.ok("query_notes", args{"where": args{"int": 1}}, "No notes match.")
}

func TestQueryNamesNotesWithWrongProperties(t *testing.T) {
	h := newQueryHarness(t)
	// The condition does not matter: it is not known whether they match.
	for _, params := range [][]string{nil, {"where", "status=next"}, {"missing", "status"}} {
		got := h.query(append([]string{"folder", "broken"}, params...)...)
		if len(got.Notes) != 0 || len(got.Warnings) != 2 ||
			!strings.HasSuffix(got.Warnings[0], ": broken/big.md, broken/not a line.md, broken/open.md") ||
			!strings.HasSuffix(got.Warnings[1], ": broken/list.md, broken/twice.md, broken/two docs.md, broken/yaml.md") {
			t.Fatalf("%q: %+v", params, got)
		}
	}
	h.mcp().ok("query_notes", args{"where": args{"status": "next"}}, "Warning: left out, because their first line is ---", "Warning: left out, because the YAML", "books/old/e.MD\n  status: next")

	many := map[string][]byte{}
	for i := range 8 {
		many[fmt.Sprintf("%d.md", i)] = properties("- x")
	}
	if got := newAPIHarness(t, many).query(); len(got.Warnings) != 1 || !strings.HasSuffix(got.Warnings[0], "0.md, 1.md, 2.md, 3.md, 4.md and 3 more") {
		t.Fatalf("%+v", got)
	}
}

func TestQueryRefusals(t *testing.T) {
	h := newQueryHarness(t)
	for _, tc := range []struct {
		status int
		want   string
		params []string
	}{
		{400, "unknown parameter", []string{"path", "books"}},
		{400, "name=value", []string{"where", "status"}},
		{400, "use missing", []string{"where", "status="}},
		{400, "use missing", []string{"not", "status= "}},
		{400, "no name", []string{"where", "=x"}},
		{400, "no name", []string{"has", ""}},
		{400, "1 through 1000", []string{"limit", "0"}},
		{400, "1 through 1000", []string{"limit", "1001"}},
		{400, "invalid glob", []string{"glob", "a["}},
		{400, "invalid glob", []string{"glob", "!"}},
		{400, "invalid path", []string{"folder", "../x"}},
		{400, ".ob1", []string{"folder", ".ob1"}},
		{404, "folder does not exist", []string{"folder", "Books"}},
		{400, "more than 100", slices.Repeat([]string{"where", "a=b"}, 100)},
	} {
		resp := h.rawQuery(tc.params...)
		resp.require(t, tc.status, tc.want, `"hint"`)
	}
	h.request(http.MethodPut, "/api/properties", nil, testAPIToken).require(t, http.StatusMethodNotAllowed, "/api/properties")
	h.request(http.MethodGet, "/api/properties", nil, "").require(t, http.StatusUnauthorized)

	c := h.mcp()
	c.refused("query_notes", args{"where": args{"status": nil}}, "use missing")
	c.refused("query_notes", args{"where": args{"status": []any{}}}, "use missing")
	c.refused("query_notes", args{"where": args{"status": args{"a": 1}}}, `wrong value for "status" in where`)
	c.refused("query_notes", args{"not": args{"status": []any{[]any{"a"}}}}, `wrong value for "status" in not`)
	c.refused("query_notes", args{"where": args{"id": 1e17}}, "Give it as a string")
}

func TestQueryLimits(t *testing.T) {
	files := map[string][]byte{}
	for i := range 150 {
		files[fmt.Sprintf("many/%03d.md", i)] = properties(fmt.Sprintf("n: %d", i))
	}
	for i := range 60 {
		files[fmt.Sprintf("wide/%02d.md", i)] = properties("n: 1\ntext: " + strings.Repeat("x", 1000))
	}
	files["huge/a.md"] = properties("n: 1\ntext: " + strings.Repeat("x", 60000))
	files["huge/b.md"] = properties("n: 2")
	h := newAPIHarness(t, files)
	c := h.mcp()

	if got := h.query("folder", "many"); len(got.Notes) != defaultLimit || !got.Truncated || !strings.Contains(got.Hint, "limit=N") || got.Notes[99].Path != "many/099.md" {
		t.Fatalf("%d notes, %+v", len(got.Notes), got.Hint)
	}
	if got := h.query("folder", "many", "limit", "150"); len(got.Notes) != 150 || got.Truncated || got.Hint != "" {
		t.Fatalf("%d notes, %+v", len(got.Notes), got)
	}
	if text := c.ok("query_notes", args{"folder": "many", "limit": 7}); !strings.HasPrefix(text, "INCOMPLETE: ") || strings.Count(text, "  n: ") != 7 {
		t.Fatal(text)
	}
	if text := c.ok("query_notes", args{"folder": "wide"}); !strings.HasPrefix(text, "INCOMPLETE: ") || len(text) > maxSearchBytes+1024 || len(text) < maxSearchBytes/2 {
		t.Fatalf("%d bytes", len(text))
	}
	if text := c.ok("query_notes", args{"folder": "wide", "fields": []string{"n"}}); strings.Contains(text, "INCOMPLETE") || strings.Count(text, "\n  n: 1") != 60 {
		t.Fatal(text)
	}
	if text := c.ok("query_notes", args{"folder": "huge"}); text != "huge/a.md\n  (too large to show; use fields)\nhuge/b.md\n  n: 2" {
		t.Fatalf("%.300s", text)
	}

	h.manager.searchTimeout = time.Nanosecond
	if got := h.query(); !got.Truncated || len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], "stopped") {
		t.Fatalf("after the timeout: %+v", got)
	}
}

// What cannot be read is named, and never counts as a note without the property.
func TestQueryOfAnIncompleteCopy(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": properties("n: 1"), "b.md": properties("n: 2"), "dir/c.md": properties("n: 3")})
	h.stop()
	h.configure = func(cfg *syncengine.Config) {
		cfg.ProbeNames = func(*os.Root) (syncengine.NameRules, error) { return syncengine.NameRules{FoldsCase: true}, nil }
	}
	requireNoError(t, h.start())
	h.remote.SetHook(faultOn("pull", "gone.md", testserver.Fault{Reply: `{"err":"boom"}`}))
	requireNoError(t, h.remote.SetFileBody("A.md", properties("n: 4")))
	requireNoError(t, h.remote.SetFileBody("gone.md", properties("n: 5")))
	h.sync()
	// Other than ripgrep, this can read files whose names collide.
	got := h.query("missing", "x")
	if got.paths() != "A.md a.md b.md dir/c.md" || len(got.Warnings) != 1 || !strings.HasPrefix(got.Warnings[0], notDownloaded) || !strings.HasSuffix(got.Warnings[0], ": gone.md") {
		t.Fatalf("%+v", got)
	}
	h.mcp().ok("query_notes", nil, "Warning: "+notDownloaded+" (notes_status says why): gone.md")
	if got = h.query("folder", "dir"); len(got.Warnings) != 0 {
		t.Fatalf("warnings about other files: %+v", got)
	}
	if got = h.query("glob", "!gone.md"); len(got.Warnings) != 0 {
		t.Fatalf("warnings about other files: %+v", got)
	}

	queried := make(chan struct{}) // the files are restored after that
	h.remote.SetHook(func(ev testserver.Event) (fault testserver.Fault) {
		if ev.Op == "pull" {
			fault.Before = func() { <-queried }
		}
		return fault
	})
	makeWritable(h.mirrorPath(""))
	requireNoError(t, os.Remove(h.mirrorPath("b.md")))
	requireNoError(t, os.RemoveAll(h.mirrorPath("dir")))
	h.rawQuery("folder", "dir").require(t, http.StatusServiceUnavailable, "retry_after_seconds")
	got = h.query()
	close(queried)
	// Which of the two warnings has them depends on how far the scan is.
	if warnings := strings.Join(got.Warnings, "|"); got.paths() != "A.md a.md" || !strings.Contains(warnings, "b.md") || !strings.Contains(warnings, "dir/c.md") || !strings.Contains(warnings, "gone.md") {
		t.Fatalf("%+v", got)
	}
	waitFor(t, testTimeout, func() bool { return len(h.query().Notes) == 5 })
}

func TestReadPropertiesOfHostileNotes(t *testing.T) {
	aliases := "a0: &a0 [" + strings.Repeat("x,", 9) + "x]\n"
	for i := range 20 {
		aliases += fmt.Sprintf("a%d: &a%d [%s*a%d]\n", i+1, i+1, strings.Repeat(fmt.Sprintf("*a%d, ", i), 9), i)
	}
	keys := "a" // every level would quote the one before it again
	for range 30 {
		keys = `{? {"\"": ` + keys + `} : 1}`
	}
	fill := func(part string) string { return strings.Repeat(part, (maxFrontmatter-100)/len(part)) }
	for name, text := range map[string]string{
		"aliases":          aliases,
		"a long alias":     "a: &a " + strings.Repeat("x", 30000) + "\nb: [" + strings.Repeat("*a, ", 5000) + "]",
		"an alias in it":   "a: &a [*a]",
		"nested lists":     "a: " + fill("["),
		"nested maps":      "a: " + fill("{a: "),
		"nested dashes":    fill("- "),
		"40 lists":         "a: " + strings.Repeat("[", 40) + strings.Repeat("]", 40),
		"keys":             "a: " + keys,
		"an unknown alias": "a: *b",
		"wrong bytes":      "a: \xff",
	} {
		started := time.Now()
		if got, err := readProperties(strings.NewReader("---\n" + text + "\n---\n")); !errors.Is(err, errBadProperties) {
			t.Errorf("%s: %v %.100v", name, err, got)
		}
		if took := time.Since(started); took > 2*time.Second {
			t.Errorf("%s took %s", name, took)
		}
	}
	for name, text := range map[string]string{"comments": "a: 1\n" + fill("# x\n"), "commas": "a: [" + fill("a,") + "]", "lines": "a: |\n" + fill(" x\n"), "tagged": "a: !!int \"x\\\"\"\nb: !!float x\nc: !!bool maybe\nd: !x y"} {
		got, err := readProperties(strings.NewReader("---\n" + text + "\n---\n"))
		if _, encodeErr := json.Marshal(got); err != nil || encodeErr != nil || !got.has("a") {
			t.Errorf("%s: %v %v", name, err, encodeErr)
		}
	}
}

func TestReadPropertiesEnds(t *testing.T) {
	size := func(n int) string { return "---\na: " + strings.Repeat("x", n-len("---\na: \n---")) + "\n---" }
	for _, tc := range []struct {
		text string
		has  bool
		err  error
	}{
		{size(maxFrontmatter), true, nil},
		{size(maxFrontmatter) + "\n", false, errNotClosed},
		{size(maxFrontmatter + 1), false, errNotClosed},
		{size(maxFrontmatter) + "x\n---\n", false, errNotClosed},
		{"---\na: 1\n---", true, nil},
		{"\ufeff---\na: 1\n---", true, nil},
		{"---\r\na: 1\r\n---\r\n", true, nil},
		{"---\na: 1\n--- \n----\n", false, errNotClosed},
		{"---\n---\n", false, nil},
		{"---\n\n---\na: 1\n---\n", false, nil},
		{"---", false, errNotClosed},
		{"---\n", false, errNotClosed},
		{"--- \na: 1\n---\n", false, nil},
		{"----\na: 1\n---\n", false, nil},
		{"\n---\na: 1\n---\n", false, nil},
		{"--", false, nil},
		{"", false, nil},
		{"\ufeff", false, nil},
		{strings.Repeat("-", 2*maxFrontmatter), false, nil},
	} {
		if got, err := readProperties(strings.NewReader(tc.text)); got.has("a") != tc.has || !errors.Is(err, tc.err) {
			t.Errorf("%.20q (%d bytes): %v %v", tc.text, len(tc.text), got.has("a"), err)
		}
	}
}

func BenchmarkQuery(b *testing.B) {
	texts := make([]string, 5000)
	for i := range texts {
		texts[i] = string(properties(fmt.Sprintf("status: reading\npages: %d\ntags: [book, fiction]\nauthor: \"[[Ann Bee]]\"\nstarted: 2026-12-25", i))) + strings.Repeat("text\n", 500)
	}
	query := noteQuery{where: []condition{{"status", []wantedValue{newWantedValue("status", "done")}}}}
	for b.Loop() {
		for _, text := range texts {
			got, err := readProperties(strings.NewReader(text))
			if err != nil || query.matches(got) {
				b.Fatal(err)
			}
		}
	}
}

// TestQueryTime shows the time for a large vault, with the files. It only runs if asked,
// because creating the notes takes time from the tests that run next to it.
func TestQueryTime(t *testing.T) {
	count, _ := strconv.Atoi(os.Getenv("OB1_TEST_QUERY_NOTES"))
	if count <= 0 {
		t.Skip("set OB1_TEST_QUERY_NOTES to a number of notes, such as 3000")
	}
	files := map[string][]byte{}
	for i := range count {
		files[fmt.Sprintf("%02d/%04d.md", i%40, i)] = append(properties(fmt.Sprintf("status: reading\npages: %d\ntags: [book, fiction]\nauthor: \"[[Ann Bee]]\"\nstarted: 2026-12-25", i)), strings.Repeat("text\n", 500)...)
	}
	h := newAPIHarness(t, files)
	for range 3 {
		started := time.Now()
		got := h.query("where", "status=reading", "where", fmt.Sprintf("pages=%d", count-1))
		t.Logf("%d notes in %s", len(files), time.Since(started))
		if got.paths() != fmt.Sprintf("%02d/%04d.md", (count-1)%40, count-1) {
			t.Fatalf("%+v", got)
		}
	}
}

// A number with an exponent goes through a float64, which is exact for 15 digits.
func TestLongNumbersAreComparedAsText(t *testing.T) {
	if sameText("9007199254740993e0", "9007199254740992") {
		t.Fatal("a rounded number is equal to another one")
	}
	if !sameText("4e2", "400.0") || !sameText("123456789012345e-5", "1234567890.12345") {
		t.Fatal("equal numbers are not equal")
	}
}
