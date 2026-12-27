package syncengine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wojas/ob1/internal/testserver"
	"github.com/wojas/ob1/internal/vaultcrypto"
)

func (h *harness) append(path string, text string, opts AppendOptions) AppendResult {
	h.t.Helper()
	result, err := h.engine.Append(h.ctx, path, []byte(text), opts, anything)
	if err != nil {
		h.t.Fatalf("append to %s: %v", path, err)
	}
	return result
}

func (h *harness) requireRemote(path string, want string) {
	h.t.Helper()
	if got, exists := h.server.Contents()[path]; !exists || got != want {
		h.t.Fatalf("the server has %.100q in %s, want %.100q", got, path, want)
	}
}

func TestAppend(t *testing.T) {
	h := newHarness(t, map[string]string{"line.md": "a\n", "noline.md": "a", "empty.md": "", "bin.md": "\xff\xfe\x00", "dir/x.md": "x"}, nil)
	for _, tc := range []struct {
		path    string
		opts    AppendOptions
		want    string
		created bool
	}{
		{"line.md", AppendOptions{}, "a\nb", false},
		{"noline.md", AppendOptions{}, "a\nb", false},
		{"noline.md", AppendOptions{NoNewline: true}, "a\nbb", false},
		{"empty.md", AppendOptions{MustExist: true}, "b", false},
		{"new/deep/n.md", AppendOptions{}, "b", true},
	} {
		result := h.append(tc.path, "b", tc.opts)
		if result.Path != tc.path || result.Hash != vaultcrypto.PlaintextHash([]byte(tc.want)) || result.Size != int64(len(tc.want)) || result.Created != tc.created || result.MirrorPending || result.Repeated {
			t.Fatalf("%s: %+v", tc.path, result)
		}
		h.requireRemote(tc.path, tc.want)
		if got := h.read(tc.path); got != tc.want {
			t.Fatalf("%s is %q in the mirror", tc.path, got)
		}
	}
	for _, tc := range []struct {
		path string
		opts AppendOptions
		want error
	}{
		{"missing.md", AppendOptions{MustExist: true}, os.ErrNotExist},
		{"bin.md", AppendOptions{}, ErrNotText},
		{"dir", AppendOptions{}, ErrIsFolder},
	} {
		if _, err := h.engine.Append(h.ctx, tc.path, []byte("b"), tc.opts, anything); !errors.Is(err, tc.want) {
			t.Fatalf("%s: %v", tc.path, err)
		}
	}
	var other *OtherNameError
	if _, err := h.engine.Append(h.ctx, "LINE.md", []byte("b"), AppendOptions{}, anything); !errors.As(err, &other) {
		t.Fatalf("other letter case: %v", err)
	}
	if _, err := h.engine.Append(h.ctx, "line.md", []byte("b"), AppendOptions{}, ifHash("old")); !errors.Is(err, errStale) {
		t.Fatalf("stale check: %v", err)
	}
	h.requireEqual()
	h.requireConnections(1)
}

// The text goes after what the server has, not after what the mirror has.
func TestAppendWhenTheMirrorIsBehind(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "one"}, func(cfg *Config) { cfg.FileRetryMin, cfg.FileRetryMax = time.Hour, time.Hour })
	h.server.SetHook(on("pull", "a.md", testserver.Fault{Reply: `{"err":"boom"}`}))
	h.setRemote("a.md", "two")
	h.sync()
	if h.read("a.md") != "one" {
		t.Fatal("the mirror is not behind")
	}
	var missing *NotMirroredError
	if _, err := h.engine.Append(h.ctx, "a.md", []byte("x"), AppendOptions{}, anything); !errors.As(err, &missing) || !strings.Contains(missing.Problem, "boom") {
		t.Fatalf("append without the current body: %v", err)
	}
	h.requireRemote("a.md", "two")

	// A client that repeats that at once does not make the server do so too.
	pulls := h.server.Traffic().Pulls
	for range 20 {
		if _, err := h.engine.Append(h.ctx, "a.md", []byte("x"), AppendOptions{}, anything); !errors.As(err, &missing) || time.Until(missing.RetryAt) < 50*time.Minute {
			t.Fatalf("append without the current body: %v", err)
		}
	}
	if got := h.server.Traffic().Pulls; got != pulls {
		t.Fatalf("%d more downloads", got-pulls)
	}

	h.server.SetHook(nil)
	h.engine.mu.Lock()
	h.engine.state.entries["a.md"].askAgain = time.Now() // as if the time had passed
	h.engine.mu.Unlock()
	h.append("a.md", "x", AppendOptions{})
	h.requireRemote("a.md", "two\nx")
	h.sync()
	h.requireEqual()
}

