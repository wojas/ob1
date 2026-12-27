package syncengine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/text/unicode/norm"

	"github.com/wojas/ob1/internal/remotelist"
	"github.com/wojas/ob1/internal/testserver"
	"github.com/wojas/ob1/internal/vaultcrypto"
)

// A remote edit that the server accepted before the upload must stop it, even
// if it only arrives while the write is in progress.
func TestRemoteEditDuringAWriteIsNotOverwritten(t *testing.T) {
	big := strings.Repeat("x", 5<<20)
	for _, tc := range []struct {
		name, path, body, op, opPath string
		chunk                        int
	}{
		{name: "before the check", path: "a.md", body: "mine", op: "ping"},
		{name: "while creating folders", path: "new/deep/a.md", body: "mine", op: "push", opPath: "new/deep"},
		{name: "between upload pieces", path: "a.md", body: big, op: "chunk", opPath: "a.md", chunk: 1},
	} {
		for _, del := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, delete=%v", tc.name, del), func(t *testing.T) {
				h := newHarness(t, map[string]string{"a.md": "old"}, nil)
				var once sync.Once
				h.server.SetHook(func(ev testserver.Event) testserver.Fault {
					if ev.Op != tc.op || ev.Path != tc.opPath || ev.Chunk != tc.chunk {
						return testserver.Fault{}
					}
					return testserver.Fault{Before: func() { once.Do(func() { h.setRemote(tc.path, "theirs") }) }}
				})

				var err error
				if del && tc.op == "ping" {
					_, err = h.engine.Delete(h.ctx, tc.path, ifHash("old"))
				} else {
					_, err = h.engine.Put(h.ctx, tc.path, []byte(tc.body), ifHash(h.readOr(tc.path, "")))
				}
				if !errors.Is(err, errStale) {
					t.Fatalf("write returned %v", err)
				}
				h.server.SetHook(nil)
				h.sync()
				h.requireEqual()
				if got := h.read(tc.path); got != "theirs" {
					t.Fatalf("file is %.20q", got)
				}
			})
		}
	}
}

func TestUploadInPieces(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "old"}, nil)
	pieces := h.countOps("chunk")
	h.put("a.md", "one piece")
	h.put("b.md", strings.Repeat("x", 5<<20))
	h.put("empty.md", "")
	if got := pieces(); got != 1+3 {
		t.Fatalf("%d pieces", got)
	}
	h.sync()
	h.requireEqual()
	h.requireConnections(1)
}

func TestWrongReplyToAnUpload(t *testing.T) {
	big := strings.Repeat("x", 5<<20)
	for _, tc := range testserver.WrongUploadReplies {
		t.Run(fmt.Sprintf("piece %d, %s", tc.Chunk, tc.Reply), func(t *testing.T) {
			h := newHarness(t, map[string]string{"a.md": "old"}, nil)
			var pieces atomic.Int32
			h.server.SetHook(func(ev testserver.Event) (fault testserver.Fault) {
				if ev.Op == "chunk" {
					pieces.Add(1)
				}
				if (ev.Op == "push" || ev.Op == "chunk") && ev.Chunk == tc.Chunk {
					fault.Reply = tc.Reply
				}
				return fault
			})
			_, err := h.engine.Put(h.ctx, "a.md", []byte(big), anything)
			var unknown *UnknownOutcomeError
			var refused *remotelist.RefusedError
			if strings.Contains(tc.Reply, "boom") {
				if !errors.As(err, &refused) {
					t.Fatalf("put: %v", err)
				}
			} else if !errors.As(err, &unknown) || unknown.Timeout {
				t.Fatalf("put: %v", err)
			}
			h.server.SetHook(nil)
			h.sync()
			h.requireEqual()
			if got := int(pieces.Load()); got != tc.Chunk || h.read("a.md") != "old" {
				t.Fatalf("%d pieces sent, a.md is %.20q", got, h.read("a.md"))
			}
		})
	}
}

// A reply to a piece that comes when no upload is waiting for it means that the
// replies are out of step. It must not be taken for an event and ignored.
func TestPieceReplyWithoutAnUpload(t *testing.T) {
	for _, reply := range []string{`{"op":"ok"}`, `{"op":"next"}`} {
		h := newHarness(t, map[string]string{"a.md": "old"}, nil)
		h.server.SetHook(on("ping", "", testserver.Fault{Reply: reply}))
		var notReady *NotReadyError
		if _, err := h.engine.Put(h.ctx, "a.md", []byte("new"), anything); !errors.As(err, &notReady) || !strings.Contains(err.Error(), "no request asked for") {
			t.Fatalf("put after a stray %s: %v", reply, err)
		}
		h.server.SetHook(nil)
		h.sync()
		h.put("a.md", "new")
		h.requireConnections(2)
	}
}

// Own writes must neither be undone by the event stream nor be downloaded, with
// and without an echo from the server.
func TestOwnWritesStayInTheMirror(t *testing.T) {
	for _, echo := range []bool{true, false} {
		t.Run(fmt.Sprintf("echo=%v", echo), func(t *testing.T) {
			h := newHarness(t, map[string]string{"a.md": "0", "b.md": "0", "gone.md": "x"}, nil)
			h.server.SetEcho(echo)
			h.engine.mirrorMu.Lock()
			h.engine.mirror.writeError = func(int64) error { time.Sleep(5 * time.Millisecond); return nil } // let the echo win
			h.engine.mirrorMu.Unlock()
			pulls := h.countOps("pull")
			for i := 1; i <= 5; i++ {
				text := fmt.Sprint(i)
				h.put("a.md", text)
				h.put("dir/sub/new.md", text)
				h.setRemote("b.md", text)
				h.sync()
				if a, b, n := h.read("a.md"), h.read("b.md"), h.read("dir/sub/new.md"); a != text || b != text || n != text {
					t.Fatalf("round %d: a.md=%q b.md=%q new.md=%q", i, a, b, n)
				}
			}
			h.delete("gone.md")
			h.setRemote("b.md", "end")
			h.sync()
			if _, err := h.engine.Read("gone.md"); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("deleted file: %v", err)
			}
			if got := pulls(); got != 6 {
				t.Fatalf("%d downloads, want one for each of the 6 remote edits", got)
			}
			h.requireEqual()
			h.requireConnections(1)

			// The same after resuming from the cursor, which can replay them.
			h.server.DropConnections()
			h.setRemote("b.md", "after")
			h.eventually("b.md is updated", func() bool { return h.readOr("b.md", "") == "after" })
			h.sync()
			h.requireEqual()
			if got := pulls(); got != 7 {
				t.Fatalf("%d downloads after a reconnect, want 7", got)
			}
			h.restart()
			h.requireEqual()
			if got := pulls(); got != 7 {
				t.Fatalf("%d downloads after a restart, want 7", got)
			}
		})
	}
}

// An edit that comes in after the last piece was sent has an unknown order
// without an echo. The server must decide.
func TestRemoteEditDuringTheLastPiece(t *testing.T) {
	for _, echo := range []bool{true, false} {
		t.Run(fmt.Sprintf("echo=%v", echo), func(t *testing.T) {
			h := newHarness(t, map[string]string{"a.md": "old"}, nil)
			h.server.SetEcho(echo)
			var once sync.Once
			h.server.SetHook(on("chunk", "a.md", testserver.Fault{Before: func() { once.Do(func() { h.setRemote("a.md", "theirs") }) }}))
			h.put("a.md", "mine")
			h.eventually("connected", func() bool { return h.engine.Status().CaughtUp })
			h.sync()
			h.requireEqual()
			if echo {
				h.requireConnections(1)
			} else {
				h.requireConnections(2)
			}
		})
	}
}

