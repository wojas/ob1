package apiserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/wojas/ob1/internal/testserver"
)

func (h *apiHarness) setProperties(path string, set args, remove []string, headers ...string) apiResponse {
	h.t.Helper()
	body, err := json.Marshal(map[string]any{"path": path, "set": set, "remove": remove})
	requireNoError(h.t, err)
	return h.post("/api/properties", string(body), headers...)
}

// Every case has the whole text of the note, before and after.
func TestSetPropertiesKeepsTheRest(t *testing.T) {
	const body = "---\n# Title\n---\nstatus: body\n---\n"
	type list = []any
	for _, tc := range []struct {
		name          string
		before, after string // between the lines ---, unless they begin with "!"
		set           args
		remove        []string
	}{
		{"order", "a: 1\nstatus: develop\nz: 2\n", "a: 1\nstatus: done\nz: 2\n", args{"status": "done"}, nil},
		{"new at the end, by name", "z: 1\n", "z: 1\nb: x\nc: y\n", args{"c": "y", "b": "x"}, nil},
		{"all at once", "a: 1\nb: 2\nc: 3\n", "a: 9\nc: 3\nd: 4\n", args{"a": 9, "d": 4}, []string{"b"}},

		{"inline list, one more", "tags: [a, b]\nz: 1\n", "tags: [a, b, c]\nz: 1\n", args{"tags": list{"a", "b", "c"}}, nil},
		{"inline list without spaces", "tags: [a,b] # c\n", "tags: [a,b,c] # c\n", args{"tags": list{"a", "b", "c"}}, nil},
		{"inline list with spaces", "tags: [ a , b ]\n", "tags: [ b ]\n", args{"tags": list{"b"}}, nil},
		{"inline list, comma at the end", "tags: [a, b,]\n", "tags: [a, x]\n", args{"tags": list{"a", "x"}}, nil},
		{"inline list keeps the quotes of others", "tags: ['a', b]\n", "tags: ['a', b, \"c, d\", e]\n", args{"tags": list{"a", "b", "c, d", "e"}}, nil},
		{"inline list, single quotes", "tags: ['a', 'b']\n", "tags: ['a', 'it''s']\n", args{"tags": list{"a", "it's"}}, nil},
		{"inline list to empty", "tags: [a, b]\n", "tags: []\n", args{"tags": list{}}, nil},
		{"empty inline list", "tags: []\n", "tags: [a, b]\n", args{"tags": list{"a", "b"}}, nil},
		{"empty inline list with a space", "tags: [ ] # c\n", "tags: [a] # c\n", args{"tags": list{"a"}}, nil},

		{"list without indentation", "tags:\n- a\n- b\nz: 1\n", "tags:\n- a\n- b\n- c\nz: 1\n", args{"tags": list{"a", "b", "c"}}, nil},
		{"list with two spaces", "tags:\n  - a\n  - b\nz: 1\n", "tags:\n  - b\n  - c\nz: 1\n", args{"tags": list{"b", "c"}}, nil},
		{"list with wide items", "tags:\n    -   a\n", "tags:\n    -   x\n    -   a\n", args{"tags": list{"x", "a"}}, nil},
		{"list with comments", "tags: # t\n  # first\n  - a # x\n  # second\n\n  - b # y\n  - c # z\n  # end\nz: 1\n", "tags: # t\n  # first\n  - a # x\n  # second\n\n  - d # y\n  - c # z\n  - e\n  # end\nz: 1\n", args{"tags": list{"a", "d", "c", "e"}}, nil},
		{"list, middle item gone", "l:\n- a\n- b\n- c\n", "l:\n- a\n- c\n", args{"l": list{"a", "c"}}, nil},
		{"list, item in front and in the middle", "l:\n- a\n- c\n", "l:\n- x\n- a\n- b\n- c\n", args{"l": list{"x", "a", "b", "c"}}, nil},
		{"list in another order", "l:\n- a\n- b\n", "l:\n- b\n- a\n", args{"l": list{"b", "a"}}, nil},
		{"list in double quotes", "l:\n  - \"[[A]]\"\n  - \"b\"\n", "l:\n  - \"[[A]]\"\n  - \"b\"\n  - \"c\"\n", args{"l": list{"[[A]]", "b", "c"}}, nil},
		{"list with an item without value", "l:\n  -\n  - b\n", "l:\n  - a\n  - b\n", args{"l": list{"a", "b"}}, nil},
		{"list to empty", "l: # c\n  - a\nz: 1\n", "l: [] # c\nz: 1\n", args{"l": list{}}, nil},
		{"list to scalar", "l:\n  - a\n  - b\nz: 1\n", "l: x\nz: 1\n", args{"l": "x"}, nil},
		{"inline list to scalar", "l: ['a', 'b'] # c\n", "l: 'x' # c\n", args{"l": "x"}, nil},
		{"scalar to list", "l: a # c\nz: 1\n", "l: # c\n  - a\n  - b\nz: 1\n", args{"l": list{"a", "b"}}, nil},
		{"scalar in quotes to list", "l: 'a'\n", "l:\n  - 'a'\n  - 'b'\n", args{"l": list{"a", "b"}}, nil},
		{"scalar to empty list", "l: a\n", "l: []\n", args{"l": list{}}, nil},
		{"nothing to list", "l:\nz: 1\n", "l:\n  - a\nz: 1\n", args{"l": list{"a"}}, nil},
		{"null to list", "l: null\n", "l:\n  - a\n", args{"l": list{"a"}}, nil},
		{"new list", "z: 1\n", "z: 1\nl:\n  - a\n  - \"[[B]]\"\n  - 5\n  - \"5\"\nm: []\n", args{"l": list{"a", "[[B]]", 5, "5"}, "m": list{}}, nil},

		{"plain stays plain", "pages: 400\n", "pages: 800\n", args{"pages": "800"}, nil},
		{"single quotes stay", "a: 'x'\n", "a: 'it''s: 5'\n", args{"a": "it's: 5"}, nil},
		{"double quotes stay", "a: \"x\"\n", "a: \"5 \\\"y\\\" \\\\\"\n", args{"a": `5 "y" \`}, nil},
		{"number in quotes", "a: \"4\"\n", "a: \"5\"\n", args{"a": 5}, nil},
		{"plain cannot stay", "a: x\nb: x\nc: x\nd: x\ne: x\n", "a: \"[[X]]\"\nb: \"a: b\"\nc: \"#x\"\nd: \"\"\ne: \" x\"\n", args{"a": "[[X]]", "b": "a: b", "c": "#x", "d": "", "e": " x"}, nil},
		{"single quotes cannot stay", "a: 'x'\n", "a: \"x\\ny\"\n", args{"a": "x\ny"}, nil},
		{"empty has no style", "a:\nb: # c\nc: ~\nd:   \n", "a: x\nb: \"5\" # c\nc: \"true\"\nd: 5   \n", args{"a": "x", "b": "5", "c": "true", "d": 5}, nil},

		{"new values", "", "a: \"400\"\nb: 400\nc: true\nd: \"true\"\ne: \"null\"\nf: 2026-12-25\ng: \"[[Ann Bee|Ann]]\"\nh: \"a: b\"\ni: \"#x\"\nj: \"\"\nk: \" x \"\nl: http://example.com/#x\nm: \"- x\"\nn: -x\no: \"@x\"\np: \"x #y\"\nq: x#y\nr: 4.5\ns: \"0x1F\"\nt: \"~\"\nu: \"x:\"\nv: it's \"so\", [yes]\nw: \"x\\ty\u200b\"\nx: \"\\\"x\\\"\"\n",
			args{"a": "400", "b": 400, "c": true, "d": "true", "e": "null", "f": "2026-12-25", "g": "[[Ann Bee|Ann]]", "h": "a: b", "i": "#x", "j": "", "k": " x ", "l": "http://example.com/#x", "m": "- x", "n": "-x", "o": "@x", "p": "x #y", "q": "x#y", "r": 4.5, "s": "0x1F", "t": "~", "u": "x:", "v": `it's "so", [yes]`, "w": "x\ty\u200b", "x": `"x"`}, nil},
		{"new names", "z: 1\n", "z: 1\n\"#a\": 1\n\"5\": 1\nThe name: 1\n\"a: b\": 1\n\"null\": 1\n", args{"#a": 1, "5": 1, "The name": 1, "a: b": 1, "null": 1}, nil},

		{"comments and blank lines", "# top\n\na: 1   # one\n\n# before b\nb: x\t# two\n\n# end\n\n", "# top\n\na: 2   # one\n\n# before b\nb: y\t# two\n\n# end\n\nc: 3\n", args{"a": 2, "b": "y", "c": 3}, nil},
		{"spaces around", "a :  x  \n", "a :  y  \n", args{"a": "y"}, nil},
		{"indented", "  a: 1\n  b: 2\n", "  a: 1\n  b:\n    - x\n  c: 3\n", args{"b": list{"x"}, "c": 3}, nil},
		{"wide characters", "caf\u00e9 \U0001f600: \U0001f600 x # \u00e9\nl: [\U0001f600, \u00e9]\n", "caf\u00e9 \U0001f600: \u00e9 # \u00e9\nl: [\U0001f600, \u00e9, z]\n", args{"CAF\u00c9 \U0001f600": "\u00e9", "l": list{"\U0001f600", "\u00e9", "z"}}, nil},
		{"others are as strange as they like", "m:\n  k: {a: [1, 2]}\n  # c\nt: |\n  a\n\n   b\nx: 1\nf: >-\n  a\n  b\n{{title}}: 1\n", "m:\n  k: {a: [1, 2]}\n  # c\nt: |\n  a\n\n   b\nx: 2\nf: >-\n  a\n  b\n{{title}}: 1\nn: 1\n", args{"x": 2, "n": 1}, nil},

		{"name in other letter case", "Status: a\n\"The Name\": b\n", "Status: x\n\"The Name\": y\n", args{"sTATUS": "x", "the name": "y"}, nil},
		{"tags", "tags: a\ntag: ['b']\n", "tags:\n  - a\n  - c/d\ntag: ['x']\n", args{"tags": list{"#a", "#c/d"}, "Tag": list{"#x"}}, nil},
		{"a # in other properties", "z: 1\n", "z: 1\nroom: \"#5\"\ntags: x\n", args{"room": "#5", "tags": "#x"}, nil},

		{"remove the first", "a: 1 # c\nb: 2\nc: 3\n", "b: 2\nc: 3\n", nil, []string{"A"}},
		{"remove a middle one", "a: 1\n# b\nb: 2\n\nc: 3\n", "a: 1\n# b\n\nc: 3\n", nil, []string{"b"}},
		{"remove the last", "a: 1\nb: 2\n", "a: 1\n", nil, []string{"b"}},
		{"remove the only one", "a: 1\n", "", nil, []string{"a"}},
		{"remove a list", "a: 1\nl:\n  - x\n  # c\n  - y\n  # after\nc: 3\n", "a: 1\n  # after\nc: 3\n", nil, []string{"l"}},
		{"remove an inline list, and nothing", "l: [a, b]\nn:\nc: 3\n", "c: 3\n", nil, []string{"l", "n", "absent"}},

		{"no properties", "!# Title\n---\nx: 1\n---\n", "!---\na: 1\n---\n# Title\n---\nx: 1\n---\n", args{"a": 1}, nil},
		{"no properties, CRLF", "!x\r\ny", "!---\r\na:\r\n  - b\r\n---\r\nx\r\ny", args{"a": list{"b"}}, nil},
		{"no properties, BOM", "!\ufeffx", "!\ufeff---\na: 1\n---\nx", args{"a": 1}, nil},
		{"empty note", "!", "!---\na: 1\n---\n", args{"a": 1}, nil},
		{"empty properties", "", "a: 1\n", args{"a": 1}, nil},
		{"only a comment", "# c\n", "# c\na: 1\n", args{"a": 1}, nil},
		{"nothing after them", "!---\na: 1\n---", "!---\na: 2\nb: 3\n---", args{"a": 2, "b": 3}, nil},
		{"BOM", "!\ufeff---\na: 1\n---\nx", "!\ufeff---\na: 2\n---\nx", args{"a": 2}, nil},
		{"CRLF", "!---\r\na: 1 # c\r\nl:\r\n  - x\r\ns: y\r\ne:\r\n---\r\nx\ny\r\n", "!---\r\na: 2 # c\r\nl:\r\n  - x\r\n  - z\r\ns:\r\n  - y\r\ne: 1\r\nn: 1\r\n---\r\nx\ny\r\n", args{"a": 2, "l": list{"x", "z"}, "s": list{"y"}, "n": 1, "e": 1}, nil},
	} {
		whole := func(text string) string {
			if rest, ok := strings.CutPrefix(text, "!"); ok {
				return rest
			}
			return "---\n" + text + body
		}
		// As it comes from JSON.
		encoded, err := json.Marshal(tc.set)
		requireNoError(t, err)
		var set args
		requireNoError(t, json.Unmarshal(encoded, &set))
		change, err := newPropertyChange(set, tc.remove)
		requireNoError(t, err)
		got, changes, err := change.apply([]byte(whole(tc.before)))
		if err != nil || string(got) != whole(tc.after) || len(changes) == 0 {
			t.Errorf("%s: %v %q\n got %q\nwant %q", tc.name, err, changes, got, whole(tc.after))
			continue
		}
		if again, _, err := change.apply(got); !errors.Is(err, errNothingToChange) {
			t.Errorf("%s again: %v %q", tc.name, err, again)
		}
	}
}

var refusedChanges = []struct {
	name, before string // between the lines ---, unless it begins with "!"
	set          args
	remove       []string
	status       int
	want         string
}{
	{"nested", "a:\n  b: 1\n", args{"a": 1}, nil, 409, "properties of its own"},
	{"remove nested", "a: {b: 1}\n", nil, []string{"a"}, 409, "properties of its own"},
	{"literal", "a: |\n  x\n", args{"a": "y"}, nil, 409, "more than one line"},
	{"folded", "a: >\n  x\n", nil, []string{"a"}, 409, "more than one line"},
	{"plain on two lines", "a: x\n  y\n", args{"a": "z"}, nil, 409, "more than one line"},
	{"plain after a blank line", "a: x\n\n  y\n", args{"a": "z"}, nil, 409, "more than one line"},
	{"plain below the name", "a:\n  x\n", args{"a": "z"}, nil, 409, "more than one line"},
	{"quoted on two lines", "a: \"x\n  y\"\n", args{"a": "z"}, nil, 409, "more than one line"},
	{"single quotes on two lines", "a: 'x\n  y'\n", nil, []string{"a"}, 409, "more than one line"},
	{"inline list on two lines", "a: [x,\n  y]\n", args{"a": []any{"z"}}, nil, 409, "more than one line"},
	{"item on two lines", "a:\n  - x\n    y\n", args{"a": []any{"z"}}, nil, 409, "more than one line"},
	{"link without quotes", "a: [[X]]\n", args{"a": "z"}, nil, 409, "[[a link]] without quotes"},
	{"list of mappings", "a:\n  - b: 1\n    c: 2\n", nil, []string{"a"}, 409, "simple values"},
	{"twice in other letter case", "a: 1\nA: 2\n", args{"a": 3}, nil, 409, "more than once"},
	{"remove twice in other letter case", "a: 1\nA: 2\n", nil, []string{"a"}, 409, "more than once"},
	// Lower case alone does not make these two the same, but they are.
	{"remove twice with a final sigma", "\u039f\u03a3: 1\n\u03bf\u03c2: 2\n", nil, []string{"\u03bf\u03c2"}, 409, "more than once"},
	{"set twice with a final sigma", "\u039f\u03a3: 1\n\u03bf\u03c2: 2\n", args{"\u03bf\u03c3": 3}, nil, 409, "more than once"},
	{"twice", "a: 1\na: 2\nb: 1\n", args{"b": 3}, nil, 409, "not valid"},
	{"anchor", "a: &x 1\nb: 2\n", args{"b": 3}, nil, 409, "anchor"},
	{"alias", "a: &x 1\nc: *x\nb: 2\n", nil, []string{"b"}, 409, "alias"},
	{"tag", "a: !!str 1\n", args{"a": 3}, nil, 409, "tag"},
	{"flow mapping", "{a: 1}\n", args{"a": 3}, nil, 409, "{name: value}"},
	{"question mark", "? a\n: 1\n", args{"a": 3}, nil, 409, "unusual"},
	{"line separator", "a: 1\nb: \"x\u2028y\"\nc: 1\n", args{"c": 3}, nil, 409, "unusual line breaks"},
	{"not YAML", "a: 1\n  b: \"x\n", args{"a": 3}, nil, 409, "not valid"},
	{"not a mapping", "- a\n", args{"a": 3}, nil, 409, "not valid"},
	{"not closed", "!---\na: 1\n", args{"a": 3}, nil, 409, "no other line ---"},
	{"end marker", "a: 1\n...\n", args{"b": 3}, nil, 500, "left as it was"},
	{"a comment that would become text", "a: |\n  x\nb: 1\n  # c\nd: 1\n", nil, []string{"b"}, 500, "\"a\" has another value"},
	{"object", "a: 1\n", args{"a": args{"b": 1}}, nil, 400, "an object or a list in a list"},
	{"list in a list", "a: 1\n", args{"a": []any{[]any{"b"}}}, nil, 400, "an object or a list in a list"},
	{"null", "a: 1\n", args{"a": nil}, nil, 400, "name it in remove"},
	{"null in a list", "a: 1\n", args{"a": []any{nil}}, nil, 400, "is null"},
	{"set and remove", "a: 1\n", args{"a": 2}, []string{"A"}, 400, "given twice"},
	{"set twice", "a: 1\n", args{"a": 2, "A": 3}, nil, 400, "given twice"},
	{"remove twice", "a: 1\n", nil, []string{"a", "a"}, 400, "given twice"},
	{"no name", "a: 1\n", args{" ": 2}, nil, 400, "no name"},
	{"nothing", "a: 1\n", nil, nil, 400, "both empty"},
	{"large number", "a: 1\n", args{"a": 1e17}, nil, 400, "Give it as a string"},
	{"too much", "a: 1\n", args{"a": strings.Repeat("x", maxFrontmatter)}, nil, 400, "larger than 64 KiB"},
	{"too much together", "a: " + strings.Repeat("x", 40000) + "\n", args{"b": strings.Repeat("x", 40000)}, nil, 400, "larger than 64 KiB"},
	{"not text", "!a\xff", args{"a": 1}, nil, 409, "not UTF-8"},
}

func TestSetPropertiesRefusals(t *testing.T) {
	files := map[string][]byte{"books/a.txt": []byte("x"), "folder.md/x.md": []byte("x")}
	want := map[string]string{"books/a.txt": "x", "folder.md/x.md": "x"}
	path := func(i int) string { return fmt.Sprintf("%02d.md", i) }
	for i, tc := range refusedChanges {
		text, whole := strings.CutPrefix(tc.before, "!")
		if !whole {
			text = "---\n" + text + "---\nbody\n"
		}
		files[path(i)], want[path(i)] = []byte(text), text
	}
	h := newAPIHarness(t, files)
	h.remote.SetHook(func(ev testserver.Event) testserver.Fault {
		if ev.Op == "push" {
			t.Errorf("a change of %s was sent", ev.Path)
		}
		return testserver.Fault{}
	})
	c := h.mcp()
	for i, tc := range refusedChanges {
		resp := h.setProperties(path(i), tc.set, tc.remove)
		in := args{"path": path(i)}
		if tc.set != nil {
			in["set"] = tc.set
		}
		if tc.remove != nil {
			in["remove"] = tc.remove
		}
		text := c.refused("set_properties", in, tc.want)
		if resp.status != tc.status || !strings.Contains(strings.ReplaceAll(resp.body, `\"`, `"`), tc.want) || !strings.Contains(resp.body, `"hint"`) {
			t.Errorf("%s: %d %s", tc.name, resp.status, resp.body)
		}
		if tc.status != http.StatusBadRequest && tc.name != "not text" && (!strings.Contains(text, "edit_note") || !strings.Contains(resp.body, "/api/edit/")) {
			t.Errorf("%s: %s\n%s", tc.name, text, resp.body)
		}
	}
	c.refused("set_properties", args{"path": "none.md", "set": args{"a": 1}}, "does not exist", "create_note")
	c.refused("set_properties", args{"path": "books/a.txt", "set": args{"a": 1}}, "only .md files")
	c.refused("set_properties", args{"path": "folder.md", "set": args{"a": 1}}, "path is a folder")
	h.setProperties("none.md", args{"a": 1}, nil).require(t, http.StatusNotFound, "PUT /api/notes/")
	h.setProperties("", args{"a": 1}, nil).require(t, http.StatusBadRequest)
	h.setProperties("00.md", args{"b": 1}, nil, "If-Match", etagOf("old")).require(t, http.StatusPreconditionFailed)
	for _, body := range []string{"", "x", `{"path":"00.md","set":{"b":1},"x":1}`, `{"path":"00.md","set":{"b":1}}{}`, `{"path":"00.md","set":["b"]}`, "{\"path\":\"00.md\",\"set\":{\"b\":\"\xff\"}}", `{"path":"00.md","set":{"b":"\ud83d"}}`} {
		h.post("/api/properties", body).require(t, http.StatusBadRequest, "hint")
	}
	h.post("/api/properties?x=1", `{"path":"00.md","set":{"b":1}}`).require(t, http.StatusBadRequest, "unknown parameter")

	h.limitWrites(true)
	h.setProperties("00.md", args{"b": 1}, nil).require(t, http.StatusForbidden)
	h.remote.SetHook(nil)
	h.requireContents(want)
}

func TestSetProperties(t *testing.T) {
	const before = "---\nstatus: develop\nholder: Ann\n---\ntext\n"
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte(before), "b.md": []byte(before)})
	c := h.mcp()
	in := args{"path": "a.md", "set": args{"Status": "done", "rating": 4, "tags": []any{"#x"}}, "remove": []any{"holder"}}
	const after = "---\nstatus: done\nrating: 4\ntags:\n  - x\n---\ntext\n"
	if text := c.ok("set_properties", in); text != "Changed a.md\nversion: "+etagOf(after)+"\nstatus: develop -> done\nholder: removed\nrating: added 4\ntags: added [x]" {
		t.Fatal(text)
	}
	resp := h.setProperties("b.md", in["set"].(args), []string{"holder"}, "If-Match", etagOf(before))
	resp.require(t, http.StatusOK, `"path": "b.md"`, `"etag": "`+etagOf(after)+`"`, `"ok": true`, `"status: develop -\u003e done",`, `"holder: removed"`)
	h.requireContents(map[string]string{"a.md": after, "b.md": after})

	// The same again stores nothing.
	h.remote.SetHook(func(ev testserver.Event) testserver.Fault {
		if ev.Op == "push" {
			t.Errorf("%s was stored again", ev.Path)
		}
		return testserver.Fault{}
	})
	if text := c.ok("set_properties", in); text != "Nothing to change: the properties are as asked already in a.md\nversion: "+etagOf(after) {
		t.Fatal(text)
	}
	h.setProperties("b.md", in["set"].(args), []string{"holder"}).require(t, http.StatusOK, `"changes": []`, etagOf(after))
	h.remote.SetHook(nil)

	// Unknown outcome: the same call again is safe.
	h.remote.SetHook(faultOn("chunk", "a.md", testserver.Fault{LoseReply: true}))
	c.refused("set_properties", args{"path": "a.md", "set": args{"rating": 5}}, "OUTCOME UNKNOWN: ", "same call again")
	h.remote.SetHook(nil)
	h.sync()
	c.ok("set_properties", args{"path": "a.md", "set": args{"rating": 5}}, "Nothing to change")
	h.requireContents(map[string]string{"a.md": strings.Replace(after, "4", "5", 1), "b.md": after})
}

