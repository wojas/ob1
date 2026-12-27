package syncengine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wojas/ob1/internal/testserver"
	"github.com/wojas/ob1/internal/vaultcrypto"
)

func (h *harness) rename(from string, to string) RenameResult {
	h.t.Helper()
	result, err := h.engine.Rename(h.ctx, from, to, false, anything)
	if err != nil {
		h.t.Fatalf("rename %q to %q: %v", from, to, err)
	}
	return result
}

func TestRename(t *testing.T) {
	big := strings.Repeat("big", 1<<20) // two pieces
	for _, echo := range []bool{true, false} {
		for _, needsBody := range []bool{true, false} {
			t.Run(fmt.Sprintf("echo=%v, needsBody=%v", echo, needsBody), func(t *testing.T) {
				h := newHarness(t, map[string]string{"a.md": "text", "big.md": big, "empty.md": "", "dir/x.md": "x"}, nil)
				h.takeChanges(Change{Path: "a.md", Source: SourceSync}, Change{Path: "big.md", Source: SourceSync}, Change{Path: "dir/x.md", Source: SourceSync}, Change{Path: "empty.md", Source: SourceSync})
				h.server.SetEcho(echo)
				h.server.SetRenameNeedsBody(needsBody)
				for _, tc := range []struct{ from, to, body string }{
					{"a.md", "b.md", "text"}, {"big.md", "new/deep/big.md", big}, {"empty.md", "dir/empty.md", ""}, {"dir/x.md", "x.md", "x"},
				} {
					pulls := h.countOps("pull")
					result := h.rename(tc.from, tc.to)
					if result.From != tc.from || result.Path != tc.to || result.Hash != vaultcrypto.PlaintextHash([]byte(tc.body)) || result.Resumed || result.MirrorPending {
						t.Fatalf("%+v", result)
					}
					if _, err := h.engine.Read(tc.from); !errors.Is(err, os.ErrNotExist) || h.read(tc.to) != tc.body {
						t.Fatalf("mirror after the rename of %s: %v", tc.from, err)
					}
					if _, exists := h.server.Contents()[tc.from]; exists || h.server.RelatedPath(tc.to) != tc.from {
						t.Fatalf("%s exists=%v, relatedpath %q", tc.from, exists, h.server.RelatedPath(tc.to))
					}
					h.requireRemote(tc.to, tc.body)
					h.takeChanges(Change{Path: tc.from, Deleted: true, Source: SourceAPI}, Change{Path: tc.to, Source: SourceAPI})
					if pulls() != 0 {
						t.Fatalf("%d downloads", pulls())
					}
				}
				h.sync()
				h.requireEqual()
				h.requireConnections(1)
				h.restart()
				h.requireEqual()
			})
		}
	}
}

func TestRenameRefused(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "a", "b.md": "b", "dir/x.md": "x", "Other.md": "o"}, nil)
	sent := h.countOps("push")
	for _, tc := range []struct {
		from, to string
		check    Check
		want     error
	}{
		{"a.md", "b.md", anything, ErrTargetExists},
		{"a.md", "dir", anything, ErrTargetExists},
		{"dir", "dir2", anything, ErrIsFolder},
		{"a.md", "a.md", anything, ErrSamePath},
		{"missing.md", "c.md", anything, os.ErrNotExist},
		{"missing.md", "b.md", ifHash("a"), os.ErrNotExist},
		{"a.md", "c.md", ifHash("old"), errStale},
		{"a.md", ".ob1/c.md", anything, ErrPathState},
	} {
		if _, err := h.engine.Rename(h.ctx, tc.from, tc.to, false, tc.check); !errors.Is(err, tc.want) {
			t.Fatalf("%s to %s: %v, want %v", tc.from, tc.to, err, tc.want)
		}
	}
	var other *OtherNameError
	for _, paths := range [][2]string{{"A.md", "c.md"}, {"a.md", "other.md"}} {
		if _, err := h.engine.Rename(h.ctx, paths[0], paths[1], false, anything); !errors.As(err, &other) {
			t.Fatalf("%v: %v", paths, err)
		}
	}
	var parent *ParentIsFileError
	if _, err := h.engine.Rename(h.ctx, "a.md", "b.md/c.md", false, anything); !errors.As(err, &parent) {
		t.Fatalf("below a file: %v", err)
	}
	if sent() != 0 {
		t.Fatal("something was sent")
	}
	h.requireEqual()
}