func TestSilentConnection(t *testing.T) {
	const deadline = 60 * time.Millisecond
	quick := func(cfg *Config) {
		cfg.RequestTimeout, cfg.PingTimeout, cfg.TransferTimeout = deadline, deadline, deadline
		cfg.KeepaliveInterval = time.Hour
		cfg.CloseGrace = 200 * time.Millisecond
	}
	silent := testserver.Fault{Silent: true}

	for _, tc := range []struct {
		op      string
		unknown bool
	}{{"ping", false}, {"push", true}, {"chunk", true}} {
		t.Run("write, silent at "+tc.op, func(t *testing.T) {
			h := newHarness(t, map[string]string{"a.md": "old"}, quick)
			path := "a.md"
			if tc.op == "ping" {
				path = ""
			}
			h.server.SetHook(on(tc.op, path, silent))
			started := time.Now()
			_, err := h.engine.Put(h.ctx, "a.md", []byte("new"), anything)
			if elapsed := time.Since(started); elapsed > 20*deadline {
				t.Fatalf("PUT took %s", elapsed)
			}
			var unknown *UnknownOutcomeError
			var notReady *NotReadyError
			if tc.unknown && (!errors.As(err, &unknown) || !unknown.Timeout) || !tc.unknown && !errors.As(err, &notReady) {
				t.Fatalf("PUT returned %v", err)
			}
			h.server.SetHook(nil)
			h.eventually("a write works again", func() bool {
				_, err := h.engine.Put(h.ctx, "a.md", []byte("new"), anything)
				return err == nil
			})
			h.requireEqual()
		})
	}

	t.Run("download", func(t *testing.T) {
		h := newHarness(t, map[string]string{"a.md": "old", "b.md": "old"}, quick)
		h.server.SetHook(on("pull", "a.md", silent))
		h.setRemote("a.md", "new")
		h.setRemote("b.md", "new")
		h.eventually("the other file is updated", func() bool { return h.readOr("b.md", "") == "new" })
		h.eventually("a write works", func() bool {
			_, err := h.engine.Put(h.ctx, "c.md", []byte("written"), anything)
			return err == nil
		})
		h.server.SetHook(nil)
		h.eventually("the file is updated", func() bool { return h.readOr("a.md", "") == "new" })
		h.sync()
		h.requireEqual()
	})

	t.Run("idle", func(t *testing.T) {
		h := newHarness(t, map[string]string{"a.md": "old"}, func(cfg *Config) {
			quick(cfg)
			cfg.KeepaliveInterval = 20 * time.Millisecond
		})
		h.server.SetHook(func(ev testserver.Event) testserver.Fault {
			if ev.Op == "ping" && ev.Conn == 1 {
				return silent
			}
			return testserver.Fault{}
		})
		h.eventually("it reconnects", func() bool { return h.connections() > 1 && h.engine.Status().CaughtUp })
	})

	t.Run("close", func(t *testing.T) {
		h := newHarness(t, map[string]string{"a.md": "old"}, func(cfg *Config) { cfg.CloseGrace = 100 * time.Millisecond })
		pushed := make(chan struct{})
		h.server.SetHook(on("push", "a.md", testserver.Fault{Silent: true, Before: func() { close(pushed) }}))
		result := make(chan error, 1)
		go func() {
			_, err := h.engine.Put(h.ctx, "a.md", []byte("new"), anything)
			result <- err
		}()
		<-pushed
		started := time.Now()
		if err := h.engine.Close(); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(started); elapsed > time.Second {
			t.Fatalf("Close took %s", elapsed)
		}
		var unknown *UnknownOutcomeError
		if err := <-result; !errors.As(err, &unknown) {
			t.Fatalf("PUT returned %v", err)
		}
	})
}

// Frames that bring the replay no further must not keep a connection alive.
func TestReplayThatNeverEnds(t *testing.T) {
	const deadline = 60 * time.Millisecond
	for _, tc := range []struct {
		name, op, reply string
		limit           time.Duration
	}{
		{"pongs instead of a reply to init", "init", `{"op":"pong"}`, time.Hour},
		{"pongs instead of ready", "replay", `{"op":"pong"}`, time.Hour},
		{"unknown events instead of ready", "replay", `{"op":"news"}`, time.Hour},
		{"changes without end", "replay", `{"op":"push","uid":1,"path":"00"}`, 4 * deadline},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newServer(t, map[string]string{"a.md": "a"})
			server.SetHook(func(ev testserver.Event) testserver.Fault {
				if ev.Op == tc.op && ev.Conn == 1 {
					return testserver.Fault{Reply: tc.reply, Repeat: deadline / 10}
				}
				return testserver.Fault{}
			})
			h := startHarness(t, server, func(cfg *Config) { cfg.RequestTimeout, cfg.ReplayTimeout = deadline, tc.limit })
			h.eventually("the next connection works", func() bool { return h.readOr("a.md", "") == "a" })
		})
	}
}

func TestCloseLetsAWriteFinish(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "old"}, nil)
	pushed := make(chan struct{})
	h.server.SetHook(on("chunk", "a.md", testserver.Fault{Before: func() { close(pushed) }, Delay: 100 * time.Millisecond}))
	result := make(chan error, 1)
	go func() {
		_, err := h.engine.Put(h.ctx, "a.md", []byte("new"), anything)
		result <- err
	}()
	<-pushed
	if err := h.engine.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatalf("PUT returned %v", err)
	}
	var notReady *NotReadyError
	if _, err := h.engine.Put(h.ctx, "a.md", nil, anything); !errors.As(err, &notReady) {
		t.Fatalf("PUT after Close returned %v", err)
	}
}

// A write that nobody waits for any more must not happen later.
func TestCancelledWriteIsNotSent(t *testing.T) {
	const delay = 150 * time.Millisecond
	for _, tc := range []struct{ name, op, path string }{
		{"while another write runs", "chunk", "other.md"},
		{"while the connection is used", "pull", "remote.md"},
		{"during the check", "ping", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, map[string]string{"a.md": "old"}, nil)
			busy := make(chan struct{})
			var once sync.Once
			h.server.SetHook(on(tc.op, tc.path, testserver.Fault{Before: func() { once.Do(func() { close(busy) }) }, Delay: delay}))
			var others sync.WaitGroup
			switch tc.op {
			case "chunk":
				others.Go(func() { _, _ = h.engine.Put(h.ctx, tc.path, []byte("x"), anything) })
				<-busy
			case "pull":
				h.setRemote(tc.path, "x")
				<-busy
			}
			ctx, cancel := context.WithCancel(h.ctx)
			go func() {
				<-busy
				time.Sleep(delay / 5)
				cancel()
			}()
			started := time.Now()
			_, err := h.engine.Put(ctx, "dir/a.md", []byte("late"), anything)
			if !errors.Is(err, context.Canceled) || time.Since(started) > delay {
				t.Fatalf("PUT returned %v after %s", err, time.Since(started))
			}
			others.Wait()

			// The pong for the cancelled write must not pass for that of the next.
			var remote sync.Once
			h.server.SetHook(on("ping", "", testserver.Fault{Before: func() { remote.Do(func() { h.setRemote("a.md", "theirs") }) }}))
			if _, err := h.engine.Put(h.ctx, "a.md", []byte("mine"), ifHash("old")); !errors.Is(err, errStale) {
				t.Fatalf("the next PUT returned %v", err)
			}
			h.sync()
			h.requireEqual()
			if _, exists := h.server.Contents()["dir/a.md"]; exists {
				t.Fatal("the cancelled write was stored")
			}
			h.requireConnections(1)
		})
	}
}

