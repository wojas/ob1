package syncengine

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/wojas/ob1/internal/testserver"
	"github.com/wojas/ob1/internal/vaultcrypto"
)

// atTheEnd runs what another device does right before the server stores a change of the
// engine to a path: after the check, and after the last piece was sent. change gets the
// number of the attempt, starting at 1.
func (h *harness) atTheEnd(path string, change func(n int)) {
	var mu sync.Mutex
	n := 0
	h.server.SetHook(func(ev testserver.Event) testserver.Fault {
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

func TestOverwrittenVersionIsReported(t *testing.T) {
	big := string(make([]byte, 5<<20))
	theirs := func(h *harness) { h.setRemote("a.md", "theirs") }
	for _, tc := range []struct {
		name   string
		change func(*harness)
		write  func(*harness) (*Overwritten, error)
		want   map[string]string
	}{
		{"put", theirs, func(h *harness) (*Overwritten, error) {
			result, err := h.engine.Put(h.ctx, "a.md", []byte("mine"), ifHash("old"))
			return result.Overwrote, err
		}, map[string]string{"a.md": "mine"}},
		{"put of a new file", func(h *harness) { h.setRemote("new.md", "theirs") }, func(h *harness) (*Overwritten, error) {
			result, err := h.engine.Put(h.ctx, "new.md", []byte("mine"), ifHash(""))
			return result.Overwrote, err
		}, map[string]string{"a.md": "old", "new.md": "mine"}},
		{"put, deleted elsewhere", func(h *harness) { must(h.t, h.server.DeleteFile("a.md")) }, func(h *harness) (*Overwritten, error) {
			result, err := h.engine.Put(h.ctx, "a.md", []byte("mine"), ifHash("old"))
			return result.Overwrote, err
		}, map[string]string{"a.md": "mine"}},
		{"delete", theirs, func(h *harness) (*Overwritten, error) {
			return h.engine.Delete(h.ctx, "a.md", ifHash("old"))
		}, map[string]string{}},
		{"rename", theirs, func(h *harness) (*Overwritten, error) {
			result, err := h.engine.Rename(h.ctx, "a.md", "b.md", false, ifHash("old"))
			return result.Overwrote, err
		}, map[string]string{"b.md": "old"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, map[string]string{"a.md": "old"}, nil)
			h.server.SetDevice("phone")
			var uid int64
			path := "a.md"
			if tc.name == "put of a new file" {
				path = "new.md"
			}
			h.atTheEnd(path, func(int) {
				tc.change(h)
				uid = h.server.Version()
			})
			over, err := tc.write(h)
			if err != nil || over == nil {
				t.Fatalf("%+v, %v", over, err)
			}
			deleted := tc.name == "put, deleted elsewhere"
			if over.Path != path || over.UID != uid || over.Device != "phone" || time.Since(over.Time) > time.Minute || over.Deleted != deleted {
				t.Fatalf("overwritten: %+v, want uid %d", over, uid)
			}
			if body, err := h.engine.Revision(h.ctx, over); deleted != (err != nil) || !deleted && string(body) != "theirs" {
				t.Fatalf("the replaced revision: %q, %v", body, err)
			}
			h.server.SetHook(nil)
			h.sync()
			h.requireEqual()
			if got := h.server.Contents(); fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Fatalf("the server has %v", got)
			}

			// The list survives a restart, also with changes that replace nothing.
			h.put("other.md", big)
			h.put("other.md", "x")
			h.restart()
			status := h.engine.Status()
			if status.OverwriteCount != 1 || len(status.Overwrites) != 1 || status.Overwrites[0].UID != uid || status.Overwrites[0].Merged || status.Overwrites[0].At.IsZero() {
				t.Fatalf("status %+v", status.Overwrites)
			}
		})
	}
}

// Changes that are not replaced: one that comes in right after the write, and one with the
// contents that the write was made from.
func TestNothingIsOverwritten(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "old"}, nil)
	h.atTheEnd("a.md", func(int) { h.setRemote("a.md", "old") })
	if result, err := h.engine.Put(h.ctx, "a.md", []byte("mine"), ifHash("old")); err != nil || result.Overwrote != nil {
		t.Fatalf("%+v, %v", result, err)
	}
	h.server.SetHook(nil)
	for i := range 20 {
		h.put("a.md", fmt.Sprint(i))
		h.setRemote("a.md", fmt.Sprint("theirs ", i))
	}
	h.sync()
	h.requireEqual()
	if status := h.engine.Status(); status.OverwriteCount != 0 {
		t.Fatalf("status %+v", status.Overwrites)
	}
}