// The change of another device arrives right before the check, or during the upload.
func TestSetPropertiesWhileAnotherDeviceWrites(t *testing.T) {
	for _, tc := range []struct {
		name, op, theirs, want string
		status                 int
	}{
		{"elsewhere", "ping", "---\nz: 1\nstatus: x\n---\ntheirs\n", "---\nz: 1\nstatus: done\n---\ntheirs\n", http.StatusOK},
		{"elsewhere during the upload", "chunk", "---\nz: 1\nstatus: x\n---\ntheirs\n", "---\nz: 1\nstatus: done\n---\ntheirs\n", http.StatusOK},
		{"the same", "ping", "---\nstatus: done\n---\ntheirs\n", "---\nstatus: done\n---\ntheirs\n", http.StatusOK},
		{"the same during the upload", "chunk", "---\nstatus: done\n---\ntheirs\n", "---\nstatus: done\n---\ntheirs\n", http.StatusOK},
		{"refused now", "ping", "---\nstatus: {a: 1}\n---\ntheirs\n", "---\nstatus: {a: 1}\n---\ntheirs\n", http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newAPIHarness(t, map[string][]byte{"a.md": []byte("---\nstatus: x\n---\nmine\n")})
			var once sync.Once
			h.remote.SetHook(func(ev testserver.Event) testserver.Fault {
				if ev.Op != tc.op {
					return testserver.Fault{}
				}
				return testserver.Fault{Before: func() {
					once.Do(func() { requireNoError(t, h.remote.SetFileBody("a.md", []byte(tc.theirs))) })
				}}
			})
			h.setProperties("a.md", args{"status": "done"}, nil).require(t, tc.status)
			h.remote.SetHook(nil)
			h.requireContents(map[string]string{"a.md": tc.want})
		})
	}
}