func TestLostReplyToAnUpload(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "old"}, nil)
	h.server.SetHook(on("chunk", "a.md", testserver.Fault{LoseReply: true}))
	_, err := h.engine.Put(h.ctx, "a.md", []byte("new"), anything)
	var unknown *UnknownOutcomeError
	if !errors.As(err, &unknown) || unknown.Timeout {
		t.Fatalf("PUT returned %v", err)
	}
	h.eventually("the mirror shows that it was stored", func() bool { return h.readOr("a.md", "") == "new" })
	h.sync()
	h.requireEqual()
}

func TestChangeBetweenPiecesOfADownload(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "a", "b.md": "b"}, nil)
	var once sync.Once
	h.server.SetHook(on("pull", "a.md", testserver.Fault{MidPull: func() {
		once.Do(func() {
			h.setRemote("b.md", "b2")
			h.setRemote("a.md", "a3")
		})
	}}))
	h.setRemote("a.md", "a2")
	h.sync()
	h.requireEqual()
	h.requireConnections(1)
}

// One file that keeps breaking the connection may slow down the others, but not
// stop them.
func TestFileThatCannotBeDownloaded(t *testing.T) {
	for name, fault := range map[string]testserver.Fault{
		"refused": {Reply: `{"err":"boom"}`},
		"dropped": {Drop: true},
	} {
		t.Run(name, func(t *testing.T) {
			server := newServer(t, map[string]string{"bad.md": "bad", "good.md": "good", "z.md": "z"})
			server.SetHook(on("pull", "bad.md", fault))
			h := startHarness(t, server, nil)
			h.sync()
			if h.read("good.md") != "good" || h.read("z.md") != "z" {
				t.Fatal("other files are missing")
			}
			var missing *NotMirroredError
			if _, err := h.engine.Read("bad.md"); !errors.As(err, &missing) || missing.Problem == "" {
				t.Fatalf("reading the bad file returned %v", err)
			}
			for _, entry := range h.engine.Entries() {
				if entry.Path == "bad.md" && entry.Hash != "" {
					t.Fatal("the listing has a hash for a file that cannot be read")
				}
			}
			status := h.engine.Status()
			if status.Unavailable.Count != 1 || status.Unavailable.List[0].Path != "bad.md" || status.Unavailable.List[0].Error == "" {
				t.Fatalf("unavailable: %+v", status.Unavailable)
			}
			h.server.SetHook(nil)
			h.eventually("the file is downloaded", func() bool { return h.readOr("bad.md", "") == "bad" })
			h.sync()
			h.requireEqual()
		})
	}
}

// With a full disk, nothing can be stored, so nothing must be sent.
func TestFullDisk(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "a"}, func(cfg *Config) {
		cfg.FileRetryMin, cfg.FileRetryMax = 10*time.Millisecond, 20*time.Millisecond
	})
	var room atomic.Int64
	h.engine.mirrorMu.Lock()
	h.engine.mirror.writeError = func(size int64) error {
		if size > room.Load() {
			return syscall.ENOSPC
		}
		return nil
	}
	h.engine.mirrorMu.Unlock()
	pulls := h.countOps("pull")
	for i := range 20 {
		h.setRemote(fmt.Sprintf("%d.md", i), "x")
	}
	h.sync()
	time.Sleep(100 * time.Millisecond)
	if status := h.engine.Status(); status.Unavailable.Count != 20 || pulls() != 0 || status.State != StateMirrorError || !strings.Contains(status.MirrorError, "space") || status.MirrorRetryAt.IsZero() {
		t.Fatalf("%d downloads, status %+v", pulls(), status)
	}

	// Large files that do not fit are sent once, or not at all if a smaller one did
	// not fit. The rest continues.
	const size = 200_000
	for _, name := range []string{"big1.md", "big2.md", "big3.md"} {
		h.setRemote(name, strings.Repeat("x", size))
	}
	room.Store(size - 1)
	h.eventually("the small files are there", func() bool { return h.engine.Status().Unavailable.Count == 3 && h.readOr("19.md", "") == "x" })
	time.Sleep(100 * time.Millisecond)
	if status := h.engine.Status(); pulls() < 20 || pulls() > 21 || status.MirrorError != "" {
		t.Fatalf("%d downloads, status %+v", pulls(), status)
	}
	h.eventually("live", func() bool { return h.engine.Status().State == StateLive })
	room.Store(size)
	h.eventually("everything is there", func() bool { return h.diff() == "" })
	if pulls() < 23 || pulls() > 24 {
		t.Fatalf("%d downloads", pulls())
	}
}

func TestMirrorThatCannotBeWritten(t *testing.T) {
	files := make(map[string]string)
	for i := range 30 {
		files[fmt.Sprintf("dir%d/%d.md", i%3, i)] = fmt.Sprint(i)
	}
	quick := func(cfg *Config) {
		cfg.FileRetryMin, cfg.FileRetryMax = 5*time.Millisecond, 20*time.Millisecond
	}

	t.Run("all of it", func(t *testing.T) {
		h := newVisibleHarness(t, files, quick)
		pulls := h.countOps("pull")
		dir := h.engine.FilesDir()
		entries, err := os.ReadDir(dir)
		must(t, err)
		h.meddle(func() {
			for _, entry := range entries {
				must(t, os.RemoveAll(filepath.Join(dir, entry.Name())))
			}
			h.engine.mirror.writeError = func(int64) error { return syscall.EACCES }
		})

		h.eventually("it is reported", func() bool { return h.engine.Status().Unavailable.Count == len(files) })
		h.put2("api.md", "new") // stored on the server
		h.setRemote("dir1/new.md", "new")
		time.Sleep(200 * time.Millisecond)
		status := h.engine.Status()
		if pulls() != 0 || status.State != StateMirrorError || !strings.Contains(status.MirrorError, "permission denied") {
			t.Fatalf("%d downloads, status %+v", pulls(), status)
		}
		h.engine.mirrorMu.Lock()
		h.engine.mirror.writeError = nil
		h.engine.mirrorMu.Unlock()
		h.eventually("everything is there", func() bool { return h.diff() == "" })
		h.eventually("live", func() bool { return h.engine.Status().State == StateLive })
		if got := pulls(); got != len(files)+2 {
			t.Fatalf("%d downloads", got)
		}
	})

	// The mirror can be fine except for one folder, here because of a foreign folder
	// that cannot be moved away.
	t.Run("one folder", func(t *testing.T) {
		h := newVisibleHarness(t, files, quick)
		h.engine.mirrorMu.Lock()
		h.engine.mirror.rename = func(string, string) error { return syscall.EPERM }
		h.engine.mirrorMu.Unlock()
		h.tamper("place", "in the way")
		pulls := h.countOps("pull")
		h.setRemote("place/a.md", "a")
		h.setRemote("dir1/new.md", "new")
		h.eventually("the other file is there", func() bool { return h.readOr("dir1/new.md", "") == "new" })
		time.Sleep(200 * time.Millisecond)
		status := h.engine.Status()
		if pulls() != 2 || status.Unavailable.Count != 1 || status.MirrorError != "" {
			t.Fatalf("%d downloads, status %+v", pulls(), status)
		}
		h.engine.mirrorMu.Lock()
		h.engine.mirror.rename = os.Rename
		h.engine.mirrorMu.Unlock()
		h.eventually("everything is there", func() bool { return h.diff() == "" })
	})
}

