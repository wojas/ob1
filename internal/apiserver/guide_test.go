package apiserver

import (
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// guideBlocks returns the shell examples of the guide. The first one is what every
// script starts with.
func guideBlocks(t *testing.T) []string {
	t.Helper()
	var blocks []string
	for _, match := range regexp.MustCompile("(?s)```sh\n(.*?)```").FindAllStringSubmatch(agentInstructions, -1) {
		blocks = append(blocks, match[1])
	}
	if len(blocks) != 7 {
		t.Fatalf("the guide has %d examples; adapt the tests", len(blocks))
	}
	return blocks
}

// shells returns the shells to test with. sh can be bash.
func shells(t *testing.T) []string {
	t.Helper()
	for _, name := range []string{"curl", "jq"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skip(name + " is required")
		}
	}
	if help, _ := exec.Command("curl", "--help", "all").Output(); !strings.Contains(string(help), "--fail-with-body") {
		t.Skip("curl 7.76 or later is required")
	}
	out := []string{"sh"}
	if _, err := exec.LookPath("dash"); err == nil {
		out = append(out, "dash")
	}
	return out
}

func (h *apiHarness) shell(dir string, name string, args ...string) (string, error) {
	h.t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "OB1_SAFE_NOTES_URL="+h.httpServer.URL, "OB1_SAFE_NOTES_TOKEN="+testAPIToken)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func newGuideHarness(t *testing.T) *apiHarness {
	return newAPIHarness(t, map[string][]byte{
		"projects/My plan.md":   []byte("# Plan\n- [ ] call Ann\n"),
		"projects/Garden.md":    []byte("---\nstatus: done\n---\nTODO (urgent)\n"),
		"projects/old/first.md": []byte("TODO (urgent)\n"),
		"inbox/idea.md":         []byte("idea\n"),
	})
}

func TestExamplesOfTheGuide(t *testing.T) {
	requireRipgrep(t)
	for _, shell := range shells(t) {
		t.Run(shell, func(t *testing.T) {
			h := newGuideHarness(t)
			blocks := guideBlocks(t)
			run := func(script string, want ...string) string {
				t.Helper()
				out, err := h.shell(t.TempDir(), shell, "-c", blocks[0]+script)
				if err != nil {
					t.Fatalf("%v\n%s\n%s", err, script, out)
				}
				for _, part := range want {
					if !strings.Contains(out, part) {
						t.Fatalf("no %q in the output:\n%s", part, out)
					}
				}
				return out
			}
			run(blocks[1], "projects/Garden.md\n", `"text": "- [ ] call Ann"`, "# Plan\n", `"created": true`, `"path": "projects/seeds.md"`)
			// Repeating an append does not add the text twice.
			from := strings.Index(blocks[1], "key=")
			to := strings.Index(blocks[1], "# Create a note")
			run(blocks[1][from:to], `"repeated": true`)

			search := run(blocks[2], "projects/Garden.md", `"matches"`)
			if strings.Contains(search, "old/first.md") {
				t.Fatalf("the glob has no effect: %s", search)
			}
			run(blocks[3], `"path": "projects/Garden.md"`, `"truncated": false`)
			run(blocks[4], `"tags: added [home]"`)
			run(strings.Replace(blocks[5], "# ... change plan.md, then:", "echo done >> plan.md", 1), `"etag"`)
			want := map[string]string{
				"projects/My plan.md":   "# Plan\n- [x] call Ann\ndone\n",
				"projects/Garden.md":    "---\nstatus: done\ntags:\n  - home\n---\nTODO (urgent)\n",
				"projects/old/first.md": "TODO (urgent)\n",
				"projects/seeds.md":     "# Seeds\n\nBuy beans.\n",
				"daily/2026-12-27.md":   "- 14:05 called Ann\n",
				"inbox/idea.md":         "idea\n",
			}
			h.requireContents(want)
			run(blocks[6], `"to": "projects/idea.md"`)
			delete(want, "inbox/idea.md")
			h.requireContents(want)
			if _, there := h.remote.Contents()["inbox/"]; there {
				t.Fatal("the folder is still there")
			}
		})
	}
}