// The check before a note is written has to find every kind of damage by itself.
func TestVerifyProperties(t *testing.T) {
	const before = "---\na: 1\nb: x\nc: [1, 2]\n---\ntext\n"
	change, err := newPropertyChange(args{"b": "y", "n": 5.0}, []string{"c"})
	requireNoError(t, err)
	verify := func(after string) error {
		_, err := verifyProperties([]byte(before), []byte(after), change)
		return err
	}
	requireNoError(t, verify("---\na: 1\nb: y\nn: 5\n---\ntext\n"))
	for name, after := range map[string]string{
		"text":             "---\na: 1\nb: y\nn: 5\n---\ntext",
		"BOM":              "\ufeff---\na: 1\nb: y\nn: 5\n---\ntext\n",
		"nothing":          "text\n",
		"unclosed":         "---\na: 1\nb: y\nn: 5\ntext\n",
		"invalid":          "---\na: 1\nb: y\nn: 5: 6\n---\ntext\n",
		"other value":      "---\na: 2\nb: y\nn: 5\n---\ntext\n",
		"other type":       "---\na: \"1\"\nb: y\nn: 5\n---\ntext\n",
		"other order":      "---\nb: y\na: 1\nn: 5\n---\ntext\n",
		"other name":       "---\nA: 1\nb: y\nn: 5\n---\ntext\n",
		"lost":             "---\nb: y\nn: 5\n---\ntext\n",
		"old value":        "---\na: 1\nb: x\nn: 5\n---\ntext\n",
		"list for scalar":  "---\na: 1\nb: [y]\nn: 5\n---\ntext\n",
		"not removed":      "---\na: 1\nb: y\nc: [1, 2]\nn: 5\n---\ntext\n",
		"not added":        "---\na: 1\nb: y\n---\ntext\n",
		"added as text":    "---\na: 1\nb: y\nn: \"5\"\n---\ntext\n",
		"added twice":      "---\na: 1\nb: y\nn: 5\nN: 5\n---\ntext\n",
		"added in between": "---\na: 1\nn: 5\nb: y\n---\ntext\n",
		"something else":   "---\na: 1\nb: y\nn: 5\nx: 1\n---\ntext\n",
	} {
		if verify(after) == nil {
			t.Errorf("%s: not found", name)
		}
	}
}