// put2 is put for a mirror that cannot be written.
func (h *harness) put2(path string, body string) {
	h.t.Helper()
	if result, err := h.engine.Put(h.ctx, path, []byte(body), anything); err != nil || !result.MirrorPending {
		h.t.Fatalf("put %s: %+v, %v", path, result, err)
	}
}

func TestFilesAndFoldersThatSwapNames(t *testing.T) {
	toFolder := func(s *testserver.Server) error {
		return errors.Join(s.DeleteFile("x"), s.SetFileBody("x/y/a.md", []byte("in x")), s.SetFileBody("x/b.md", []byte("b")))
	}
	toFile := func(s *testserver.Server) error {
		return errors.Join(s.DeleteFile("x/y/a.md"), s.DeleteFile("x/y"), s.DeleteFile("x/b.md"), s.DeleteFile("x"), s.SetFileBody("x", []byte("file")))
	}
	h := newHarness(t, map[string]string{"x": "file", "other.md": "o"}, nil)
	for round := range 2 {
		for _, change := range []func(*testserver.Server) error{toFolder, toFile} {
			if err := change(h.server); err != nil {
				t.Fatal(err)
			}
			h.sync()
			h.requireEqual()
			// And in one replay after a reconnect.
			h.server.DropConnections()
		}
		if round == 0 {
			h.restart()
			h.requireEqual()
		}
	}

	// Changed while the engine was not running.
	h.stop()
	if err := toFolder(h.server); err != nil {
		t.Fatal(err)
	}
	h.start()
	h.sync()
	h.requireEqual()
}

func TestNamesThatDifferInCaseOrUnicodeForm(t *testing.T) {
	const nfc, nfd = "caf\u00e9.md", "cafe\u0301.md"
	folding := func(*os.Root) (NameRules, error) { return NameRules{FoldsCase: true, FoldsUnicode: true}, nil }
	for name, probe := range map[string]func(*os.Root) (NameRules, error){"native": nil, "folding": folding} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, map[string]string{"Note.md": "note", nfd: "coffee", "Dir/a.md": "a"}, func(cfg *Config) { cfg.ProbeNames = probe })
			for _, rename := range [][2]string{{"Note.md", "note.md"}, {nfd, nfc}, {"Dir/a.md", "dir/a.md"}} {
				if err := h.server.RenameFile(rename[0], rename[1]); err != nil {
					t.Fatal(err)
				}
			}
			h.sync()
			h.requireEqual()
			if h.read("note.md") != "note" || h.read(nfc) != "coffee" || h.read("dir/a.md") != "a" {
				t.Fatal("a renamed file has the wrong contents")
			}
			if status := h.engine.Status(); status.Collisions.Count != 0 {
				t.Fatalf("collisions after a rename: %+v", status.Collisions)
			}

			// Both names at the same time.
			h.setRemote("Note.md", "other")
			h.setRemote("DIR/A.md", "other a")
			h.sync()
			h.requireEqual()
			want := []string{"dir/a.md", "note.md"} // the second in byte order
			if h.engine.mirror.rules == (NameRules{}) {
				want = nil
			}
			var got []string
			for _, collision := range h.engine.Status().Collisions.List {
				got = append(got, collision.Path)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("collisions %q, want %q", got, want)
			}
			h.put("note.md", "changed")
			h.put("Note.md", "changed too")
			h.restart()
			h.requireEqual()

			// The name becomes free again.
			h.delete("Note.md")
			h.sync()
			h.requireEqual()
			if body, err := os.ReadFile(filepath.Join(h.engine.FilesDir(), "note.md")); err != nil || string(body) != "changed" {
				t.Fatalf("file under the real name: %q, %v", body, err)
			}
		})
	}
}

func TestUnicodeFormOfPaths(t *testing.T) {
	const nfc, nfd = "caf\u00e9/cr\u00e8me.md", "cafe\u0301/cre\u0300me.md"
	h := newHarness(t, map[string]string{nfd: "one"}, nil)
	if file, err := h.engine.Read(nfc); err != nil || string(file.Body) != "one" || file.Path != nfd {
		t.Fatalf("read the other form: %q %q, %v", file.Path, file.Body, err)
	}
	// Writing needs the exact path.
	for _, body := range []string{"", "one"} {
		var other *OtherNameError
		if _, err := h.engine.Put(h.ctx, nfc, []byte("two"), ifHash(body)); !errors.As(err, &other) || other.Existing != nfd {
			t.Fatalf("writing to the other form returned %v", err)
		}
	}
	if result, err := h.engine.Put(h.ctx, nfd, []byte("two"), ifHash("one")); err != nil || result.Path != nfd {
		t.Fatalf("write to %q, %v", result.Path, err)
	}
	// A new file has a composed name, in the folder that exists.
	if result, err := h.engine.Put(h.ctx, "caf\u00e9/e\u0301.md", []byte("x"), ifHash("")); err != nil || result.Path != "cafe\u0301/\u00e9.md" {
		t.Fatalf("new file at %q, %v", result.Path, err)
	}
	h.requireEqual()
}

// Two notes with the same text and names that look the same: when the one that a
// client has read disappears, its ETag must not work for the other one.
func TestWriteNeverHitsANoteWithASimilarName(t *testing.T) {
	const nfc, nfd = "caf\u00e9.md", "cafe\u0301.md"
	for _, names := range [][2]string{{nfc, nfd}, {nfd, nfc}, {"note.md", "Note.md"}} {
		h := newHarness(t, map[string]string{names[0]: "same", names[1]: "same"}, nil)
		// The daemon learns of it when it checks the write.
		var once sync.Once
		h.server.SetHook(on("ping", "", testserver.Fault{Before: func() {
			once.Do(func() {
				if err := h.server.DeleteFile(names[0]); err != nil {
					t.Error(err)
				}
			})
		}}))
		var other *OtherNameError
		if _, err := h.engine.Put(h.ctx, names[0], []byte("mine"), ifHash("same")); !errors.As(err, &other) || other.Existing != names[1] {
			t.Fatalf("%q: PUT returned %v", names[0], err)
		}
		if _, err := h.engine.Delete(h.ctx, names[0], ifHash("same")); !errors.As(err, &other) {
			t.Fatalf("%q: DELETE returned %v", names[0], err)
		}
		// Neither is a second note with that name created.
		if _, err := h.engine.Put(h.ctx, names[0], []byte("mine"), ifHash("")); !errors.As(err, &other) {
			t.Fatalf("%q: PUT of a new note returned %v", names[0], err)
		}
		if got := h.server.Contents(); len(got) != 1 || got[names[1]] != "same" {
			t.Fatalf("server has %s", brief(got))
		}
	}
}