// The merge that the guide describes for a 412.
func TestMergeOfTheGuide(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required")
	}
	const merge = "git merge-file plan.md before.md theirs.md"
	if !strings.Contains(agentInstructions, merge) {
		t.Fatal("the guide has another command for merging")
	}
	shells(t)
	h := newGuideHarness(t)
	blocks := guideBlocks(t)
	edited := strings.Replace(blocks[5], "# ... change plan.md, then:", `
		(echo first; cat before.md) > plan.md
		api -X PUT -H "If-Match: $etag" -d "$(cat before.md)
- by another device
" "$base/notes/$path"
		if api -X PUT -H "If-Match: $etag" --data-binary @plan.md "$base/notes/$path"; then exit 9; fi
		api -D headers -o theirs.md "$base/notes/$path"
		`+strings.Split(blocks[5], "\n")[2]+`
		`+merge, 1)
	if out, err := h.shell(t.TempDir(), "sh", "-c", blocks[0]+edited); err != nil || !strings.Contains(out, "merge your intended change") {
		t.Fatalf("%v\n%s", err, out)
	}
	if body, _ := h.remote.FileBody("projects/My plan.md"); !strings.HasPrefix(string(body), "first\n# Plan") || !strings.Contains(string(body), "- by another device") {
		t.Fatalf("merged: %q", body)
	}
}

func TestARefusedRequestStopsTheScript(t *testing.T) {
	for _, shell := range shells(t) {
		h := newGuideHarness(t)
		setup := guideBlocks(t)[0]
		for _, tc := range []struct{ script, want string }{
			{`api "$base/notes/missing.md"`, "ignore_case=true"},
			{`printf x | api -X PUT --data-binary @- "$base/notes/inbox/idea.md"`, "If-Match"},
			{`printf x | api -X PUT -H "If-Match: old" --data-binary @- "$base/notes/inbox/idea.md"`, "merge"},
			{`false | api -X PUT -H "If-Match: ` + etagOf("idea\n") + `" --data-binary @- "$base/notes/inbox/idea.md"`, "?empty=true"},
			// The error text must not become a note.
			{`api -o x.md "$base/notes/missing.md"; api -X PUT --data-binary @x.md "$base/notes/x.md"`, ""},
		} {
			dir := t.TempDir()
			out, err := h.shell(dir, shell, "-c", setup+tc.script+"\necho reached")
			if err == nil || strings.Contains(out, "reached") || !strings.Contains(out, tc.want) {
				t.Errorf("%s: %s: %v\n%s", shell, tc.script, err, out)
			}
		}
		// A listing shows the error in place of the paths.
		if out, _ := h.shell(t.TempDir(), shell, "-c", setup+`api "$base/list?q=x" | jq -r '.error // .entries[].path'`); !strings.Contains(out, "unknown parameter") {
			t.Errorf("listing: %s", out)
		}
		h.requireContents(map[string]string{
			"projects/My plan.md":   "# Plan\n- [ ] call Ann\n",
			"projects/Garden.md":    "---\nstatus: done\n---\nTODO (urgent)\n",
			"projects/old/first.md": "TODO (urgent)\n",
			"inbox/idea.md":         "idea\n",
		})
	}
}

// Agents see the everyday requests without reading on.
func TestTheGuideStartsWithTheEverydayRequests(t *testing.T) {
	lines := strings.Split(agentInstructions, "\n")
	first := strings.Join(lines[:40], "\n")
	for _, part := range []string{"/list", "/ripgrep", "/notes/", "/edit/", "/append/", "If-None-Match: *", "`503`", "`502`", "hint", "rejected_changes"} {
		if !strings.Contains(first, part) {
			t.Errorf("%s comes too late", part)
		}
	}
	if len(agentInstructions) > 10700 {
		t.Errorf("the guide has %d bytes; agents read it in every session", len(agentInstructions))
	}
}