// Random properties in random styles. The generator knows what they mean, so this does not
// depend on how a note is read.
func FuzzSetProperties(f *testing.F) {
	for seed := range uint64(3000) {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, seed uint64) {
		r := rand.New(rand.NewPCG(seed, 1))
		pick := func(from ...string) string { return from[r.IntN(len(from))] }
		texts := []string{"x", "two words", "it's", `say "hi"`, "[[Ann Bee|Ann]]", "a: b", "#tag", "", " x ", "5", "4.50", "true", "null", "~", "2026-12-25", "caf\u00e9 \U0001f600", "a, b", "-", "- x", "x #y", "x:", "a\\b", "?", "!x", "&x", "*", "%x", "@x", "`x", "---", "...", "x\ny", "\t", "=", "<<", "{x}", "]", "http://example.com/?a=b#c", "|", ">", "\u200b", "\u2028", "'", `"`, "0x1F", "yes", "1:30", "\ufeff"}
		single := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
		quoted := func() (source string, value string) {
			value = pick("x", "it's", "5", "", "a: b", "#x", "[[A, B]]", "caf\u00e9", "a\\b")
			switch r.IntN(4) {
			case 0:
				return single(value), value
			case 1:
				encoded, _ := json.Marshal(value)
				return string(encoded), value
			}
			value = pick("x", "two words", "400", "caf\u00e9 \U0001f600", "2026-12-25", "true", "it's")
			return value, value
		}
		nl := pick("\n", "\n", "\r\n")
		comment := func() string { return pick("", "", "  ", " # note", "\t# \U0001f600 'x") }
		// Without spaces: after a literal, an indented one would become part of that if what
		// is between them is removed. That is refused, see refusedChanges.
		between := func() string { return pick("", "", "", nl, "# line"+nl, "# - x: 'y"+nl) }

		type item struct {
			name, source string
			value        any // string, []any, or nil if only the generator wrote it
			fixed        bool
		}
		var items []item
		for i := range r.IntN(6) {
			name := pick("a", "The name", "caf\u00e9", "Tags") + fmt.Sprint(i)
			it := item{name: name}
			it.source = pick(name, name, single(name)) + ":"
			switch r.IntN(7) {
			case 0: // no value
				it.source += comment() + nl
			case 1, 2:
				source, value := quoted()
				it.source += " " + source + comment() + nl
				it.value = value
			case 3:
				var parts []string
				list := []any{}
				for range r.IntN(4) {
					source, value := quoted()
					parts, list = append(parts, source), append(list, value)
				}
				it.source += " [" + strings.Join(parts, pick(", ", ",", " , ")) + "]" + comment() + nl
				it.value = list
			case 4, 5:
				list, indent := []any{}, pick("", "  ", "    ")
				it.source += comment() + nl
				for range 1 + r.IntN(4) {
					source, value := quoted()
					it.source += pick("", "", nl, "# line"+nl, "  # - x: 'y"+nl) + indent + "- " + source + comment() + nl
					list = append(list, value)
				}
				it.value = list
			default: // these can only be left alone
				it.fixed = true
				it.source += pick(" |"+nl+"  x"+nl+"   y"+nl, nl+"  b: 1"+nl+"  c: [x]"+nl, " >-"+nl+"  x"+nl+nl+"  y"+nl, " {a: 1}"+nl, " x"+nl+"  y"+nl)
			}
			items = append(items, it)
		}

		set, remove := args{}, []string{}
		scalar := func() any {
			switch r.IntN(6) {
			case 0:
				return float64(r.IntN(2000)-1000) / 4
			case 1:
				return r.IntN(2) == 0
			}
			return texts[r.IntN(len(texts))]
		}
		value := func() any {
			if r.IntN(2) == 0 {
				return scalar()
			}
			list := []any{}
			for range r.IntN(5) {
				list = append(list, scalar())
			}
			return list
		}
		for _, it := range items {
			if it.fixed {
				continue
			}
			switch r.IntN(4) {
			case 0:
				set[strings.ToUpper(it.name)] = value()
			case 1:
				remove = append(remove, it.name)
			case 2:
				if list, ok := it.value.([]any); ok { // a small change of a list
					at := r.IntN(len(list) + 1)
					set[it.name] = slices.Concat(list[:at], []any{scalar()}, list[min(at+r.IntN(2), len(list)):])
				}
			}
		}
		for i := range r.IntN(3) {
			set[pick("new", "a: b", "#n", "5", "null", "new name", "[n]", "- n", "'n'")+pick("", "x")+strings.Repeat("!", i)] = value()
		}
		if len(set)+len(remove) == 0 {
			remove = []string{"absent"}
		}

		start, end := pick("", "\ufeff")+"---"+nl, "---"+pick(nl+"body"+nl+"---"+nl+"a0: 1"+nl, nl, "")
		text := ""
		for _, it := range items {
			text += between() + it.source
		}
		text += between()
		before := start + text + end
		change, err := newPropertyChange(set, remove)
		requireNoError(t, err)
		out, err := editProperties([]byte(before), change)
		describe := func() string { return fmt.Sprintf("set %#v remove %q\n%s\n=>\n%s", set, remove, before, out) }
		if err != nil {
			t.Fatalf("%v\n%s", err, describe())
		}
		if _, err := verifyProperties([]byte(before), out, change); err != nil {
			t.Fatalf("%v\n%s", err, describe())
		}

		inner, ok := strings.CutPrefix(string(out), start)
		inner, closed := strings.CutSuffix(inner, end)
		var got yaml.Node
		if err := yaml.Unmarshal([]byte(inner), &got); !ok || !closed || err != nil {
			t.Fatalf("%v\n%s", err, describe())
		}
		var found []string
		values := map[string]any{}
		if len(got.Content) != 0 {
			pairs := got.Content[0].Content
			for i := 0; i < len(pairs); i += 2 {
				found = append(found, pairs[i].Value)
				if pairs[i+1].Kind == yaml.SequenceNode {
					list := []any{}
					for _, node := range pairs[i+1].Content {
						list = append(list, node.Value)
					}
					values[pairs[i].Value] = list
				} else if pairs[i+1].ShortTag() != "!!null" {
					values[pairs[i].Value] = pairs[i+1].Value
				}
			}
		}
		asText := func(name string, value any) any {
			tag := func(value any) any {
				if text, ok := value.(string); ok && (strings.EqualFold(name, "tags") || strings.EqualFold(name, "tag")) {
					return strings.TrimPrefix(text, "#")
				}
				return fmt.Sprint(value)
			}
			list, ok := value.([]any)
			if !ok {
				return tag(value)
			}
			out := []any{}
			for _, value := range list {
				out = append(out, tag(value))
			}
			return out
		}
		var want []string
		for _, it := range items {
			if slices.Contains(remove, it.name) {
				continue
			}
			want = append(want, it.name)
			expected := it.value
			asked, isAsked := set[strings.ToUpper(it.name)]
			if !isAsked {
				asked, isAsked = set[it.name]
			}
			if isAsked {
				expected = asText(it.name, asked)
			} else if !strings.Contains(inner, it.source) {
				t.Fatalf("%s was written again\n%s", it.name, describe())
			}
			if !it.fixed && fmt.Sprintf("%#v", values[it.name]) != fmt.Sprintf("%#v", expected) {
				t.Fatalf("%s is %#v, want %#v\n%s", it.name, values[it.name], expected, describe())
			}
			delete(values, it.name)
		}
		for _, asked := range change.set {
			if value, ok := values[asked.name]; ok {
				want = append(want, asked.name)
				if expected := asText(asked.name, set[asked.name]); fmt.Sprintf("%#v", value) != fmt.Sprintf("%#v", expected) {
					t.Fatalf("%s is %#v, want %#v\n%s", asked.name, value, expected, describe())
				}
			}
		}
		if !slices.Equal(found, want) || len(found) < len(set) {
			t.Fatalf("found %q, want %q\n%s", found, want, describe())
		}
		if strings.Contains(strings.ReplaceAll(string(out), "\r\n", ""), "\n") && nl == "\r\n" {
			t.Fatalf("mixed line ends\n%s", describe())
		}
		if len(remove) == 0 && strings.Count(inner, "# line") != strings.Count(text, "# line") {
			t.Fatalf("a comment is gone\n%s", describe())
		}
		if again, err := editProperties(out, change); err != nil || string(again) != string(out) {
			t.Fatalf("again: %v %s\n%s", err, again, describe())
		}
	})
}