func TestMirrorFailureAfterAnUpload(t *testing.T) {
	for _, echo := range []bool{true, false} {
		t.Run(fmt.Sprintf("echo=%v", echo), func(t *testing.T) {
			h := newHarness(t, map[string]string{"a.md": "old", "b.md": "old"}, nil)
			h.server.SetEcho(echo)
			fail := func(err error) {
				h.engine.mirrorMu.Lock()
				defer h.engine.mirrorMu.Unlock()
				h.engine.mirror.writeError = func(int64) error { return err }
			}
			fail(syscall.EACCES)
			result, err := h.engine.Put(h.ctx, "a.md", []byte("new"), anything)
			if err != nil || !result.MirrorPending || result.Hash != vaultcrypto.PlaintextHash([]byte("new")) {
				t.Fatalf("PUT returned %+v, %v", result, err)
			}
			if got := h.server.Contents()["a.md"]; got != "new" {
				t.Fatalf("server has %q", got)
			}
			if got := h.read("a.md"); got != "old" {
				t.Fatalf("mirror has %q", got)
			}
			fail(nil)
			h.eventually("the mirror is repaired", func() bool { return h.readOr("a.md", "") == "new" })
			h.sync()
			h.requireEqual()
		})
	}
}

func TestResumeAfterADisconnect(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "a", "b.md": "b", "c.md": "c", "dir/d.md": "d"}, func(cfg *Config) {
		cfg.RetryMin = 50 * time.Millisecond
	})
	h.server.DropConnections()
	h.eventually("the connection is gone", func() bool { return !h.engine.Status().Connected })
	var notReady *NotReadyError
	if _, err := h.engine.Put(h.ctx, "a.md", []byte("x"), anything); !errors.As(err, &notReady) || notReady.RetryAfter <= 0 {
		t.Fatalf("PUT while disconnected returned %v", err)
	}
	if got := h.read("a.md"); got != "a" {
		t.Fatalf("read while disconnected: %q", got)
	}

	h.setRemote("a.md", "a2")
	if err := errors.Join(h.server.DeleteFile("b.md"), h.server.RenameFile("dir/d.md", "e.md"), h.server.DeleteFile("dir")); err != nil {
		t.Fatal(err)
	}
	h.setRemote("new/n.md", "n")
	h.sync()
	h.requireEqual()
	h.requireConnections(2)
	if want := []string{"full=true", "full=false"}; !slices.Equal(h.connects(), want) {
		t.Fatalf("connections %v, want %v", h.connects(), want)
	}

	h.stop()
	if err := h.server.DeleteFile("a.md"); err != nil {
		t.Fatal(err)
	}
	h.start()
	h.sync()
	h.requireEqual()
}

func TestSupersededBodyIsNotStored(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "new"}, nil)
	if err := h.engine.install("a.md", 1, []byte("older")); err != nil {
		t.Fatal(err)
	}
	h.requireEqual()
}

func TestPeriodicFullListing(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "a"}, func(cfg *Config) { cfg.FullSyncInterval = 50 * time.Millisecond })
	// Something that no event told: a folder that is only known here.
	h.engine.mu.Lock()
	h.engine.setLocked("ghost", version{uid: 1, folder: true}, SourceSync)
	h.engine.mu.Unlock()
	h.eventually("the ghost is gone", func() bool {
		return !slices.ContainsFunc(h.engine.Entries(), func(entry Entry) bool { return entry.Path == "ghost" })
	})
	for _, connect := range h.connects() {
		if connect != "full=true" {
			t.Fatalf("connections %v", h.connects())
		}
	}
	h.sync()
	h.requireEqual()
}

// An entry that cannot be decoded can be about any note. It must not make one
// look deleted, and the change must not be skipped for good.
func TestUndecodableEntries(t *testing.T) {
	files := map[string]string{"a.md": "a", "b.md": "b", "c.md": "c"}
	saved := func(h *harness) int64 {
		h.engine.mu.Lock()
		defer h.engine.mu.Unlock()
		return h.engine.state.cursor
	}

	t.Run("full listing", func(t *testing.T) {
		h := newHarness(t, files, func(cfg *Config) { cfg.StartListingAge = time.Nanosecond })
		before := saved(h)
		h.stop()
		h.server.SetGarbled("b.md", true)
		h.setRemote("b.md", "b2")
		h.setRemote("c.md", "c2")
		if err := h.server.DeleteFile("a.md"); err != nil {
			t.Fatal(err)
		}
		h.start()
		h.sync()
		if a, b, c := h.readOr("a.md", ""), h.readOr("b.md", ""), h.readOr("c.md", ""); a != "a" || b != "b" || c != "c2" {
			t.Fatalf("a.md=%q b.md=%q c.md=%q", a, b, c)
		}
		if _, err := os.Stat(filepath.Join(h.engine.FilesDir(), "b.md")); err != nil {
			t.Fatal(err)
		}
		status := h.engine.Status()
		if saved(h) != before || status.Undecodable.Count != 1 || len(status.Undecodable.UIDs) != 1 || status.Undecodable.Error == "" {
			t.Fatalf("cursor %d, was %d; status %+v", saved(h), before, status)
		}

		// A resume starts before the entry, and has the deletion of a.md.
		h.server.DropConnections()
		h.eventually("a.md is deleted", func() bool { return h.readOr("a.md", "") == "" })
		h.sync()
		if h.read("b.md") != "b" || saved(h) != before || h.engine.Status().Undecodable.Count != 1 {
			t.Fatalf("b.md=%q cursor=%d", h.read("b.md"), saved(h))
		}
		if want := []string{"full=true", "full=true", "full=false"}; !slices.Equal(h.connects(), want) {
			t.Fatalf("connections %v, want %v", h.connects(), want)
		}

		// The next full listing is a normal one.
		h.server.SetGarbled("b.md", false)
		h.restart()
		h.requireEqual()
		if status := h.engine.Status(); status.Undecodable.Count != 0 || saved(h) != h.server.Version() {
			t.Fatalf("cursor %d, status %+v", saved(h), status)
		}
	})

	t.Run("live event", func(t *testing.T) {
		h := newHarness(t, files, nil)
		before := saved(h)
		h.server.SetGarbled("b.md", true)
		h.setRemote("b.md", "b2")
		h.setRemote("c.md", "c2")
		h.eventually("c.md is updated", func() bool { return h.readOr("c.md", "") == "c2" })
		if status := h.engine.Status(); saved(h) != before || status.Undecodable.Count != 1 {
			t.Fatalf("cursor %d, was %d; status %+v", saved(h), before, status)
		}
		h.put("d.md", "d") // writing goes on
		h.server.SetGarbled("b.md", false)
		h.server.DropConnections()
		h.eventually("b.md is updated", func() bool { return h.readOr("b.md", "") == "b2" })
		h.sync()
		h.requireEqual()
	})

	t.Run("again at the interval for full listings", func(t *testing.T) {
		server := newServer(t, files)
		server.SetGarbled("b.md", true)
		h := startHarness(t, server, func(cfg *Config) { cfg.FullSyncInterval = 300 * time.Millisecond })
		h.sync()
		if h.connections() != 1 || h.engine.Status().Undecodable.Count != 1 {
			t.Fatalf("%d connections, status %+v", h.connections(), h.engine.Status())
		}
		server.SetGarbled("b.md", false)
		h.eventually("b.md is there", func() bool { return h.readOr("b.md", "") == "b" })
		h.eventually("the problem is over", func() bool { return h.engine.Status().Undecodable.Count == 0 })
	})
}

func TestAllTrafficUsesOneConnection(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "a", "b.md": "b"}, nil)
	for i := range 20 {
		h.put(fmt.Sprintf("new/%d.md", i%7), fmt.Sprint("mine ", i))
		h.setRemote(fmt.Sprintf("theirs/%d.md", i%5), fmt.Sprint("theirs ", i))
		if i%4 == 0 {
			h.delete(fmt.Sprintf("new/%d.md", i%7))
		}
	}
	h.sync()
	h.requireEqual()
	h.requireConnections(1)
}

