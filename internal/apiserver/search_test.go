package apiserver

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wojas/ob1/internal/syncengine"
	"github.com/wojas/ob1/internal/testserver"
)

func (h *apiHarness) rawSearch(params ...string) apiResponse {
	h.t.Helper()
	query := url.Values{}
	for i := 0; i < len(params); i += 2 {
		query.Add(params[i], params[i+1])
	}
	return h.request(http.MethodGet, "/api/ripgrep?"+query.Encode(), nil, testAPIToken)
}

func (h *apiHarness) search(params ...string) SearchResult {
	h.t.Helper()
	resp := h.rawSearch(params...)
	var result SearchResult
	if err := json.Unmarshal([]byte(resp.body), &result); err != nil || resp.status != http.StatusOK {
		h.t.Fatalf("search %q: %d %v\n%s", params, resp.status, err, resp.body)
	}
	return result
}

// paths returns the files with a match, in order, and checks that GET knows them.
func (h *apiHarness) searchPaths(params ...string) string {
	h.t.Helper()
	var paths []string
	for _, match := range h.search(params...).Matches {
		if !slices.Contains(paths, match.Path) {
			paths = append(paths, match.Path)
			if got := h.get(escapePath(match.Path)); got.status != http.StatusOK {
				h.t.Fatalf("GET %s: %d", match.Path, got.status)
			}
		}
	}
	return strings.Join(paths, " ")
}

func newSearchHarness(t *testing.T) *apiHarness {
	requireRipgrep(t)
	return newAPIHarness(t, map[string][]byte{
		"a.md":                     []byte("one\nNeedle here\nthree\nneedles\nfive\n"),
		"UPPER.MD":                 []byte("needle\n"),
		"projects/p.md":            []byte("---\ntags:\n- x\nstatus: done\n---\nneedle\n"),
		"projects/sub/q.md":        []byte("status: done\nneedle (x)\n"),
		"projects/sub/-":           []byte("needle\n"),
		"projects2/r.md":           []byte("needle\n"),
		"board.canvas":             []byte("{\"needle\": 1}\n"),
		"image.png":                []byte("needle\n\x00\x01"),
		"nul.md":                   []byte("\x00needle\n"),
		"latin.md":                 []byte("caf\xe9 needle\n"),
		".obsidian/app.json":       []byte("needle\n"),
		".obsidian/snippets/s.md":  []byte("needle\n"),
		"notes/.trash/t.md":        []byte("needle\n"),
		"--files":                  []byte("needle\n"),
		"-e.md":                    []byte("needle\n"),
		".gitignore":               []byte("*\n"),
		".ignore":                  []byte("*\n"),
		"projects/.rgignore":       []byte("*\n"),
		"spaced name/caf\u00e9.md": []byte("needle\n"),
	})
}

const visibleNotes = "-e.md UPPER.MD a.md latin.md nul.md projects/p.md projects/sub/q.md projects2/r.md spaced name/caf\u00e9.md"