// Whatever a note has in it, a change either has all guarantees or is refused.
func FuzzSetPropertiesOfAnyNote(f *testing.F) {
	for _, tc := range refusedChanges {
		f.Add(tc.before, "a", "x")
	}
	for _, text := range []string{"a: 1\r\n", "a: \"\\\"\" # '\n", "a: '''' \n", "a: [ 'x' , \"]\" ] # ]\n", "a:\n- \n- x\n", "a:\n  -   # c\n", "a:\t1\n", "\"a\" : 1\n", "a: x#y # z\n", "a: [a#b, c]\n", "%a: 1\n", "a: - x\n", "a: 1\n--- \n", "a: 1 #\n#\n"} {
		f.Add(text, "a", "x: y")
		f.Add(text, "B", "[")
	}
	f.Fuzz(func(t *testing.T, text string, name string, value string) {
		note := []byte("---\n" + text + "---\nbody\n")
		if rest, ok := strings.CutPrefix(text, "!"); ok {
			note = []byte(rest)
		}
		for _, in := range []struct {
			set    args
			remove []string
		}{{args{name: value}, nil}, {args{name: []any{value, "y"}}, nil}, {nil, []string{name}}} {
			change, err := newPropertyChange(in.set, in.remove)
			if err != nil {
				return
			}
			out, _, err := change.apply(note)
			if err != nil {
				if out != nil {
					t.Fatalf("%v, but there is a result", err)
				}
				if described := describe(err); described.status == http.StatusInternalServerError && !strings.Contains(described.hint, "left as it was") && !errors.Is(err, errNothingToChange) {
					t.Fatal(err)
				}
				continue
			}
			if _, err := verifyProperties(note, out, change); err != nil {
				t.Fatal(err)
			}
			if _, _, err := change.apply(out); !errors.Is(err, errNothingToChange) {
				t.Fatalf("again: %v\n%q\n%q", err, note, out)
			}
		}
	})
}