func TestConnectionBudget(t *testing.T) {
	server := newServer(t, map[string]string{"a.md": "a"})
	h := startHarness(t, server, func(cfg *Config) {
		cfg.RetryMin, cfg.RetryMax = time.Millisecond, time.Millisecond
		cfg.MaxConnections = 4
		cfg.ConnectionWindow = time.Hour
	})
	h.sync()
	server.SetHook(func(ev testserver.Event) testserver.Fault { return testserver.Fault{Drop: ev.Op == "init"} })
	server.DropConnections()
	exhausted := func() bool { return h.engine.Status().Connections.Exhausted }
	h.eventually("the budget is used up", exhausted)
	status := h.engine.Status()
	if status.Connections.Used != 4 || time.Until(status.Connections.NextAttempt) < 50*time.Minute || status.Connected {
		t.Fatalf("status %+v", status)
	}
	// A restart does not help.
	server.SetHook(nil)
	h.stop()
	h.start()
	h.eventually("the budget is still used up", exhausted)
	h.requireConnections(4)

	// Only time does.
	h.stop()
	h.cfg.ConnectionWindow = time.Second
	h.start()
	h.sync()
}

func TestBudgetWindow(t *testing.T) {
	at := func(seconds int) time.Time { return time.Unix(int64(1000+seconds), 0) }
	b := budget{max: 2, window: 10 * time.Second, pauseMax: time.Hour, file: filepath.Join(t.TempDir(), "connections.json")}
	for _, step := range []struct{ now, wait int }{{0, 0}, {4, 0}, {5, 5}, {9, 1}, {10, 0}, {11, 3}, {14, 0}, {40, 0}} {
		if got, _, _ := b.wait(at(step.now)); got != time.Duration(step.wait)*time.Second {
			t.Fatalf("at %d: wait %s, want %d s", step.now, got, step.wait)
		}
		if step.wait == 0 {
			b.take(at(step.now))
			if err := b.save(b.file); err != nil {
				t.Fatal(err)
			}
		}
	}

	loaded := budget{max: 1, window: b.window, file: b.file}
	loaded.load(at(41))
	if got, _, _ := loaded.wait(at(41)); got != 9*time.Second {
		t.Fatalf("wait %s after loading, want 9 s", got)
	}
	// Times in the future come from a clock that was wrong. They count as now.
	loaded = budget{max: 1, window: b.window, file: b.file}
	loaded.load(at(30))
	if got, _, _ := loaded.wait(at(30)); got != 10*time.Second {
		t.Fatalf("wait %s for connections in the future", got)
	}
}

func TestRejectedToken(t *testing.T) {
	server := newServer(t, map[string]string{"a.md": "a"})
	h := &harness{t: t, server: server, cfg: testConfig(t, server)}
	h.cfg.Token = "wrong"
	h.cfg.RetryMin, h.cfg.RetryMax, h.cfg.RefusedRetryMax = time.Millisecond, 100*time.Millisecond, 200*time.Millisecond
	h.start()
	if err := h.engine.WaitSynced(h.ctx); err == nil || !strings.Contains(err.Error(), "invalid token") {
		t.Fatalf("WaitSynced returned %v", err)
	}
	status := h.engine.Status()
	if !status.AuthRejected || !strings.Contains(status.LastError, "invalid token") || time.Until(status.Connections.NextAttempt) < 50*time.Millisecond {
		t.Fatalf("status %+v", status)
	}
	time.Sleep(250 * time.Millisecond)
	if got := h.connections(); got > 3 {
		t.Fatalf("%d connections in 250 ms", got)
	}
}

func TestInterruptedFirstSyncResumes(t *testing.T) {
	const count = 30
	files := make(map[string]string)
	for i := range count {
		files[fmt.Sprintf("%02d.md", i)] = fmt.Sprint("file ", i)
	}
	server := newServer(t, files)
	var mu sync.Mutex
	pulled := make(map[string]int)
	block := true
	server.SetHook(func(ev testserver.Event) testserver.Fault {
		mu.Lock()
		defer mu.Unlock()
		if ev.Op != "pull" {
			return testserver.Fault{}
		}
		if block && len(pulled) == 20 {
			return testserver.Fault{Silent: true}
		}
		pulled[ev.Path]++
		return testserver.Fault{}
	})
	h := startHarness(t, server, func(cfg *Config) { cfg.IndexInterval = 5 * time.Millisecond })
	index := filepath.Join(h.cfg.Dir, indexFileName)
	h.eventually("the index has the downloaded files", func() bool {
		var saved indexFile
		body, _ := os.ReadFile(index)
		_ = json.Unmarshal(body, &saved)
		n := 0
		for _, entry := range saved.Entries {
			if entry.Mirror != nil {
				n++
			}
		}
		return len(saved.Entries) == count && n == 20
	})
	// A crash leaves only what is on disk now.
	saved, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	h.stop()
	if err := os.WriteFile(index, saved, 0o600); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	block = false
	mu.Unlock()

	h.start()
	h.sync()
	h.requireEqual()
	mu.Lock()
	defer mu.Unlock()
	for path, n := range pulled {
		if n != 1 {
			t.Fatalf("%s was downloaded %d times", path, n)
		}
	}
}

func TestIndexOfEarlierVersions(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "a", "dir/b.md": "b", "empty.md": ""}, nil)
	h.stop()
	name := filepath.Join(h.cfg.Dir, indexFileName)
	body, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	var index map[string]any
	if err := json.Unmarshal(body, &index); err != nil {
		t.Fatal(err)
	}
	index["schema_version"] = 1
	for _, entry := range index["entries"].([]any) {
		delete(entry.(map[string]any), "mirror")
	}
	if body, err = json.Marshal(index); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, body, 0o600); err != nil {
		t.Fatal(err)
	}
	pulls := h.countOps("pull")
	h.start()
	h.sync()
	h.requireEqual()
	if pulls() != 0 {
		t.Fatalf("%d downloads after the migration", pulls())
	}
}

func TestFileOverTheServerLimit(t *testing.T) {
	server, err := testserver.New(testserver.Options{PerFileMax: 100})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Close)
	h := startHarness(t, server, nil)
	h.sync()
	sent := h.countOps("push")
	var tooLarge *TooLargeError
	if _, err := h.engine.Put(h.ctx, "dir/big.md", make([]byte, 90), anything); !errors.As(err, &tooLarge) || tooLarge.Limit != 100 {
		t.Fatalf("PUT returned %v", err)
	}
	if sent() != 0 {
		t.Fatal("something was sent")
	}
	h.put("dir/small.md", strings.Repeat("x", 70))
	h.requireEqual()
}