func TestAppendMergesAnOverwrittenVersion(t *testing.T) {
	for _, tc := range []struct {
		name   string
		theirs func(h *harness, n int)
		want   string
		merged bool
		over   bool
		listed string // whether each overwritten version was merged
	}{
		{"once", func(h *harness, n int) {
			if n == 1 {
				h.setRemote("a.md", "theirs")
			}
		}, "theirs\nmine", true, false, "[true]"},
		{"twice", func(h *harness, n int) {
			if n <= 2 {
				h.setRemote("a.md", "theirs"+fmt.Sprint(n))
			}
		}, "theirs2\nmine", true, false, "[true true]"},
		{"without end", func(h *harness, n int) { h.setRemote("a.md", "theirs"+fmt.Sprint(n)) }, "theirs2\nmine", true, true, "[true true false]"},
		{"then a version that has the text", func(h *harness, n int) {
			if n == 1 {
				h.setRemote("a.md", "theirs")
			} else {
				h.setRemote("a.md", "old\nmine, and more")
			}
		}, "theirs\nmine", true, true, "[true false]"},
		{"then a third device", func(h *harness, n int) {
			h.server.SetDevice(fmt.Sprint("device ", n))
			h.setRemote("a.md", "theirs"+fmt.Sprint(n))
		}, "theirs1\nmine", true, true, "[true false]"},
		{"deleted", func(h *harness, n int) { must(h.t, h.server.DeleteFile("a.md")) }, "old\nmine", false, true, "[false]"},
		{"not text", func(h *harness, n int) { h.setRemote("a.md", "\xff") }, "old\nmine", false, true, "[false]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, map[string]string{"a.md": "old"}, nil)
			h.atTheEnd("a.md", func(n int) { tc.theirs(h, n) })
			opts := AppendOptions{Key: "k"}
			result := h.append("a.md", "mine", opts)
			if result.Merged != tc.merged || (result.Overwrote != nil) != tc.over || result.Hash != vaultcrypto.PlaintextHash([]byte(tc.want)) {
				t.Fatalf("result %+v", result)
			}
			h.requireRemote("a.md", tc.want)
			var merged []bool
			for _, over := range h.engine.Status().Overwrites {
				merged = append(merged, over.Merged)
			}
			if fmt.Sprint(merged) != tc.listed {
				t.Fatalf("merged: %v", merged)
			}
			h.server.SetHook(nil)
			h.sync()
			h.requireEqual()
			h.restart()
			if again := h.append("a.md", "mine", opts); !again.Repeated || again.Hash != result.Hash || again.Merged != tc.merged || (again.Overwrote != nil) != tc.over {
				t.Fatalf("again: %+v", again)
			}
			h.requireRemote("a.md", tc.want)
		})
	}
}

// The append is stored, whatever happens to the merge.
func TestAppendWhoseMergeFails(t *testing.T) {
	for _, tc := range []struct {
		name, op string
		fault    testserver.Fault
	}{
		{"download refused", "pull", testserver.Fault{Reply: `{"err":"boom"}`}},
		{"upload refused", "chunk", testserver.Fault{Reply: `{"err":"boom"}`}},
		{"connection lost", "chunk", testserver.Fault{Drop: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, map[string]string{"a.md": "old"}, nil)
			var mu sync.Mutex
			seen := false
			h.server.SetHook(func(ev testserver.Event) testserver.Fault {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case ev.Op == "chunk" && !seen:
					seen = true
					return testserver.Fault{Before: func() { h.setRemote("a.md", "theirs") }}
				case ev.Op == tc.op:
					return tc.fault
				}
				return testserver.Fault{}
			})
			result := h.append("a.md", "mine", AppendOptions{})
			if result.Merged || result.Overwrote == nil {
				t.Fatalf("result %+v", result)
			}
			h.requireRemote("a.md", "old\nmine")
			h.server.SetHook(nil)
			h.sync()
			h.requireEqual()
		})
	}
}

// Without an echo nobody knows the order, so nothing is claimed.
func TestOverwriteWithoutAnEcho(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "old"}, nil)
	h.server.SetEcho(false)
	h.atTheEnd("a.md", func(int) { h.setRemote("a.md", "theirs") })
	if result, err := h.engine.Put(h.ctx, "a.md", []byte("mine"), ifHash("old")); err != nil || result.Overwrote != nil {
		t.Fatalf("%+v, %v", result, err)
	}
	h.eventually("connected", func() bool { return h.engine.Status().CaughtUp })
	var notReady *NotReadyError
	if _, err := h.engine.Revision(h.ctx, &Overwritten{UID: 1}); err == nil || errors.As(err, &notReady) {
		t.Fatalf("a revision that does not exist: %v", err)
	}
	h.sync()
	h.requireEqual()
}