func TestRenameInLetterCaseOrUnicodeForm(t *testing.T) {
	folding := func(*os.Root) (NameRules, error) { return NameRules{FoldsCase: true, FoldsUnicode: true}, nil }
	const nfc, nfd = "caf\u00e9.md", "cafe\u0301.md"
	for name, probe := range map[string]func(*os.Root) (NameRules, error){"native": nil, "folding": folding} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, map[string]string{"Note.md": "note", "lower.md": "low", nfd: "coffee", "Dir/a.md": "a"}, func(cfg *Config) { cfg.ProbeNames = probe })
			for _, paths := range [][2]string{{"Note.md", "note.md"}, {"lower.md", "Lower.md"}, {nfd, nfc}, {"Dir/a.md", "dir/a.md"}} {
				body := h.read(paths[0])
				h.rename(paths[0], paths[1])
				if h.read(paths[1]) != body {
					t.Fatalf("%q has the wrong contents", paths[1])
				}
				if !strings.Contains(paths[1], "/") {
					// The exact name on disk.
					entries, err := os.ReadDir(h.engine.FilesDir())
					if err != nil {
						t.Fatal(err)
					}
					found := false
					for _, entry := range entries {
						found = found || entry.Name() == paths[1]
					}
					if !found {
						t.Fatalf("%q is not on disk: %v", paths[1], entries)
					}
				}
				h.sync()
				h.requireEqual()
				// Again: it is complete.
				if again := h.rename(paths[0], paths[1]); !again.Resumed || again.Path != paths[1] {
					t.Fatalf("%+v", again)
				}
			}
			if status := h.engine.Status(); status.Collisions.Count != 0 {
				t.Fatalf("collisions: %+v", status.Collisions)
			}
			if _, err := h.engine.Rename(h.ctx, nfc, nfd, false, anything); !errors.Is(err, ErrSamePath) {
				t.Fatalf("to the decomposed form: %v", err)
			}
			h.restart()
			h.requireEqual()
		})
	}
}

// Whatever happens after the first of the two changes, the same call completes
// the rename, and until then the error says what exists.
func TestInterruptedRename(t *testing.T) {
	first := func(ev testserver.Event) bool { return ev.Op == "push" && ev.Path == "b.md" }
	second := func(ev testserver.Event) bool { return ev.Op == "push" && ev.Path == "a.md" }
	for _, tc := range []struct {
		name     string
		at       func(testserver.Event) bool
		fault    testserver.Fault
		from, to Existence // empty if nothing was changed
		unknown  bool
	}{
		{"first refused", first, testserver.Fault{Reply: `{"err":"boom"}`}, "", "", false},
		{"first lost", first, testserver.Fault{Drop: true}, Exists, ExistsUnknown, true},
		{"reply to the first lost", first, testserver.Fault{LoseReply: true}, Exists, ExistsUnknown, true},
		{"second refused", second, testserver.Fault{Reply: `{"res":"ok","error":"boom"}`}, Exists, Exists, false},
		{"second lost", second, testserver.Fault{Drop: true}, ExistsUnknown, Exists, true},
		{"reply to the second lost", second, testserver.Fault{LoseReply: true}, ExistsUnknown, Exists, true},
	} {
		for _, echo := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, echo=%v", tc.name, echo), func(t *testing.T) {
				h := newHarness(t, map[string]string{"a.md": "text"}, nil)
				h.server.SetEcho(echo)
				h.server.SetHook(func(ev testserver.Event) testserver.Fault {
					if tc.at(ev) {
						return tc.fault
					}
					return testserver.Fault{}
				})
				_, err := h.engine.Rename(h.ctx, "a.md", "b.md", false, ifHash("text"))
				var partial *RenameError
				var unknown *UnknownOutcomeError
				if err == nil || errors.As(err, &partial) != (tc.from != "") || errors.As(err, &unknown) != tc.unknown {
					t.Fatalf("rename: %v", err)
				}
				if partial != nil && (partial.From != "a.md" || partial.To != "b.md" || partial.FromExists != tc.from || partial.ToExists != tc.to) {
					t.Fatalf("rename: %+v", partial)
				}
				if contents := h.server.Contents(); contents["a.md"] != "text" && contents["b.md"] != "text" {
					t.Fatalf("the text is gone: %v", contents)
				}
				h.server.SetHook(nil)
				h.eventually("the same call completes it", func() bool {
					_, err = h.engine.Rename(h.ctx, "a.md", "b.md", false, ifHash("text"))
					var notReady *NotReadyError
					return !errors.As(err, &notReady)
				})
				if err != nil {
					t.Fatalf("again: %v", err)
				}
				h.sync()
				h.requireEqual()
				if contents := h.server.Contents(); len(contents) != 1 || contents["b.md"] != "text" {
					t.Fatalf("the server has %v", contents)
				}
			})
		}
	}
}