func TestSearchParameters(t *testing.T) {
	h := newSearchHarness(t)
	for _, tc := range []struct {
		params []string
		want   string
	}{
		{[]string{"q", "needle"}, visibleNotes},
		{[]string{"q", "NEEDLE"}, ""},
		{[]string{"q", "NEEDLE", "ignore_case", "true"}, visibleNotes},
		{[]string{"q", "needle", "word", "true", "path", "a.md"}, ""},
		{[]string{"q", "needle (x)"}, ""},
		{[]string{"q", "needle (x)", "fixed", "true"}, "projects/sub/q.md"},
		{[]string{"q", "needle", "path", "projects"}, "projects/p.md projects/sub/q.md"},
		{[]string{"q", "needle", "path", "projects/sub/q.md"}, "projects/sub/q.md"},
		{[]string{"q", "needle", "path", "projects/sub/-", "all", "true"}, "projects/sub/-"},
		{[]string{"q", "needle", "path", "spaced name/cafe\u0301.md"}, "spaced name/caf\u00e9.md"},
		{[]string{"q", "needle", "glob", "projects/**"}, "projects/p.md projects/sub/q.md"},
		{[]string{"q", "needle", "glob", "projects/**", "glob", "a.*"}, "a.md projects/p.md projects/sub/q.md"},
		{[]string{"q", "needle", "glob", "projects/**", "glob", "!**/sub/**"}, "projects/p.md"},
		{[]string{"q", "needle", "glob", "!projects*/**"}, "-e.md UPPER.MD a.md latin.md nul.md spaced name/caf\u00e9.md"},
		// A glob does not turn other files into notes, and does not show hidden ones.
		{[]string{"q", "needle", "glob", "*"}, visibleNotes},
		{[]string{"q", "needle", "glob", "*.canvas"}, ""},
		{[]string{"q", "needle", "glob", "*.canvas", "all", "true"}, "board.canvas"},
		{[]string{"q", "needle", "glob", ".obsidian/**"}, ""},
		{[]string{"q", "needle", "all", "true"}, "--files -e.md UPPER.MD a.md board.canvas latin.md projects/p.md projects/sub/- projects/sub/q.md projects2/r.md spaced name/caf\u00e9.md"},
		{[]string{"q", "needle", "hidden", "true", "glob", "!projects*/**"}, "-e.md .obsidian/snippets/s.md UPPER.MD a.md latin.md notes/.trash/t.md nul.md spaced name/caf\u00e9.md"},
		{[]string{"q", "needle", "hidden", "true", "all", "true", "path", ".obsidian"}, ".obsidian/app.json .obsidian/snippets/s.md"},
		{[]string{"q", "needle", "path", ".obsidian"}, ".obsidian/snippets/s.md"},
		{[]string{"q", "needle", "path", "notes"}, ""},
		{[]string{"q", `\A---\n([^-\n].*\n|-[^-\n].*\n)*status: *done`, "multiline", "true"}, "projects/p.md"},
	} {
		if got := h.searchPaths(tc.params...); got != tc.want {
			t.Errorf("%q:\n got %s\nwant %s", tc.params, got, tc.want)
		}
	}

	if result := h.search("q", "needle", "files_only", "true", "path", "projects", "context", "2"); fmt.Sprint(result.Files) != "[projects/p.md projects/sub/q.md]" || result.Matches != nil || result.Truncated {
		t.Fatalf("files only: %+v", result)
	}
	if resp := h.rawSearch("q", "nothing", "files_only", "true"); !strings.Contains(resp.body, `"files": []`) || strings.Contains(resp.body, "matches") {
		t.Fatalf("no files: %s", resp.body)
	}
	if resp := h.rawSearch("q", "nothing"); !strings.Contains(resp.body, `"matches": []`) || !strings.Contains(resp.body, `"truncated": false`) || strings.Contains(resp.body, "warnings") {
		t.Fatalf("no matches: %s", resp.body)
	}
}

func TestSearchMatches(t *testing.T) {
	h := newSearchHarness(t)
	line := func(n int, column int, text string) RipgrepMatch {
		return RipgrepMatch{Path: "a.md", Line: n, Column: column, Text: text, Context: column == 0}
	}
	for _, tc := range []struct {
		params []string
		want   []RipgrepMatch
	}{
		{[]string{"context", "1"}, []RipgrepMatch{line(1, 0, "one"), line(2, 1, "Needle here"), line(3, 0, "three"), line(4, 1, "needles"), line(5, 0, "five")}},
		{[]string{"context", "0"}, []RipgrepMatch{line(2, 1, "Needle here"), line(4, 1, "needles")}},
		{[]string{"max_count", "1"}, []RipgrepMatch{line(2, 1, "Needle here")}},
		{[]string{"word", "true"}, []RipgrepMatch{line(2, 1, "Needle here")}},
	} {
		got := h.search(append([]string{"q", "needle", "ignore_case", "true", "path", "a.md"}, tc.params...)...)
		if fmt.Sprint(got.Matches) != fmt.Sprint(tc.want) {
			t.Errorf("%v: %+v", tc.params, got.Matches)
		}
	}
	if resp := h.rawSearch("q", "needle", "path", "a.md", "context", "1"); !strings.Contains(resp.body, `"context": true`) {
		t.Fatalf("context is not marked: %s", resp.body)
	}
	got := h.search("q", "here\nthree", "multiline", "true").Matches
	if len(got) != 1 || got[0].Line != 2 || got[0].EndLine != 3 || got[0].Column != 8 || got[0].Text != "Needle here\nthree" {
		t.Fatalf("multiline: %+v", got)
	}
	resp := h.rawSearch("q", "needle", "path", "latin.md")
	if !strings.Contains(resp.body, base64.StdEncoding.EncodeToString([]byte("caf\xe9 needle"))) || !strings.Contains(resp.body, "caf\ufffd needle") {
		t.Fatalf("not UTF-8: %s", resp.body)
	}
}

