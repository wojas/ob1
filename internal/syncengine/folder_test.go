package syncengine

import (
	"errors"
	"os"
	"sync"
	"testing"

	"github.com/wojas/ob1/internal/testserver"
)

func TestDeleteFolder(t *testing.T) {
	for _, echo := range []bool{true, false} {
		h := newHarness(t, map[string]string{"dir/sub/a.md": "a", "dir2/b.md": "b"}, nil)
		h.server.SetEcho(echo)
		var full *FolderNotEmptyError
		if err := h.engine.DeleteFolder(h.ctx, "dir"); !errors.As(err, &full) || full.Entries != 2 {
			t.Fatalf("a folder with a note: %v", err)
		}
		var other *OtherNameError
		if err := h.engine.DeleteFolder(h.ctx, "DIR"); !errors.As(err, &other) {
			t.Fatalf("other letter case: %v", err)
		}
		if err := h.engine.DeleteFolder(h.ctx, "dir/sub/a.md"); !errors.Is(err, ErrIsFile) {
			t.Fatalf("a file: %v", err)
		}
		h.delete("dir/sub/a.md")
		for _, path := range []string{"dir/sub", "dir"} {
			if err := h.engine.DeleteFolder(h.ctx, path); err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			if err := h.engine.DeleteFolder(h.ctx, path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s again: %v", path, err)
			}
			if _, there := h.server.Contents()[path+"/"]; there {
				t.Fatalf("the server has %v", h.server.Contents())
			}
		}
		h.sync()
		h.requireEqual()
	}
}

// A note that another device has just put in the folder keeps the folder.
func TestDeleteFolderThatIsFilledMeanwhile(t *testing.T) {
	h := newHarness(t, map[string]string{"dir/a.md": "a"}, nil)
	h.delete("dir/a.md")
	var once sync.Once
	h.server.SetHook(on("ping", "", testserver.Fault{Before: func() { once.Do(func() { h.setRemote("dir/new.md", "theirs") }) }}))
	var full *FolderNotEmptyError
	if err := h.engine.DeleteFolder(h.ctx, "dir"); !errors.As(err, &full) || full.Entries != 1 {
		t.Fatalf("delete: %v", err)
	}
	h.server.SetHook(nil)
	h.requireRemote("dir/new.md", "theirs")
	h.sync()
	h.requireEqual()
}

// The same after the first check, right before the deletion is sent.
func TestDeleteFolderThatIsFilledBeforeItIsSent(t *testing.T) {
	h := newHarness(t, map[string]string{"dir/a.md": "a"}, nil)
	h.delete("dir/a.md")
	h.mu.Lock()
	h.pushing = func() {
		h.setRemote("dir/new.md", "theirs")
		h.eventually("the engine knows the new file", func() bool {
			h.engine.mu.Lock()
			defer h.engine.mu.Unlock()
			return h.engine.state.exists("dir/new.md")
		})
	}
	h.mu.Unlock()
	var full *FolderNotEmptyError
	if err := h.engine.DeleteFolder(h.ctx, "dir"); !errors.As(err, &full) || full.Entries != 1 {
		t.Fatalf("delete: %v", err)
	}
	if _, there := h.server.Contents()["dir/"]; !there {
		t.Fatal("the folder was deleted")
	}
	h.sync()
	h.requireEqual()
}

// What the test server does if the file comes in later than that. The real one is not
// known, see spec/open-questions.md, 14.
func TestDeleteFolderThatIsFilledTooLate(t *testing.T) {
	h := newHarness(t, map[string]string{"dir/a.md": "a"}, nil)
	h.delete("dir/a.md")
	h.server.SetHook(on("push", "dir", testserver.Fault{Before: func() { h.setRemote("dir/new.md", "theirs") }}))
	if err := h.engine.DeleteFolder(h.ctx, "dir"); err != nil {
		t.Fatal(err)
	}
	h.requireRemote("dir/new.md", "theirs")
	h.sync()
	if h.read("dir/new.md") != "theirs" {
		t.Fatal("the new file is not in the mirror")
	}
	h.requireEqual()
}

func TestDeleteFolderWithAFailingServer(t *testing.T) {
	h := newHarness(t, map[string]string{"dir/a.md": "a"}, nil)
	h.delete("dir/a.md")
	h.server.SetHook(on("push", "dir", testserver.Fault{Reply: `{"err":"boom"}`}))
	var unknown *UnknownOutcomeError
	if err := h.engine.DeleteFolder(h.ctx, "dir"); err == nil || errors.As(err, &unknown) {
		t.Fatalf("refused delete: %v", err)
	}
	h.server.SetHook(on("push", "dir", testserver.Fault{LoseReply: true}))
	if err := h.engine.DeleteFolder(h.ctx, "dir"); !errors.As(err, &unknown) {
		t.Fatalf("lost reply: %v", err)
	}
	h.server.SetHook(nil)
	h.sync()
	h.requireEqual()
	if err := h.engine.DeleteFolder(h.ctx, "dir"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("after the reconnect: %v", err)
	}
}