// Two notes with the same contents are nothing unusual: empty ones, or copies of a
// template.
func TestRenameOntoANoteWithTheSameContents(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "", "b.md": "", "c.md": "x"}, nil)
	pushes := h.countOps("push")
	for range 2 {
		if _, err := h.engine.Rename(h.ctx, "a.md", "b.md", false, anything); !errors.Is(err, ErrTargetSame) {
			t.Fatalf("rename: %v", err)
		}
	}
	if _, err := h.engine.Rename(h.ctx, "a.md", "c.md", true, anything); !errors.Is(err, ErrTargetExists) {
		t.Fatalf("resume with other contents: %v", err)
	}
	if pushes() != 0 {
		t.Fatal("something was sent")
	}
	if result, err := h.engine.Rename(h.ctx, "a.md", "b.md", true, anything); err != nil || !result.Resumed {
		t.Fatalf("resume: %+v, %v", result, err)
	}
	// What was interrupted is forgotten when it is complete.
	h.server.SetHook(on("push", "c.md", testserver.Fault{Reply: `{"res":"ok","error":"boom"}`}))
	if _, err := h.engine.Rename(h.ctx, "c.md", "d.md", false, anything); err == nil {
		t.Fatal("the deletion was not refused")
	}
	h.server.SetHook(nil)
	if result := h.rename("c.md", "d.md"); !result.Resumed {
		t.Fatalf("%+v", result)
	}
	h.setRemote("c.md", "x")
	h.sync()
	if _, err := h.engine.Rename(h.ctx, "c.md", "d.md", false, anything); !errors.Is(err, ErrTargetSame) {
		t.Fatalf("rename of a new note: %v", err)
	}
	h.sync()
	h.requireEqual()
	if got := brief(h.server.Contents()); got != `"b.md": "", "c.md": "x", "d.md": "x"` {
		t.Fatalf("the server has %s", got)
	}
}

// A target with the same contents is no proof of a rename. Only what the engine has done
// itself is, or what the caller says.
func TestRenameWithoutASource(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "text", "b.md": "text", "c.md": "other"}, nil)
	sent := h.countOps("push")
	refused := func(from string, to string) {
		t.Helper()
		result, err := h.engine.Rename(h.ctx, from, to, false, ifHash("text"))
		if !errors.Is(err, ErrSourceGone) || !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("rename: %+v, %v", result, err)
		}
	}
	_ = h.server.DeleteFile("a.md")
	h.sync()
	refused("a.md", "b.md")
	refused("never.md", "b.md")
	if _, err := h.engine.Rename(h.ctx, "a.md", "c.md", true, ifHash("text")); !errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrSourceGone) {
		t.Fatalf("resume with other contents: %v", err)
	}
	if result, err := h.engine.Rename(h.ctx, "a.md", "b.md", true, ifHash("text")); err != nil || !result.Resumed {
		t.Fatalf("resume: %+v, %v", result, err)
	}
	if sent() != 0 {
		t.Fatal("something was sent")
	}

	// A completed one can be repeated, until there was another source.
	h.rename("b.md", "d.md")
	if again := h.rename("b.md", "d.md"); !again.Resumed {
		t.Fatalf("%+v", again)
	}
	h.setRemote("b.md", "text")
	h.sync()
	_ = h.server.DeleteFile("b.md")
	h.sync()
	refused("b.md", "d.md")
	h.requireEqual()
}

