package syncengine

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/wojas/ob1/internal/testserver"
)

func TestStateOfTheMirror(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "a"}, func(cfg *Config) { cfg.StaleAfter = 300 * time.Millisecond })
	is := func(want State) func() bool {
		return func() bool { state, _ := h.engine.State(); return state == want }
	}
	h.eventually("live", is(StateLive))
	_, before := h.engine.State()

	refuse := func(op string) testserver.Hook {
		return func(ev testserver.Event) testserver.Fault { return testserver.Fault{Drop: ev.Op == op} }
	}
	h.server.SetHook(refuse("init"))
	h.server.DropConnections()
	h.eventually("offline", is(StateOffline))
	h.eventually("stale", is(StateStale))
	if _, last := h.engine.State(); time.Since(last) < 300*time.Millisecond || last.Before(before) {
		t.Fatalf("stale, with the last sync at %s", last)
	}

	// The time survives a restart without a connection, and so do the files.
	h.stop()
	h.start()
	if state, last := h.engine.State(); state != StateStale || last.Before(before) {
		t.Fatalf("after a restart: %s, last sync %s", state, last)
	}
	if h.read("a.md") != "a" {
		t.Fatal("cannot read without a connection")
	}
	if _, err := h.engine.Read("other.md"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a file that does not exist: %v", err)
	}
	if status := h.engine.Status(); status.InitialSync || status.LastFullSync.IsZero() || status.Cursor == 0 {
		t.Fatalf("status %+v", status)
	}

	pulling := make(chan struct{})
	h.server.SetHook(on("pull", "a.md", testserver.Fault{Before: func() { <-pulling }}))
	h.setRemote("a.md", "b")
	h.eventually("syncing", is(StateSyncing))
	close(pulling)
	h.eventually("live again", is(StateLive))
	if h.read("a.md") != "b" {
		t.Fatal("live, but not up to date")
	}
}

func TestFirstRunWithoutAMirror(t *testing.T) {
	server := newServer(t, map[string]string{"a.md": "a", "b.md": "b"})
	server.SetHook(func(ev testserver.Event) testserver.Fault { return testserver.Fault{Drop: ev.Op == "init"} })
	h := startHarness(t, server, nil)
	h.eventually("offline", func() bool { state, _ := h.engine.State(); return state == StateOffline })
	var initial *InitialSyncError
	if _, err := h.engine.Read("a.md"); !errors.As(err, &initial) || initial.RetryAfter <= 0 {
		t.Fatalf("read: %v", err)
	}
	if err := h.engine.Available(false); !errors.As(err, &initial) {
		t.Fatalf("listing: %v", err)
	}
	h.stop()
	h.start()
	if err := h.engine.Available(false); !errors.As(err, &initial) {
		t.Fatalf("listing after a restart: %v", err)
	}

	// With the listing but not all bodies, only questions about all bodies fail.
	pulling := make(chan struct{})
	server.SetHook(on("pull", "b.md", testserver.Fault{Before: func() { <-pulling }}))
	h.eventually("a.md is there", func() bool { return h.readOr("a.md", "") == "a" })
	if err := h.engine.Available(false); err != nil {
		t.Fatal(err)
	}
	if err := h.engine.Available(true); !errors.As(err, &initial) || !h.engine.Status().InitialSync {
		t.Fatalf("all bodies: %v", err)
	}
	close(pulling)
	h.sync()
	if err := h.engine.Available(true); err != nil || h.engine.Status().InitialSync {
		t.Fatalf("after the first sync: %v", err)
	}
}

// Every error reply to init that the protocol notes know counts as a rejected
// token.
func TestRefusedConnectionStates(t *testing.T) {
	for _, reply := range append([]string{`{"res":"err"}`}, testserver.ErrorReplies...) {
		t.Run(reply, func(t *testing.T) {
			h := newHarness(t, map[string]string{"a.md": "a"}, nil)
			h.server.SetHook(func(ev testserver.Event) testserver.Fault {
				if ev.Op == "init" {
					return testserver.Fault{Reply: reply}
				}
				return testserver.Fault{}
			})
			h.server.DropConnections()
			h.eventually("rejected", func() bool { state, _ := h.engine.State(); return state == StateAuthRejected })
			var notReady *NotReadyError
			if _, err := h.engine.Put(h.ctx, "a.md", []byte("x"), anything); !errors.As(err, &notReady) || !notReady.AuthRejected {
				t.Fatalf("PUT returned %v", err)
			}
			if h.read("a.md") != "a" {
				t.Fatal("cannot read any more")
			}
			if strings.Contains(reply, "boom") && !strings.Contains(h.engine.Status().LastError, "boom") {
				t.Fatalf("status %+v", h.engine.Status())
			}
			h.server.SetHook(nil)
			h.eventually("live", func() bool { state, _ := h.engine.State(); return state == StateLive })
		})
	}
}

// The server can repeat what it got, and errors end up in logs and in the status.
func TestInitReplyWithCredentials(t *testing.T) {
	server := newServer(t, nil)
	keyHash := server.VaultState("").KeyHash
	for _, reply := range []string{
		`{"op":"init","token":"` + server.Token() + `","keyhash":"` + keyHash + `"}`,
		`{"err":"bad token ` + server.Token() + ` or key ` + keyHash + `"}`,
	} {
		server.SetHook(func(ev testserver.Event) testserver.Fault {
			if ev.Op == "init" {
				return testserver.Fault{Reply: reply}
			}
			return testserver.Fault{}
		})
		h := startHarness(t, server, nil)
		h.eventually("it fails", func() bool { return h.engine.Status().LastError != "" })
		if text := h.engine.Status().LastError; strings.Contains(text, server.Token()) || strings.Contains(text, keyHash) || !strings.Contains(text, "token") {
			t.Fatalf("last error: %s", text)
		}
	}
}

func TestRefusedByHTTPStatus(t *testing.T) {
	for status, auth := range map[int]bool{401: true, 403: true, 404: false, 429: false} {
		web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		defer web.Close()
		h := startHarness(t, newServer(t, nil), func(cfg *Config) { cfg.Vault.Host = strings.TrimPrefix(web.URL, "http://") })
		h.eventually("refused", func() bool { return h.engine.Status().LastError != "" })
		if got := h.engine.Status(); got.AuthRejected != auth || !strings.Contains(got.LastError, strconv.Itoa(status)) {
			t.Fatalf("HTTP status %d: %+v", status, got)
		}
	}
}