func TestObserver(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "a", "b.md": "b"}, nil)
	h.takeChanges(Change{Path: "a.md", Source: SourceSync}, Change{Path: "b.md", Source: SourceSync})
	for _, echo := range []bool{true, false} {
		h.server.SetEcho(echo)
		h.put("a.md", fmt.Sprint("mine ", echo))
		h.takeChanges(Change{Path: "a.md", Source: SourceAPI})
		h.put("c.md", "c")
		h.takeChanges(Change{Path: "c.md", Source: SourceAPI})
		h.delete("c.md")
		h.takeChanges(Change{Path: "c.md", Deleted: true, Source: SourceAPI})
		if err := h.server.RenameFile("b.md", "B2.md"); err != nil {
			t.Fatal(err)
		}
		h.takeChanges(Change{Path: "B2.md", Source: SourceSync}, Change{Path: "b.md", Deleted: true, Source: SourceSync})
		if err := h.server.RenameFile("B2.md", "b.md"); err != nil {
			t.Fatal(err)
		}
		h.takeChanges(Change{Path: "B2.md", Deleted: true, Source: SourceSync}, Change{Path: "b.md", Source: SourceSync})
	}
}

func TestLogsContainNoSecrets(t *testing.T) {
	var logs lockedBuffer
	h := newHarness(t, map[string]string{"a.md": "remote body"}, func(cfg *Config) {
		cfg.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
	h.put("b.md", "local body")
	h.stop()
	text := logs.String()
	if !strings.Contains(text, "websocket send") || !strings.Contains(text, "[redacted]") {
		t.Fatalf("the messages are not logged:\n%s", text)
	}
	for _, secret := range []string{h.cfg.Token, h.cfg.Vault.KeyHash, h.cfg.Vault.EncryptionKey, "remote body", "local body"} {
		if strings.Contains(text, secret) {
			t.Fatalf("the logs contain %q", secret)
		}
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestOldEventsAreIgnored(t *testing.T) {
	st := newState(NameRules{})
	e := &Engine{state: st, workerWake: make(chan struct{}, 1)}
	e.setLocked("a.md", version{uid: 10, hash: "ten"}, SourceSync)
	e.setLocked("gone.md", version{uid: 10, deleted: true}, SourceSync)
	for _, path := range []string{"a.md", "gone.md"} {
		push := pushOf(path, 9, "nine")
		e.applyLocked(push)
		if got := st.entries[path].remote; got.uid != 10 {
			t.Fatalf("%s went back to %+v", path, got)
		}
	}
	e.applyLocked(pushOf("gone.md", 11, "eleven"))
	if !st.entries["gone.md"].remote.isFile() {
		t.Fatal("a newer event was ignored")
	}
}

func TestRetryDelay(t *testing.T) {
	for attempt, want := range map[int]time.Duration{0: 2, 1: 2, 2: 4, 3: 8, 4: 10, 20: 10, 1000: 10} {
		if got := retryDelay(attempt, 2*time.Second, 10*time.Second); got != want*time.Second {
			t.Errorf("retryDelay(%d)=%s want %s", attempt, got, want*time.Second)
		}
	}
}

var errStale = errors.New("stale")

func pushOf(path string, uid int64, hash string) remotelist.Push {
	return remotelist.Push{Entry: remotelist.Entry{Path: path, UID: uid, Hash: hash, Size: 1}, Cursor: uid}
}

func anything(*Version) error { return nil }

// ifHash accepts only the version with that body, or a new file for "".
func ifHash(body string) Check {
	return func(current *Version) error {
		if body == "" && current == nil || body != "" && current != nil && current.Hash == vaultcrypto.PlaintextHash([]byte(body)) {
			return nil
		}
		return errStale
	}
}

func on(op string, path string, fault testserver.Fault) testserver.Hook {
	return func(ev testserver.Event) testserver.Fault {
		if ev.Op == op && ev.Path == path {
			return fault
		}
		return testserver.Fault{}
	}
}

type harness struct {
	t      *testing.T
	server *testserver.Server
	cfg    Config
	engine *Engine
	ctx    context.Context

	mu      sync.Mutex
	changes []Change
	actions []string
	pushing func() // called right before a change is sent
}

func newServer(t *testing.T, files map[string]string) *testserver.Server {
	t.Helper()
	bodies := make(map[string][]byte)
	for path, body := range files {
		bodies[path] = []byte(body)
	}
	server, err := testserver.New(testserver.Options{InitialFiles: bodies})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Close)
	return server
}

// testConfig does not make tests wait for retries.
func testConfig(t *testing.T, server *testserver.Server) Config {
	return Config{
		Dir:            filepath.Join(t.TempDir(), "cache"),
		Token:          server.Token(),
		Vault:          server.VaultState("engine-test"),
		RetryMin:       5 * time.Millisecond,
		RetryMax:       50 * time.Millisecond,
		FileRetryMin:   20 * time.Millisecond,
		FileRetryMax:   100 * time.Millisecond,
		RetrySlowMax:   50 * time.Millisecond,
		MaxConnections: 1000,
	}
}

func startHarness(t *testing.T, server *testserver.Server, configure func(*Config)) *harness {
	t.Helper()
	h := &harness{t: t, server: server, cfg: testConfig(t, server)}
	if configure != nil {
		configure(&h.cfg)
	}
	h.start()
	return h
}

// newHarness returns an engine that is up to date with a new server.
func newHarness(t *testing.T, files map[string]string, configure func(*Config)) *harness {
	t.Helper()
	h := startHarness(t, newServer(t, files), configure)
	h.sync()
	return h
}

func (h *harness) start() {
	h.t.Helper()
	cfg := h.cfg
	cfg.Observer = func(changes []Change) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.changes = append(h.changes, changes...)
	}
	cfg.Action = func(action string, args ...any) {
		h.mu.Lock()
		pushing := h.pushing
		if action == "connect" {
			h.actions = append(h.actions, fmt.Sprintf("full=%v", args[1]))
		}
		h.mu.Unlock()
		if action == "push" && pushing != nil {
			pushing()
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	engine := New(cfg)
	if err := engine.Start(ctx); err != nil {
		cancel()
		h.t.Fatalf("start: %v", err)
	}
	h.ctx, h.engine = ctx, engine
	h.t.Cleanup(func() {
		_ = engine.Close()
		cancel()
		makeWritable(cfg.Dir)
		makeWritable(engine.FilesDir())
	})
}

func (h *harness) stop() {
	h.t.Helper()
	if err := h.engine.Close(); err != nil {
		h.t.Fatalf("close: %v", err)
	}
}

func (h *harness) restart() {
	h.t.Helper()
	h.stop()
	h.start()
	h.sync()
}

func (h *harness) sync() {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(h.ctx, 10*time.Second)
	defer cancel()
	if err := h.engine.WaitSynced(ctx); err != nil {
		h.t.Fatalf("wait for the mirror: %v, status %+v", err, h.engine.Status())
	}
}

func (h *harness) eventually(what string, ok func() bool) {
	h.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			h.t.Fatalf("timeout: %s, status %+v", what, h.engine.Status())
		}
	}
}

func (h *harness) setRemote(path string, body string) {
	if err := h.server.SetFileBody(path, []byte(body)); err != nil {
		h.t.Errorf("remote change of %s: %v", path, err)
	}
}

func (h *harness) put(path string, body string) {
	h.t.Helper()
	if result, err := h.engine.Put(h.ctx, path, []byte(body), anything); err != nil || result.MirrorPending {
		h.t.Fatalf("put %s: %+v, %v", path, result, err)
	}
	if got := h.read(path); got != body {
		h.t.Fatalf("%s is %q after writing %q", path, got, body)
	}
}

func (h *harness) delete(path string) {
	h.t.Helper()
	if _, err := h.engine.Delete(h.ctx, path, anything); err != nil {
		h.t.Fatalf("delete %s: %v", path, err)
	}
}

func (h *harness) read(path string) string {
	h.t.Helper()
	file, err := h.engine.Read(path)
	if err != nil {
		h.t.Fatalf("read %s: %v", path, err)
	}
	return string(file.Body)
}

func (h *harness) readOr(path string, fallback string) string {
	file, err := h.engine.Read(path)
	if err != nil {
		return fallback
	}
	return string(file.Body)
}

func (h *harness) connections() int {
	accepted, _ := h.server.Connections()
	return accepted
}

func (h *harness) requireConnections(want int) {
	h.t.Helper()
	if got := h.connections(); got != want {
		h.t.Fatalf("%d connections, want %d", got, want)
	}
}

func (h *harness) connects() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.actions)
}