func TestAppendWhileOthersWrite(t *testing.T) {
	big := strings.Repeat("x", 5<<20)
	for _, tc := range []struct {
		name, op, path, before, text string
		chunk                        int
	}{
		{"before the check", "ping", "", "old", "mine", 0},
		{"during the upload", "chunk", "a.md", "old", big, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, map[string]string{"a.md": tc.before}, nil)
			n := 0
			var mu sync.Mutex
			h.server.SetHook(func(ev testserver.Event) testserver.Fault {
				if ev.Op != tc.op || ev.Path != tc.path || ev.Chunk != tc.chunk {
					return testserver.Fault{}
				}
				return testserver.Fault{Before: func() {
					mu.Lock()
					defer mu.Unlock()
					if n++; n <= 2 {
						h.setRemote("a.md", fmt.Sprint("theirs ", n))
					}
				}}
			})
			h.append("a.md", tc.text, AppendOptions{})
			h.requireRemote("a.md", "theirs 2\n"+tc.text)
			h.sync()
			h.requireEqual()
		})
	}

	t.Run("without end", func(t *testing.T) {
		h := newHarness(t, map[string]string{"a.md": "old"}, nil)
		n := 0
		var mu sync.Mutex
		h.server.SetHook(on("ping", "", testserver.Fault{Before: func() {
			mu.Lock()
			defer mu.Unlock()
			n++
			h.setRemote("a.md", fmt.Sprint("theirs ", n))
		}}))
		var contended *ContendedError
		if _, err := h.engine.Append(h.ctx, "a.md", []byte("mine"), AppendOptions{}, anything); !errors.As(err, &contended) {
			t.Fatalf("append: %v", err)
		}
		if n > appendAttempts {
			t.Fatalf("%d attempts", n)
		}
		h.requireRemote("a.md", fmt.Sprint("theirs ", n))
	})
}