func TestInterruptedRenameAfterARestart(t *testing.T) {
	for _, tc := range []struct {
		fault testserver.Fault
		left  int
	}{{testserver.Fault{Drop: true}, 2}, {testserver.Fault{LoseReply: true}, 1}} {
		h := newHarness(t, map[string]string{"a.md": "text"}, nil)
		h.server.SetHook(on("push", "a.md", tc.fault))
		if _, err := h.engine.Rename(h.ctx, "a.md", "b.md", false, ifHash("text")); err == nil {
			t.Fatal("the rename was not interrupted")
		}
		h.server.SetHook(nil)
		if got := h.server.Contents(); len(got) != tc.left {
			t.Fatalf("the server has %v", got)
		}
		h.restart()
		if result, err := h.engine.Rename(h.ctx, "a.md", "b.md", false, ifHash("text")); err != nil || !result.Resumed {
			t.Fatalf("again: %+v, %v", result, err)
		}
		h.sync()
		h.requireEqual()
		if got := h.server.Contents(); len(got) != 1 || got["b.md"] != "text" {
			t.Fatalf("the server has %v", got)
		}
	}
}

// Another device can change both files between the two changes of a rename.
func TestRemoteEditDuringARename(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(h *harness)
		want   error // nil if the rename succeeds
		to     Existence
		left   map[string]string
	}{
		{"of the source", func(h *harness) { h.setRemote("a.md", "theirs") }, errStale, Exists, map[string]string{"a.md": "theirs", "b.md": "text"}},
		{"of the target", func(h *harness) { h.setRemote("b.md", "theirs") }, ErrTargetExists, Exists, map[string]string{"a.md": "text", "b.md": "theirs"}},
		{"deletes the target", func(h *harness) { _ = h.server.DeleteFile("b.md") }, &ContendedError{}, Missing, map[string]string{"a.md": "text"}},
		// This is also what it looks like if the server treats relatedpath as a move.
		{"deletes the source", func(h *harness) { _ = h.server.DeleteFile("a.md") }, nil, "", map[string]string{"b.md": "text"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, map[string]string{"a.md": "text"}, nil)
			var mu sync.Mutex
			pushed := false
			h.server.SetHook(func(ev testserver.Event) testserver.Fault {
				mu.Lock()
				defer mu.Unlock()
				pushed = pushed || ev.Op == "push"
				if ev.Op == "ping" && pushed {
					pushed = false
					return testserver.Fault{Before: func() { tc.change(h) }}
				}
				return testserver.Fault{}
			})
			result, err := h.engine.Rename(h.ctx, "a.md", "b.md", false, ifHash("text"))
			var partial *RenameError
			var contended, wantContended *ContendedError
			switch {
			case tc.want == nil:
				if err != nil || result.Resumed {
					t.Fatalf("rename: %+v, %v", result, err)
				}
			case !errors.As(err, &partial) || partial.FromExists != Exists || partial.ToExists != tc.to:
				t.Fatalf("rename: %v", err)
			case errors.As(tc.want, &wantContended):
				if !errors.As(err, &contended) {
					t.Fatalf("rename: %v", err)
				}
			case !errors.Is(err, tc.want):
				t.Fatalf("rename: %v", err)
			}
			h.sync()
			h.requireEqual()
			if got := h.server.Contents(); brief(got) != brief(tc.left) {
				t.Fatalf("the server has %v", got)
			}
		})
	}
}

func TestRenameWhenTheMirrorIsBehind(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "one"}, func(cfg *Config) { cfg.FileRetryMin, cfg.FileRetryMax = time.Hour, time.Hour })
	h.server.SetHook(on("pull", "a.md", testserver.Fault{Reply: `{"err":"boom"}`}))
	h.setRemote("a.md", "two")
	h.sync()
	h.server.SetHook(nil)
	if _, err := h.engine.Rename(h.ctx, "a.md", "b.md", false, ifHash("one")); !errors.Is(err, errStale) {
		t.Fatalf("with the old version: %v", err)
	}
	h.rename("a.md", "b.md")
	h.requireRemote("b.md", "two")
	h.sync()
	h.requireEqual()
	if _, err := os.Stat(filepath.Join(h.engine.FilesDir(), "a.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a.md: %v", err)
	}
}