func TestSearchRefusals(t *testing.T) {
	h := newSearchHarness(t)
	for _, tc := range []struct {
		params []string
		status int
		want   string
	}{
		{[]string{}, 400, "q is required"},
		{[]string{"q", "("}, 400, "unclosed group"},
		{[]string{"q", "(?=a)"}, 400, "look-around"},
		{[]string{"q", "a\nb"}, 400, "multiline=true"},
		{[]string{"q", "a", "glob", "a{"}, 400, "error parsing glob"},
		{[]string{"q", "a", "glob", ""}, 400, "invalid glob"},
		{[]string{"q", "a", "glob", "!"}, 400, "invalid glob"},
		{[]string{"q", "a", "glob", "a\n--pre=x"}, 400, "invalid glob"},
		{[]string{"q", "a\x00b"}, 400, "NUL"},
		{[]string{"q", "a", "q", "b"}, 400, "more than once"},
		{[]string{"q", "a", "pre", "sh"}, 400, "unknown parameter"},
		{[]string{"q", "a", "--pre", "sh"}, 400, "unknown parameter"},
		{[]string{"q", "a", "all", "maybe"}, 400, "must be true or false"},
		{[]string{"q", "a", "context", "6"}, 400, "0 and 5"},
		{[]string{"q", "a", "max_count", "0"}, 400, "1 and 1000"},
		{[]string{"q", "a", "path", "../x"}, 400, "invalid path"},
		{[]string{"q", "a", "path", ".OB1"}, 400, ".ob1"},
		{[]string{"q", "a", "path", "missing"}, 404, "path does not exist"},
		{[]string{"q", "a", "path", "--files/x"}, 404, "path does not exist"},
	} {
		resp := h.rawSearch(tc.params...)
		if resp.status != tc.status || !strings.Contains(resp.body, tc.want) || !strings.Contains(resp.body, "hint") {
			t.Errorf("%q: %d %s", tc.params, resp.status, resp.body)
		}
	}
	// What looks like a flag is only data.
	marker := filepath.Join(t.TempDir(), "ran")
	script := filepath.Join(t.TempDir(), "pre")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(config, []byte("--pre="+script+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RIPGREP_CONFIG_PATH", config)
	for _, params := range [][]string{
		{"q", "--pre=" + script}, {"q", "needle", "glob", "--pre=" + script}, {"q", "-e", "path", "-e.md"},
		{"q", "needle", "path", "--files", "all", "true"}, {"q", "--", "glob", "--"},
	} {
		h.search(params...)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("a program was run")
	}
}

// Only files of the vault may show up, under their exact paths, whatever else is
// in the mirror.
func TestSearchShowsOnlyTheVault(t *testing.T) {
	requireRipgrep(t)
	for _, visible := range []bool{false, true} {
		t.Run(fmt.Sprintf("visible=%v", visible), func(t *testing.T) {
			h := newAPIHarness(t, map[string][]byte{"dir/a.md": []byte("needle"), "b.md": []byte("needle"), "c/d.md": []byte("needle")})
			h.stop()
			h.root = t.TempDir()
			dir := filepath.Join(t.TempDir(), "mirror")
			h.configure = func(cfg *syncengine.Config) {
				if visible {
					cfg.MirrorDir = dir
				}
				cfg.ProbeNames = func(*os.Root) (syncengine.NameRules, error) { return syncengine.NameRules{FoldsCase: true}, nil }
			}
			if err := h.start(); err != nil {
				t.Fatal(err)
			}
			dir = h.manager.CacheFilesDir()
			makeWritable(dir)
			for _, name := range []string{".ob1-tmp-0123456789abcdef", ".ob1/x.md", "dir/.ob1/x.md", "foreign.md", "dir/foreign.md"} {
				name = filepath.Join(dir, name)
				if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(name, []byte("needle"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			// The folder can keep an old name on disk.
			if err := os.Rename(filepath.Join(dir, "c"), filepath.Join(dir, "C")); err != nil {
				t.Fatal(err)
			}
			for _, params := range [][]string{{}, {"hidden", "true", "all", "true"}, {"glob", "*", "hidden", "true", "all", "true"}, {"glob", ".ob1/**", "glob", "**/*.md", "hidden", "true", "all", "true"}} {
				if got := h.searchPaths(append([]string{"q", "needle"}, params...)...); got != "c/d.md b.md dir/a.md" && got != "b.md c/d.md dir/a.md" {
					t.Fatalf("%q: %s", params, got)
				}
			}

			// A symbolic link in place of a folder is not followed.
			outside := t.TempDir()
			if err := os.WriteFile(filepath.Join(outside, "a.md"), []byte("needle outside"), 0o600); err != nil {
				t.Fatal(err)
			}
			makeWritable(dir)
			if err := os.RemoveAll(filepath.Join(dir, "dir")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(dir, "dir")); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{"", "dir", "dir/a.md"} {
				if got := h.rawSearch("q", "outside", "path", path); strings.Contains(got.body, "needle outside") {
					t.Fatalf("path %q: %s", path, got.body)
				}
			}
		})
	}
}

func TestSearchLimits(t *testing.T) {
	requireRipgrep(t)
	h := newAPIHarness(t, map[string][]byte{
		"a.md": []byte(strings.Repeat("needle\n", maxMatches-1)),
		"b.md": []byte(strings.Repeat("needle\n", 5)),
		"c.md": []byte("needle " + strings.Repeat("\u00e9", maxLineBytes)),
	})
	for _, n := range []string{"", "7"} {
		params, want := []string{"q", "needle", "context", "1"}, defaultLimit
		if n != "" {
			params, want = append(params, "limit", n), 7
		}
		found, result := 0, h.search(params...)
		for _, match := range result.Matches {
			if !match.Context {
				found++
			}
		}
		if found != want || !result.Truncated || !strings.Contains(result.Hint, "Narrow") || !strings.Contains(result.Hint, "limit=N") {
			t.Fatalf("limit %q: %d matches, truncated=%v, hint %q", n, found, result.Truncated, result.Hint)
		}
	}
	// Exactly as many as there are is not truncated.
	if result := h.search("q", "needle", "path", "b.md", "limit", "5"); len(result.Matches) != 5 || result.Truncated || result.Hint != "" {
		t.Fatalf("%+v", result)
	}
	if result := h.search("q", "needle", "files_only", "true", "limit", "2"); len(result.Files) != 2 || !result.Truncated || result.Hint == "" {
		t.Fatalf("%+v", result)
	}
	for _, n := range []string{"0", "1001", "x"} {
		h.rawSearch("q", "needle", "limit", n).require(t, http.StatusBadRequest, "1 through 1000")
	}
	result := h.search("q", "needle", "limit", "1000")
	if len(result.Matches) != maxMatches || !result.Truncated || result.Matches[maxMatches-1].Path != "b.md" {
		t.Fatalf("%d matches, truncated=%v", len(result.Matches), result.Truncated)
	}
	if result = h.search("q", "needle", "max_count", "1"); len(result.Matches) != 3 || result.Truncated {
		t.Fatalf("%d matches, truncated=%v", len(result.Matches), result.Truncated)
	}
	if long := result.Matches[2]; !long.Cut || len(long.Text) > maxLineBytes || len(long.Text) < maxLineBytes-2 || len(long.Base64) != 0 || strings.ContainsRune(long.Text, '\ufffd') {
		t.Fatalf("long line: cut=%v, %d bytes, %d bytes of base64", long.Cut, len(long.Text), len(long.Base64))
	}
	if result = h.search("q", "needle", "files_only", "true"); len(result.Files) != 3 || result.Truncated {
		t.Fatalf("%+v", result)
	}

	h.manager.searchTimeout = time.Nanosecond
	if result = h.search("q", "needle"); !result.Truncated || len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "stopped") {
		t.Fatalf("after the timeout: %+v", result)
	}
}

func TestSearchWarnings(t *testing.T) {
	requireRipgrep(t)
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("needle"), "b.md": []byte("needle")})
	h.stop()
	h.configure = func(cfg *syncengine.Config) {
		cfg.ProbeNames = func(*os.Root) (syncengine.NameRules, error) { return syncengine.NameRules{FoldsCase: true}, nil }
	}
	if err := h.start(); err != nil {
		t.Fatal(err)
	}
	if got := h.search("q", "needle"); len(got.Warnings) != 0 {
		t.Fatalf("%+v", got)
	}
	h.remote.SetHook(faultOn("pull", "gone.md", testserver.Fault{Reply: `{"err":"boom"}`}))
	for _, path := range []string{"A.md", "gone.md"} {
		if err := h.remote.SetFileBody(path, []byte("needle")); err != nil {
			t.Fatal(err)
		}
	}
	h.sync()
	got := h.search("q", "needle")
	if len(got.Warnings) != 2 || !strings.Contains(got.Warnings[0], "a.md") || !strings.Contains(got.Warnings[1], "gone.md") || len(got.Matches) != 2 {
		t.Fatalf("%+v", got)
	}
	if got = h.search("q", "needle", "path", "b.md"); len(got.Warnings) != 0 {
		t.Fatalf("warnings about other files: %+v", got)
	}

	if os.Getuid() != 0 {
		if err := os.Chmod(h.mirrorPath("b.md"), 0); err != nil {
			t.Fatal(err)
		}
		got = h.search("q", "needle", "glob", "!gone.md")
		if len(got.Matches) != 1 || !slices.ContainsFunc(got.Warnings, func(text string) bool { return strings.HasPrefix(text, "b.md: ") }) {
			t.Fatalf("with an unreadable file: %+v", got)
		}
	}
}

// Nothing else than the search itself shows between two scans that files are gone.
func TestSearchForRemovedFiles(t *testing.T) {
	requireRipgrep(t)
	files := map[string][]byte{"a.md": []byte("needle"), "b.md": []byte("needle"), "dir/c.md": []byte("needle"), "dir/d.txt": []byte("needle"), "dir2/e.md": []byte("needle")}
	for _, tc := range []struct {
		remove  string
		params  []string
		status  int
		paths   string // of the matches
		warning string // empty for none
	}{
		{"a.md", []string{"path", "a.md"}, http.StatusServiceUnavailable, "", ""},
		{"dir", []string{"path", "dir"}, http.StatusServiceUnavailable, "", ""},
		{"dir", []string{"path", "dir/c.md"}, http.StatusServiceUnavailable, "", ""},
		{"a.md", nil, http.StatusOK, "b.md dir/c.md dir2/e.md", "a.md"},
		{"dir", nil, http.StatusOK, "a.md b.md dir2/e.md", "dir/c.md"},
		{"dir/c.md", []string{"path", "dir"}, http.StatusOK, "", "dir/c.md"},
		{"dir/d.txt", []string{"path", "dir"}, http.StatusOK, "dir/c.md", ""}, // it would not be searched
		{"a.md", []string{"path", "dir"}, http.StatusOK, "dir/c.md", ""},
	} {
		h := newAPIHarness(t, files)
		searched := make(chan struct{}) // the files are restored after that
		h.remote.SetHook(func(ev testserver.Event) (fault testserver.Fault) {
			if ev.Op == "pull" {
				fault.Before = func() { <-searched }
			}
			return fault
		})
		makeWritable(h.mirrorPath(""))
		requireNoError(t, os.RemoveAll(h.mirrorPath(tc.remove)))
		params := append([]string{"q", "needle"}, tc.params...)
		resp := h.rawSearch(params...)
		close(searched)
		var result SearchResult
		requireNoError(t, json.Unmarshal([]byte(resp.body), &result))
		var paths []string
		for _, match := range result.Matches {
			paths = append(paths, match.Path)
		}
		if warnings := strings.Join(result.Warnings, "|"); resp.status != tc.status || strings.Join(paths, " ") != tc.paths || (tc.warning == "") != (warnings == "") || !strings.HasSuffix(warnings, tc.warning) {
			t.Fatalf("%s removed, search %q: %d %s", tc.remove, params, resp.status, resp.body)
		}
		if tc.status != http.StatusOK && (resp.header.Get("Retry-After") == "" || !strings.Contains(resp.body, `"hint"`)) {
			t.Fatalf("%v %s", resp.header, resp.body)
		}
		if tc.status == http.StatusOK && tc.warning == "" {
			continue
		}
		// The next scan is only due in minutes.
		waitFor(t, testTimeout, func() bool {
			resp := h.rawSearch("q", "needle")
			return resp.status == http.StatusOK && strings.Count(resp.body, `"path"`) == 4 && !strings.Contains(resp.body, "warnings")
		})
	}
}

func TestSearchWithoutRipgrep(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("needle")})
	t.Setenv("PATH", t.TempDir())
	if resp := h.rawSearch("q", "needle"); resp.status != http.StatusServiceUnavailable || !strings.Contains(resp.body, "operator") {
		t.Fatalf("%d %s", resp.status, resp.body)
	}
	if report := h.status(); report.Search.Available || report.Search.Error == "" {
		t.Fatalf("status %+v", report.Search)
	}
	requireNoError(t, os.WriteFile(filepath.Join(os.Getenv("PATH"), "rg"), []byte("#!/bin/sh\necho 'broken' >&2; exit 2\n"), 0o700))
	if report := h.status(); !report.Search.Available {
		t.Fatalf("status %+v", report.Search)
	}
	if resp := h.rawSearch("q", "needle"); resp.status != http.StatusInternalServerError || !strings.Contains(resp.body, "broken") {
		t.Fatalf("%d %s", resp.status, resp.body)
	}
}