func TestAppendWithAKey(t *testing.T) {
	const text = "- entry"
	opts := AppendOptions{Key: "k"}
	appendErr := func(h *harness, path string, text string) error {
		_, err := h.engine.Append(h.ctx, path, []byte(text), opts, anything)
		return err
	}
	// retry repeats a call until the connection is back.
	retry := func(h *harness, path string) (result AppendResult, err error) {
		h.eventually("the retry has a result", func() bool {
			result, err = h.engine.Append(h.ctx, path, []byte(text), opts, anything)
			var notReady *NotReadyError
			return !errors.As(err, &notReady)
		})
		return result, err
	}

	t.Run("repeated after a success", func(t *testing.T) {
		h := newHarness(t, map[string]string{"a.md": "a"}, nil)
		first := h.append("a.md", text, opts)
		h.setRemote("a.md", "something else")
		if again := h.append("a.md", text, opts); again.Hash != first.Hash || !again.Repeated {
			t.Fatalf("%+v, then %+v", first, again)
		}
		if err := appendErr(h, "a.md", "other"); !errors.Is(err, ErrKeyReused) {
			t.Fatalf("other text: %v", err)
		}
		if err := appendErr(h, "b.md", text); !errors.Is(err, ErrKeyReused) {
			t.Fatalf("other path: %v", err)
		}
		opts := AppendOptions{Key: "k2"}
		h.append("a.md", text, opts)
		h.requireRemote("a.md", "something else\n"+text)
	})

	for _, path := range []string{"a.md", "new/n.md", "cafe\u0301.md"} {
		for _, stored := range []bool{true, false} {
			for _, edited := range []bool{true, false} {
				t.Run(fmt.Sprintf("unknown outcome, %s, stored=%v, edited=%v", path, stored, edited), func(t *testing.T) {
					h := newHarness(t, map[string]string{"a.md": "a"}, nil)
					target := strings.ReplaceAll(path, "e\u0301", "\u00e9")
					var once sync.Once
					h.server.SetHook(func(ev testserver.Event) testserver.Fault {
						var fault testserver.Fault
						if ev.Op == "chunk" && ev.Path == target {
							once.Do(func() { fault = testserver.Fault{Drop: !stored, LoseReply: stored} })
						}
						return fault
					})
					var unknown *UnknownOutcomeError
					if err := appendErr(h, path, text); !errors.As(err, &unknown) {
						t.Fatalf("append: %v", err)
					}
					if edited {
						h.setRemote(target, h.server.Contents()[target]+"\nedited")
					}
					result, err := retry(h, path)
					if edited { // the text can be there, but nobody knows from whom
						if !errors.Is(err, ErrUnresolved) {
							t.Fatalf("retry: %+v, %v", result, err)
						}
						if got := h.server.Contents()[target]; !strings.HasSuffix(got, "\nedited") {
							t.Fatalf("the refused retry changed the file to %q", got)
						}
						return
					}
					if err != nil || result.Repeated != stored {
						t.Fatalf("retry: %+v, %v", result, err)
					}
					if result, err = retry(h, path); err != nil || !result.Repeated {
						t.Fatalf("second retry: %+v, %v", result, err)
					}
					body := h.server.Contents()[target]
					if strings.Count(body, text) != 1 || result.Hash != vaultcrypto.PlaintextHash([]byte(body)) || result.Size != int64(len(body)) {
						t.Fatalf("the server has %q, result %+v", body, result)
					}
					h.sync()
					h.requireEqual()
				})
			}
		}
	}

	// The note goes away before the call is repeated. That must not bring it back, or
	// put the text in a second note.
	for _, path := range []string{"a.md", "new.md", "again.md"} {
		for _, stored := range []bool{true, false} {
			for _, how := range []string{"deleted", "renamed", "deleted, then a full listing", "deleted while the append is checked"} {
				t.Run(fmt.Sprintf("unknown outcome, %s, stored=%v, %s", path, stored, how), func(t *testing.T) {
					h := newHarness(t, map[string]string{"a.md": "a", "again.md": "x"}, nil)
					h.delete("again.md")
					var once sync.Once
					h.server.SetHook(func(ev testserver.Event) (fault testserver.Fault) {
						if ev.Op == "chunk" {
							once.Do(func() { fault = testserver.Fault{Drop: !stored, LoseReply: stored} })
						}
						return fault
					})
					var unknown *UnknownOutcomeError
					if err := appendErr(h, path, text); !errors.As(err, &unknown) {
						t.Fatalf("append: %v", err)
					}
					if path != "a.md" && !stored {
						h.setRemote(path, "somebody else")
					}
					var remove sync.Once
					goAway := func() {
						remove.Do(func() {
							if how == "renamed" {
								must(t, h.server.RenameFile(path, "moved.md"))
							} else {
								must(t, h.server.DeleteFile(path))
							}
						})
					}
					switch how {
					case "deleted, then a full listing":
						goAway()
						h.sync()
						h.engine.mu.Lock()
						h.engine.resyncLocked("test")
						h.engine.mu.Unlock()
						h.sync()
					case "deleted while the append is checked":
						h.server.SetHook(on("ping", "", testserver.Fault{Before: goAway}))
					default:
						goAway()
					}
					for range 2 {
						result, err := retry(h, path)
						if how == "deleted while the append is checked" && (err == nil && result.Repeated || errors.Is(err, ErrUnresolved)) {
							break // the note was there when it was looked for
						}
						if !errors.Is(err, ErrUnresolvedMissing) || !errors.Is(err, ErrUnresolved) {
							t.Fatalf("retry: %+v, %v", result, err)
						}
					}
					goAway()
					h.server.SetHook(nil)
					h.sync()
					contents := h.server.Contents()
					if _, exists := contents[path]; exists {
						t.Fatalf("the note is back: %v", contents)
					}
					h.requireEqual()
				})
			}
		}
	}

	t.Run("two calls at once", func(t *testing.T) {
		h := newHarness(t, map[string]string{"a.md": "a"}, nil)
		var calls sync.WaitGroup
		for range 8 {
			calls.Go(func() {
				if err := appendErr(h, "a.md", text); err != nil {
					t.Error(err)
				}
			})
		}
		calls.Wait()
		h.requireRemote("a.md", "a\n"+text)
	})
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestCancelledAppend(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "a"}, nil)
	ctx, cancel := context.WithCancel(h.ctx)
	h.server.SetHook(on("ping", "", testserver.Fault{Before: cancel, Delay: 20 * time.Millisecond}))
	if _, err := h.engine.Append(ctx, "a.md", []byte("b"), AppendOptions{}, anything); !errors.Is(err, context.Canceled) {
		t.Fatalf("append: %v", err)
	}
	h.server.SetHook(nil)
	h.sync()
	h.requireRemote("a.md", "a")
}
