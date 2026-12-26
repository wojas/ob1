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
)

func TestKeysOfAppendsAfterARestart(t *testing.T) {
	const text, key = "- secret entry", "k secret"
	for _, tc := range []struct {
		name  string
		path  string
		fault testserver.Fault
		then  string // what another device writes
		want  string
		err   error
	}{
		{"stored", "a.md", testserver.Fault{LoseReply: true}, "", "a\n" + text, nil},
		{"not stored", "a.md", testserver.Fault{Drop: true}, "", "a\n" + text, nil},
		{"confirmed", "a.md", testserver.Fault{}, "", "a\n" + text, nil},
		{"confirmed, and changed since", "a.md", testserver.Fault{}, "x", "x", nil},
		{"stored, and changed since", "a.md", testserver.Fault{LoseReply: true}, "x", "x", ErrUnresolved},
		{"not stored, and changed since", "a.md", testserver.Fault{Drop: true}, text, text, ErrUnresolved},
		{"stored in a new note", "new.md", testserver.Fault{LoseReply: true}, "", text, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, map[string]string{"a.md": "a"}, nil)
			var once sync.Once
			h.server.SetHook(func(ev testserver.Event) (fault testserver.Fault) {
				if ev.Op == "chunk" {
					once.Do(func() { fault = tc.fault })
				}
				return fault
			})
			opts := AppendOptions{Key: key}
			_, err := h.engine.Append(h.ctx, tc.path, []byte(text), opts, anything)
			var unknown *UnknownOutcomeError
			if confirmed := !tc.fault.Drop && !tc.fault.LoseReply; confirmed != (err == nil) || !confirmed && !errors.As(err, &unknown) {
				t.Fatalf("append: %v", err)
			}

			name := filepath.Join(h.cfg.Dir, "keys.json")
			body, err := os.ReadFile(name)
			must(t, err)
			if strings.Contains(string(body), "secret") {
				t.Fatalf("the file has text of the note or the key: %s", body)
			}
			if info, err := os.Stat(name); err != nil || info.Mode().Perm() != 0o600 {
				t.Fatalf("mode of the file: %v, %v", info.Mode(), err)
			}

			h.stop()
			if tc.then != "" {
				h.setRemote(tc.path, tc.then)
			}
			h.start()
			h.sync()
			for range 2 {
				result, err := h.engine.Append(h.ctx, tc.path, []byte(text), opts, anything)
				if !errors.Is(err, tc.err) {
					t.Fatalf("repeated append: %+v, %v", result, err)
				}
				h.requireRemote(tc.path, tc.want)
			}
			if _, err := h.engine.Append(h.ctx, tc.path, []byte("other"), opts, anything); !errors.Is(err, ErrKeyReused) {
				t.Fatalf("other text: %v", err)
			}
			if _, err := h.engine.Append(h.ctx, "b.md", []byte(text), opts, anything); !errors.Is(err, ErrKeyReused) {
				t.Fatalf("other path: %v", err)
			}
			if _, err := h.engine.Keys().Find(key, "edit", "x"); !errors.Is(err, ErrKeyReused) {
				t.Fatalf("other operation: %v", err)
			}
			h.requireRemote(tc.path, tc.want)
		})
	}
}

// A change that was refused, or not sent, leaves the key free.
func TestKeyOfARefusedAppend(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "a"}, nil)
	opts := AppendOptions{Key: "k"}
	h.server.SetHook(on("push", "a.md", testserver.Fault{Reply: `{"err":"boom"}`}))
	if _, err := h.engine.Append(h.ctx, "a.md", []byte("b"), opts, anything); err == nil {
		t.Fatal("the append was not refused")
	}
	h.server.SetHook(nil)
	if _, err := h.engine.Append(h.ctx, "a.md", []byte("b"), opts, ifHash("other")); !errors.Is(err, errStale) {
		t.Fatalf("stale: %v", err)
	}
	h.append("a.md", "c", opts)
	h.requireRemote("a.md", "a\nc")
}

func TestKeyThatCannotBeSaved(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "a"}, nil)
	h.engine.keys.name = filepath.Join(t.TempDir(), "missing", "keys.json")
	if _, err := h.engine.Append(h.ctx, "a.md", []byte("b"), AppendOptions{Key: "k"}, anything); !errors.Is(err, ErrKeyNotSaved) {
		t.Fatalf("append: %v", err)
	}
	h.requireRemote("a.md", "a")
	h.append("a.md", "b", AppendOptions{})
}

func TestCorruptKeysAreSetAside(t *testing.T) {
	for _, body := range []string{"", "{", `{"schema_version": 99}`} {
		h := newHarness(t, map[string]string{"a.md": "a"}, nil)
		h.stop()
		name := filepath.Join(h.cfg.Dir, "keys.json")
		must(t, os.WriteFile(name, []byte(body), 0o600))
		h.start()
		h.sync()
		aside, _ := filepath.Glob(name + ".corrupt-*")
		if len(aside) != 1 {
			t.Fatalf("%q: set aside: %v", body, aside)
		}
		if kept, err := os.ReadFile(aside[0]); err != nil || string(kept) != body {
			t.Fatalf("kept %q, %v", kept, err)
		}
		h.append("a.md", "b", AppendOptions{Key: "k"})
	}
}

func TestKeysAreForgotten(t *testing.T) {
	k := &Keys{name: filepath.Join(t.TempDir(), "keys.json")}
	record := func(i int) KeyRecord { return KeyRecord{Operation: "append", Request: fmt.Sprint(i)} }
	for i := range maxKeys + 10 {
		must(t, k.Begin(fmt.Sprint(i), record(i)))
	}
	for i, want := range map[int]bool{9: false, 10: true, maxKeys + 9: true} {
		if found, err := k.Find(fmt.Sprint(i), "append", fmt.Sprint(i)); err != nil || (found != nil) != want {
			t.Fatalf("key %d: %v, %v", i, found, err)
		}
	}
	if len(k.records) != maxKeys {
		t.Fatalf("%d records", len(k.records))
	}
	k.records[0].At = time.Now().Add(-keyLifetime)
	if found, err := k.Find("10", "append", "10"); found != nil || err != nil {
		t.Fatalf("an old key: %v, %v", found, err)
	}
	if err := k.Begin("11", record(12)); !errors.Is(err, ErrKeyReused) {
		t.Fatalf("a reused key: %v", err)
	}
}