// countOps installs a hook that counts requests of one kind.
func (h *harness) countOps(op string) func() int {
	var mu sync.Mutex
	n := 0
	h.server.SetHook(func(ev testserver.Event) testserver.Fault {
		mu.Lock()
		defer mu.Unlock()
		if ev.Op == op {
			n++
		}
		return testserver.Fault{}
	})
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return n
	}
}

// takeChanges waits for these changes, in any order, and no others.
func (h *harness) takeChanges(want ...Change) {
	h.t.Helper()
	h.sync()
	compare := func(a, b Change) int { return strings.Compare(a.Path, b.Path) }
	slices.SortFunc(want, compare)
	var got []Change
	h.eventually("the observer is told", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		got = slices.Clone(h.changes)
		if len(got) >= len(want) {
			h.changes = nil
			return true
		}
		return false
	})
	slices.SortStableFunc(got, compare)
	if !slices.Equal(got, want) {
		h.t.Fatalf("changes %v, want %v", got, want)
	}
}

// requireEqual checks that the server, the state and the files on disk agree.
func (h *harness) requireEqual() {
	h.t.Helper()
	if diff := h.diff(); diff != "" {
		h.t.Fatal(diff)
	}
}

func (h *harness) diff() string {
	server := h.server.Contents()
	engine := make(map[string]string)
	onDisk := make(map[string]string)
	for _, entry := range h.engine.Entries() {
		if entry.Folder {
			engine[entry.Path+"/"] = ""
			continue
		}
		file, err := h.engine.Read(entry.Path)
		if err != nil || file.Hash != entry.Hash || int64(len(file.Body)) != entry.Size {
			return fmt.Sprintf("read %s: %v, entry %+v", entry.Path, err, entry)
		}
		engine[entry.Path] = string(file.Body)
		h.engine.mu.Lock()
		side := h.engine.state.entries[entry.Path].copy.side
		h.engine.mu.Unlock()
		if !side {
			onDisk[h.diskKey(entry.Path)] = string(file.Body)
		}
	}
	if !reflect.DeepEqual(server, engine) {
		return fmt.Sprintf("the server has %s\nthe engine has %s", brief(server), brief(engine))
	}

	files := make(map[string]string)
	err := filepath.WalkDir(h.engine.FilesDir(), func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(h.engine.FilesDir(), name)
		if err != nil {
			return err
		}
		if entry.IsDir() {
			children, err := os.ReadDir(name)
			if rel != "." && len(children) == 0 {
				files[rel+"/"] = "empty folder"
			}
			return err
		}
		body, err := os.ReadFile(name)
		files[h.diskKey(filepath.ToSlash(rel))] = string(body)
		return err
	})
	if err != nil {
		return err.Error()
	}
	if !reflect.DeepEqual(files, onDisk) {
		return fmt.Sprintf("files on disk %s\nwant %s", brief(files), brief(onDisk))
	}
	return ""
}

// diskKey allows for a folder that was renamed in letter case only, which can
// keep its old name on disk until the next scan. The name of a file must be exact.
func (h *harness) diskKey(name string) string {
	base := path.Base(name)
	if h.engine.mirror.rules.AltersUnicode {
		base = norm.NFC.String(base)
	}
	return h.engine.mirror.rules.key(path.Dir(name)) + "/" + base
}

func brief(contents map[string]string) string {
	var out []string
	for path, body := range contents {
		out = append(out, fmt.Sprintf("%q: %.20q", path, body))
	}
	slices.Sort(out)
	return strings.Join(out, ", ")
}

// The server counts encrypted bytes. The index of an earlier version can have such a
// size for the mirror too.
func TestSizesAreThoseOfTheFiles(t *testing.T) {
	server := newServer(t, map[string]string{"a.md": "alpha", "empty.md": ""})
	server.SetHook(func(ev testserver.Event) testserver.Fault {
		if ev.Op == "pull" {
			return testserver.Fault{Reply: `{"err":"boom"}`}
		}
		return testserver.Fault{}
	})
	h := startHarness(t, server, nil)
	h.eventually("the listing is known", func() bool { return len(h.engine.Entries()) == 2 })
	sizes := func(hashed bool) {
		t.Helper()
		for _, entry := range h.engine.Entries() {
			if want := map[string]int64{"a.md": 5, "empty.md": 0}[entry.Path]; entry.Size != want || (entry.Hash != "") != hashed {
				t.Fatalf("%+v, want size %d", entry, want)
			}
		}
	}
	sizes(false)
	server.SetHook(nil)
	h.sync()
	h.eventually("all is downloaded", func() bool { return h.engine.Status().Unavailable.Count == 0 })
	sizes(true)

	h.stop()
	name := filepath.Join(h.cfg.Dir, indexFileName)
	body, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	var index indexFile
	if err := json.Unmarshal(body, &index); err != nil {
		t.Fatal(err)
	}
	for i := range index.Entries {
		index.Entries[i].Size += 28
		index.Entries[i].Mirror.Size += 28
	}
	if body, err = json.Marshal(index); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, body, 0o600); err != nil {
		t.Fatal(err)
	}
	h.start()
	h.sync()
	sizes(true)
	h.requireEqual()
}

// The server closes a connection on which it gets no messages, whatever it sends.
func TestKeepaliveDuringAStreamOfChanges(t *testing.T) {
	const idle = 400 * time.Millisecond
	server, err := testserver.New(testserver.Options{IdleClose: idle, InitialFiles: map[string][]byte{"a.md": []byte("a")}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Close)
	h := startHarness(t, server, func(cfg *Config) { cfg.KeepaliveInterval = idle / 5 })
	h.sync()
	pulls := h.countOps("pull")
	for started := time.Now(); time.Since(started) < 3*idle; time.Sleep(idle / 40) {
		h.setRemote("a.md", "a") // a new version with the same contents needs no download
	}
	if pulls() != 0 {
		t.Fatalf("%d downloads", pulls())
	}
	h.requireConnections(1)
	h.requireEqual()
}

func TestKeepaliveDuringADownload(t *testing.T) {
	const interval = 20 * time.Millisecond
	h := newHarness(t, map[string]string{"a.md": "old"}, func(cfg *Config) { cfg.KeepaliveInterval = interval })
	pings := make(chan int, 1)
	h.server.SetHook(on("pull", "a.md", testserver.Fault{MidPull: func() {
		time.Sleep(10 * interval)
		h.engine.mu.Lock()
		s := h.engine.session
		h.engine.mu.Unlock()
		s.mu.Lock()
		defer s.mu.Unlock()
		pings <- len(s.pongs)
	}}))
	h.setRemote("a.md", "new")
	if n := <-pings; n < 2 {
		t.Fatalf("%d pings during the download", n)
	}
	h.sync()
	h.requireEqual()
	h.requireConnections(1)
}
