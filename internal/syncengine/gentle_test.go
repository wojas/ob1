package syncengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/wojas/ob1/internal/testserver"
)

// These tests are about how much the server has to bear in each kind of failure. The
// letters are those of the table in doc/running-as-a-service.md. They run with one
// millisecond for a second of the real settings, see scaled, and compare what the server
// has seen with a ceiling. The ceilings leave room for a slow machine.

const (
	second = time.Millisecond
	minute = 60 * second
	hour   = 60 * minute
)

// flapping is the ceiling for connections in 100 minutes in which none of them lasts: 11 in
// the first 6 minutes, with waits of 2 s to 1 min; 3 with waits of 2, 4 and 8 min; then one
// in 10 min.
const flapping = 23

// refusals is the ceiling for 100 minutes in which the server refuses every connection: at
// 0, 1, 3, 7, 15, 31 and 63 minutes.
const refusals = 7

// scaled has the default times that decide about traffic, 1000 times as short. Those that
// only end something that hangs keep their defaults, unless a test is about them.
func scaled(cfg *Config) {
	cfg.RetryMin, cfg.RetryMax, cfg.RetrySlowMax, cfg.RefusedRetryMax = 2*second, minute, 10*minute, hour
	cfg.StableAfter = 5 * minute
	cfg.MaxConnections, cfg.ConnectionWindow = 12, 10*minute
	cfg.FileRetryMin, cfg.FileRetryMax = minute, hour
	cfg.KeepaliveInterval = 20 * second
	cfg.ScanInterval = 5 * minute
	cfg.IndexInterval = 5 * second
}

func manyFiles(n int) map[string]string {
	files := make(map[string]string)
	for i := range n {
		files[fmt.Sprintf("dir%d/%02d.md", i%3, i)] = fmt.Sprint("file ", i)
	}
	return files
}

// within fails the test if the server has seen more than the ceiling since before. One ping
// for each KeepaliveInterval makes 3 a "minute"; the ceilings have 5.
func (h *harness) within(before testserver.Traffic, ceiling testserver.Traffic) {
	h.t.Helper()
	requireWithin(h.t, h.server, before, ceiling)
}

func requireWithin(t *testing.T, server *testserver.Server, before testserver.Traffic, ceiling testserver.Traffic) {
	t.Helper()
	now := server.Traffic()
	got := testserver.Traffic{
		Attempts:     now.Attempts - before.Attempts,
		FullListings: now.FullListings - before.FullListings,
		Resumes:      now.Resumes - before.Resumes,
		Pings:        now.Pings - before.Pings,
		Pulls:        now.Pulls - before.Pulls,
		Pushes:       now.Pushes - before.Pushes,
		Chunks:       now.Chunks - before.Chunks,
	}
	t.Logf("the server has seen %+v", got)
	if got.Attempts > ceiling.Attempts || got.FullListings > ceiling.FullListings || got.Pulls > ceiling.Pulls ||
		got.Pushes > ceiling.Pushes || got.Chunks > ceiling.Chunks || got.Pings > ceiling.Pings {
		t.Fatalf("that is more than %+v", ceiling)
	}
}

// kill ends the engine as SIGKILL does: nothing is written after it.
func (h *harness) kill() {
	h.t.Helper()
	e := h.engine
	e.mu.Lock()
	e.closing = true // so that Close does nothing
	e.mu.Unlock()
	e.cancel()
	e.running.Wait()
	close(e.stopping)
	<-e.notified
	_ = e.mirror.close()
}

// startFails starts an engine that has to refuse that.
func (h *harness) startFails(want string) {
	h.t.Helper()
	engine := New(h.cfg)
	if err := engine.Start(context.Background()); err == nil || !strings.Contains(err.Error(), want) {
		_ = engine.Close()
		h.t.Fatalf("start: %v, want %q", err, want)
	}
}

func (h *harness) waitForState(want State) {
	h.t.Helper()
	h.eventually(string(want), func() bool { return h.engine.Status().State == want })
}

// skipIfRoot is for tests that take away the permission to write.
func skipIfRoot(t *testing.T) {
	if os.Geteuid() <= 0 {
		t.Skip("the mode of a folder does not stop this user")
	}
}

// lockDir takes away the permission to write to a folder, as a stand-in for a full disk
// under the state of ob1. The result gives it back.
func lockDir(t *testing.T, name string) (unlock func()) {
	t.Helper()
	unlock = func() { _ = os.Chmod(name, 0o700) }
	must(t, os.Chmod(name, 0o500))
	t.Cleanup(unlock)
	return unlock
}

// a. The network drops every connection.
func TestGentleWhenConnectionsDrop(t *testing.T) {
	for _, early := range []bool{false, true} {
		t.Run(fmt.Sprintf("before the listing is complete=%v", early), func(t *testing.T) {
			t.Parallel()
			server := newServer(t, manyFiles(5))
			server.SetHook(func(ev testserver.Event) testserver.Fault {
				if ev.Op == "replay" && !early {
					time.AfterFunc(5*second, server.DropConnections)
				}
				return testserver.Fault{Drop: ev.Op == "replay" && early}
			})
			h := startHarness(t, server, scaled)
			time.Sleep(100 * minute)
			status := h.engine.Status()
			if !strings.Contains(status.Connections.Reason, "ended early") || status.Connections.NextAttempt.IsZero() {
				t.Fatalf("status %+v", status)
			}
			if early {
				// Each connection starts the listing again, as nothing is known yet.
				h.within(testserver.Traffic{}, testserver.Traffic{Attempts: flapping, FullListings: flapping})
				return
			}
			// One listing, and each file once. A pull that is cut off is repeated once.
			h.within(testserver.Traffic{}, testserver.Traffic{Attempts: flapping, FullListings: 1, Pulls: 5 + 1, Pings: flapping})
		})
	}
}

// One connection that lasts ends the long waits.
func TestStableConnectionEndsTheLongWaits(t *testing.T) {
	h := newHarness(t, manyFiles(1), func(cfg *Config) {
		scaled(cfg)
		cfg.StableAfter = 100 * time.Millisecond
		cfg.RetrySlowMax = 200 * time.Millisecond
	})
	h.server.SetHook(func(ev testserver.Event) testserver.Fault { return testserver.Fault{Drop: ev.Op == "init"} })
	h.server.DropConnections()
	h.eventually("the waits are long", func() bool { return h.engine.Status().Connections.Early > slowAfter+1 })
	h.server.SetHook(nil)
	h.eventually("it is stable", func() bool { return h.engine.Status().Connections.Early == 0 })
	h.eventually("that is saved", func() bool {
		var saved history
		body, err := os.ReadFile(filepath.Join(h.cfg.Dir, "connections.json"))
		return err == nil && json.Unmarshal(body, &saved) == nil && saved.Early == 0 && len(saved.Opened) != 0
	})
}

// b. The server takes connections and says nothing.
func TestGentleWithASilentServer(t *testing.T) {
	configure := func(cfg *Config) {
		scaled(cfg)
		cfg.RequestTimeout = minute
	}
	t.Run("no reply to init", func(t *testing.T) {
		t.Parallel()
		server := newServer(t, manyFiles(5))
		server.SetHook(func(ev testserver.Event) testserver.Fault { return testserver.Fault{Silent: ev.Op == "init"} })
		h := startHarness(t, server, configure)
		time.Sleep(100 * minute)
		// The waits are those of case a, and each connection takes a minute more.
		h.within(testserver.Traffic{}, testserver.Traffic{Attempts: flapping, FullListings: flapping})
	})
	t.Run("no reply to HTTP", func(t *testing.T) {
		t.Parallel()
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		must(t, err)
		defer listener.Close()
		var accepted atomic.Int32
		go func() {
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				accepted.Add(1)
			}
		}()
		h := startHarness(t, newServer(t, nil), func(cfg *Config) {
			configure(cfg)
			cfg.Vault.Host = listener.Addr().String()
		})
		time.Sleep(100 * minute)
		h.within(testserver.Traffic{}, testserver.Traffic{})
		if got := accepted.Load(); got > flapping || got < 3 {
			t.Fatalf("%d connections, want at most %d", got, flapping)
		}
	})
}

// c. The server refuses the connection.
func TestGentleWhenRefused(t *testing.T) {
	for _, reply := range testserver.ErrorReplies {
		t.Run(reply, func(t *testing.T) {
			t.Parallel()
			server := newServer(t, manyFiles(5))
			server.SetHook(func(ev testserver.Event) testserver.Fault {
				if ev.Op != "init" {
					return testserver.Fault{}
				}
				return testserver.Fault{Reply: reply}
			})
			h := startHarness(t, server, scaled)
			h.waitForState(StateAuthRejected)
			time.Sleep(100 * minute)
			// It asks for the listing, but the refusal comes instead.
			h.within(testserver.Traffic{}, testserver.Traffic{Attempts: refusals, FullListings: refusals})
		})
	}
	for _, tc := range []struct {
		status     int
		retryAfter string // in real seconds, so that 1 stands for 1000 of the others
		attempts   int
		state      State
	}{
		{http.StatusUnauthorized, "", refusals, StateAuthRejected},
		{http.StatusForbidden, "", refusals, StateAuthRejected},
		{http.StatusTooManyRequests, "", refusals, StateOffline},
		{http.StatusServiceUnavailable, "", refusals, StateOffline},
		// 50 minutes each time: at 0 and 50, and maybe right at the end.
		{http.StatusTooManyRequests, "3", 3, StateOffline},
		{http.StatusServiceUnavailable, "3", 3, StateOffline},
		// Not longer than an hour, whatever the server says: at 0 and 60.
		{http.StatusTooManyRequests, "1000000000", 2, StateOffline},
		{http.StatusTooManyRequests, "soon", refusals, StateOffline},
		{http.StatusBadGateway, "", flapping, StateOffline},
	} {
		t.Run(fmt.Sprintf("HTTP %d, Retry-After %q", tc.status, tc.retryAfter), func(t *testing.T) {
			t.Parallel()
			server := newServer(t, manyFiles(5))
			server.SetRefusal(tc.status, tc.retryAfter)
			h := startHarness(t, server, scaled)
			h.waitForState(tc.state)
			time.Sleep(100 * minute)
			if status := h.engine.Status(); status.AuthRejected != (tc.state == StateAuthRejected) || status.LastError == "" {
				t.Fatalf("status %+v", status)
			}
			h.within(testserver.Traffic{}, testserver.Traffic{Attempts: tc.attempts})
			if tc.attempts == 2 && h.server.Traffic().Attempts != 2 {
				t.Fatal("it never tried again")
			}
		})
	}
}

// A restart does not forget what the server asked for.
func TestRetryAfterHoldsAcrossRestarts(t *testing.T) {
	server := newServer(t, manyFiles(1))
	server.SetRefusal(http.StatusTooManyRequests, "3600")
	h := startHarness(t, server, nil)
	h.eventually("refused", func() bool { return h.engine.Status().LastError != "" })
	server.SetRefusal(0, "")
	for range 5 {
		h.kill()
		h.start()
		time.Sleep(20 * time.Millisecond)
	}
	status := h.engine.Status().Connections
	if !strings.Contains(status.Reason, "asked to wait") || time.Until(status.NextAttempt) < 50*time.Minute || time.Until(status.NextAttempt) > time.Hour {
		t.Fatalf("status %+v", status)
	}
	h.within(testserver.Traffic{}, testserver.Traffic{Attempts: 1}) // before the restarts
}

func TestRetryAfterHeader(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for value, want := range map[string]time.Duration{
		"": 0, "120": 2 * time.Minute, " 7 ": 7 * time.Second, "-5": 0, "1.5": 0, "x": 0, "99999999999999999999": 0,
		"Fri, 02 Jan 2026 03:14:05 GMT": 10 * time.Minute, "Fri, 02 Jan 2026 02:14:05 GMT": 0,
	} {
		if got := retryAfter(http.Header{"Retry-After": {value}}, now); got != want {
			t.Errorf("%q: %s, want %s", value, got, want)
		}
	}
}

// d. The disk of the mirror is full.
func TestGentleWithAFullMirror(t *testing.T) {
	const count = 30
	t.Run("at start", func(t *testing.T) {
		t.Parallel()
		h := startHarness(t, newServer(t, manyFiles(count)), func(cfg *Config) {
			scaled(cfg)
			cfg.writeError = func(int64) error { return syscall.ENOSPC }
		})
		h.waitForState(StateMirrorError)
		time.Sleep(100 * minute)
		// One connection, which stays, and no download of what cannot be stored.
		h.within(testserver.Traffic{}, testserver.Traffic{Attempts: 1, FullListings: 1, Pings: 5 * 100})
	})
	t.Run("while running", func(t *testing.T) {
		t.Parallel()
		var full atomic.Bool
		h := newHarness(t, manyFiles(count), func(cfg *Config) {
			scaled(cfg)
			cfg.FileRetryMax = 20 * minute
			cfg.writeError = func(int64) error {
				if full.Load() {
					return syscall.ENOSPC
				}
				return nil
			}
		})
		before := h.server.Traffic()
		full.Store(true)
		for i := range count {
			h.setRemote(fmt.Sprintf("dir0/new%d.md", i), "x")
		}
		h.waitForState(StateMirrorError)
		time.Sleep(50 * minute)
		h.within(before, testserver.Traffic{Pings: 5 * 50}) // as at start
		full.Store(false)
		h.waitForState(StateLive)
		h.requireEqual()
		h.within(before, testserver.Traffic{Pings: 5 * 100, Pulls: count}) // each one once
	})
}

// e. The folder with the state of ob1 cannot be written.
func TestGentleWithAStateThatCannotBeSaved(t *testing.T) {
	skipIfRoot(t)
	configure := func(cfg *Config) {
		scaled(cfg)
		cfg.FileRetryMax = 10 * minute
	}
	t.Run("at start", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, manyFiles(5), configure)
		h.stop()
		unlock := lockDir(t, h.cfg.Dir)
		before := h.server.Traffic()
		h.start()
		h.waitForState(StateMirrorError)
		time.Sleep(30 * minute)
		status := h.engine.Status()
		if !strings.Contains(status.MirrorError, "cannot save the state") || status.StorageError == "" || status.MirrorRetryAt.IsZero() || status.Connected {
			t.Fatalf("status %+v", status)
		}
		var notReady *NotReadyError
		if _, err := h.engine.Put(h.ctx, "a.md", []byte("x"), anything); !errors.As(err, &notReady) || !strings.Contains(notReady.Reason, "cannot save its state") {
			t.Fatalf("put: %v", err)
		}
		if h.read("dir0/00.md") != "file 0" {
			t.Fatal("reading does not go on")
		}
		h.within(before, testserver.Traffic{}) // none: what cannot be counted has no limit
		unlock()
		h.waitForState(StateLive)
		h.within(before, testserver.Traffic{Attempts: 1, Pings: 5 * 30})
	})
	t.Run("while running", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, manyFiles(5), configure)
		unlock := lockDir(t, h.cfg.Dir)
		before := h.server.Traffic()
		h.setRemote("dir0/new.md", "new")
		h.eventually("the mirror goes on", func() bool { return h.readOr("dir0/new.md", "") == "new" })
		h.eventually("it is reported", func() bool { return h.engine.Status().StorageError != "" })
		if state := h.engine.Status().State; state != StateLive {
			t.Fatalf("state %s", state)
		}
		h.within(before, testserver.Traffic{Pulls: 1, Pings: 5 * 30})
		h.server.DropConnections()
		h.waitForState(StateMirrorError)
		time.Sleep(30 * minute)
		h.within(before, testserver.Traffic{Pulls: 1, Pings: 5 * 30}) // the connection is not replaced
		unlock()
		h.waitForState(StateLive)
		h.requireEqual()
		h.within(before, testserver.Traffic{Attempts: 1, Pulls: 1, Pings: 5 * 60})
	})
}

func visible(t *testing.T, configure func(*Config)) func(*Config) {
	dir := filepath.Join(t.TempDir(), "mirror")
	return func(cfg *Config) {
		configure(cfg)
		cfg.MirrorDir = dir
	}
}

// f. The folder of the mirror is deleted or replaced.
func TestGentleWithoutTheMirrorFolder(t *testing.T) {
	const count = 30
	empty := func(t *testing.T, h *harness) {
		// A new folder first: the system gives the number of a deleted one to the next.
		other := h.engine.FilesDir() + "-new"
		must(t, os.Mkdir(other, 0o755))
		makeWritable(h.engine.FilesDir())
		must(t, os.RemoveAll(h.engine.FilesDir()))
		must(t, os.Rename(other, h.engine.FilesDir()))
	}
	remove := func(t *testing.T, h *harness) {
		makeWritable(h.engine.FilesDir())
		must(t, os.RemoveAll(h.engine.FilesDir()))
	}
	t.Run("visible", func(t *testing.T) {
		for name, change := range map[string]func(*testing.T, *harness){"deleted": remove, "empty": empty} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				h := newHarness(t, manyFiles(count), visible(t, scaled))
				before := h.server.Traffic()
				h.engine.mirrorMu.Lock() // so that no scan sees half of it
				change(t, h)
				h.engine.mirrorMu.Unlock()
				h.waitForState(StateMirrorError)
				h.setRemote("dir0/new.md", "new")
				time.Sleep(20 * minute)
				// The connection stays. Nothing is downloaded, because the disk may be
				// back at any time.
				h.within(before, testserver.Traffic{Pings: 5 * 40})
				h.stop()
				before = h.server.Traffic()
				for range 5 {
					h.startFails("--mirror-moved")
				}
				h.within(before, testserver.Traffic{})
			})
		}
	})
	t.Run("private, deleted while running", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, manyFiles(count), scaled)
		before := h.server.Traffic()
		h.engine.mirrorMu.Lock()
		remove(t, h)
		h.engine.mirrorMu.Unlock()
		h.eventually("everything is back", func() bool { return h.server.Traffic().Pulls-before.Pulls >= count && h.diff() == "" })
		time.Sleep(20 * minute)
		h.within(before, testserver.Traffic{Pulls: count, Pings: 5 * 60}) // each file once
	})
	t.Run("private, replaced while running", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, manyFiles(count), scaled)
		before := h.server.Traffic()
		h.engine.mirrorMu.Lock()
		empty(t, h)
		h.engine.mirrorMu.Unlock()
		h.waitForState(StateMirrorError)
		time.Sleep(20 * minute)
		h.within(before, testserver.Traffic{Pings: 5 * 40}) // it is not the folder that it knows
	})
	for name, change := range map[string]func(*testing.T, *harness){"missing": remove, "empty": empty} {
		t.Run("private, "+name+" at start", func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, manyFiles(count), scaled)
			h.stop()
			before := h.server.Traffic()
			change(t, h)
			h.start()
			h.sync()
			h.requireEqual()
			h.restart()
			// Everything once, with one listing for the first of the two starts.
			h.within(before, testserver.Traffic{Attempts: 2, FullListings: 1, Pulls: count, Pings: 5 * 20})
		})
	}
}

// g. The state of ob1 is deleted.
func TestGentleWithoutTheState(t *testing.T) {
	const count = 30
	for _, private := range []bool{true, false} {
		t.Run(fmt.Sprintf("while running, private mirror=%v", private), func(t *testing.T) {
			t.Parallel()
			configure := scaled
			if !private {
				configure = visible(t, scaled)
			}
			h := newHarness(t, manyFiles(count), configure)
			before := h.server.Traffic()
			h.engine.mirrorMu.Lock()
			makeWritable(h.cfg.Dir)
			h.eventually("it is deleted", func() bool { return os.RemoveAll(h.cfg.Dir) == nil })
			h.engine.mirrorMu.Unlock()
			h.setRemote("dir0/new.md", "new")
			h.eventually("it is reported", func() bool { return h.engine.Status().StorageError != "" })
			time.Sleep(10 * minute)
			h.within(before, testserver.Traffic{Pulls: 1, Pings: 5 * 30}) // the connection stays
			h.server.DropConnections()
			h.waitForState(StateMirrorError)
			time.Sleep(20 * minute)
			h.within(before, testserver.Traffic{Pulls: 1, Pings: 5 * 30}) // and is not replaced
			_ = h.engine.Close()

			before = h.server.Traffic()
			if !private {
				h.startFails("is not empty") // nothing says any more that this is the mirror
				h.within(before, testserver.Traffic{})
				return
			}
			h.start()
			h.sync()
			h.requireEqual()
			h.within(before, testserver.Traffic{Attempts: 1, FullListings: 1, Pulls: count + 1, Pings: 5 * 10}) // a first start
		})
	}
	for name, change := range map[string]func(*testing.T, string){
		"missing": func(t *testing.T, index string) { must(t, os.Remove(index)) },
		"corrupt": func(t *testing.T, index string) { must(t, os.WriteFile(index, []byte("{"), 0o600)) },
	} {
		t.Run("index "+name+" at start", func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, manyFiles(count), scaled)
			h.stop()
			before := h.server.Traffic()
			change(t, filepath.Join(h.cfg.Dir, indexFileName))
			h.start()
			h.sync()
			h.requireEqual()
			h.restart()
			// One listing. The files are found in the mirror.
			h.within(before, testserver.Traffic{Attempts: 2, FullListings: 1, Pings: 5 * 20})
		})
	}
}

// i. The server never delivers one file, or none at all.
func TestGentleWithFilesThatCannotBeDownloaded(t *testing.T) {
	const count = 50
	const bad = "dir0/03.md"
	// The attempts for one file in 100 minutes: at 0, 1, 3, 7, 15, 31 and 63.
	const attempts = 7
	for name, tc := range map[string]struct {
		fault       testserver.Fault
		connections int
		pulls       int
	}{
		"error reply":    {testserver.Fault{Reply: `{"err":"boom"}`}, 1, attempts},
		"wrong contents": {testserver.Fault{Corrupt: true}, 1, attempts},
		// A lost connection does not count the first time. Every attempt costs a connection.
		"closed connection": {testserver.Fault{Drop: true}, 1 + attempts + 1, attempts + 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server := newServer(t, manyFiles(count))
			server.SetHook(on("pull", bad, tc.fault))
			h := startHarness(t, server, scaled)
			h.eventually("the others are there", func() bool {
				status := h.engine.Status()
				return status.State == StateLive && status.Unavailable.Count == 1 && status.Pending.Count == 0
			})
			time.Sleep(100 * minute)
			h.within(testserver.Traffic{}, testserver.Traffic{Attempts: tc.connections, FullListings: 1, Pulls: count - 1 + tc.pulls, Pings: 5*110 + tc.connections})

			before := h.server.Traffic()
			for range 5 {
				h.kill()
				h.start()
				time.Sleep(20 * time.Millisecond)
			}
			// The next attempt is up to an hour away, for the next runs too.
			h.within(before, testserver.Traffic{Attempts: 5, Pulls: 1, Pings: 5 * 10})
		})
	}
	t.Run("every file", func(t *testing.T) {
		t.Parallel()
		server := newServer(t, manyFiles(count))
		server.SetHook(func(ev testserver.Event) testserver.Fault {
			if ev.Op == "pull" {
				return testserver.Fault{Reply: `{"err":"boom"}`}
			}
			return testserver.Fault{}
		})
		h := startHarness(t, server, scaled)
		time.Sleep(100 * minute)
		// The first 10, and then one at a time at the same intervals as for one file.
		h.within(testserver.Traffic{}, testserver.Traffic{Attempts: 1, FullListings: 1, Pulls: maxPullFailures + attempts, Pings: 5 * 110})
	})
}

func TestDownloadsGoOnAfterAPause(t *testing.T) {
	server := newServer(t, manyFiles(40))
	fail := testserver.Fault{Reply: `{"err":"boom"}`}
	var failing atomic.Bool
	failing.Store(true)
	server.SetHook(func(ev testserver.Event) testserver.Fault {
		if ev.Op == "pull" && failing.Load() {
			return fail
		}
		return testserver.Fault{}
	})
	h := startHarness(t, server, nil)
	h.eventually("nothing works", func() bool { return h.server.Traffic().Pulls >= maxPullFailures })
	failing.Store(false)
	h.sync()
	h.eventually("everything is there", func() bool { return h.diff() == "" })
}

// A download can be too much for the memory of the machine, and then ends the program.
func TestDownloadThatEndsTheProgram(t *testing.T) {
	server := newServer(t, map[string]string{"big.bin": strings.Repeat("x", largeDownload), "a.md": "a"})
	pulling := make(chan struct{}, 10)
	server.SetHook(func(ev testserver.Event) testserver.Fault {
		if ev.Op == "pull" && ev.Path == "big.bin" {
			pulling <- struct{}{}
			return testserver.Fault{Silent: true}
		}
		return testserver.Fault{}
	})
	h := startHarness(t, server, func(cfg *Config) {
		cfg.FileRetryMin, cfg.FileRetryMax, cfg.IndexInterval = time.Hour, time.Hour, 5*time.Millisecond
	})
	<-pulling
	for range 5 {
		h.kill()
		h.start()
		h.waitForState(StateLive)
	}
	if status := h.engine.Status(); status.Unavailable.Count != 1 || h.read("a.md") != "a" {
		t.Fatalf("status %+v", status)
	}
	h.within(testserver.Traffic{}, testserver.Traffic{Attempts: 6, FullListings: 6, Pulls: 2, Pings: 10}) // each file once
	server.SetHook(nil)
	h.engine.mu.Lock()
	h.engine.state.entries["big.bin"].retryAt = time.Now()
	h.engine.wakeLocked()
	h.engine.mu.Unlock()
	h.eventually("it is there", func() bool { return h.diff() == "" })
	h.eventually("it is not in the index as begun", func() bool {
		body, err := os.ReadFile(filepath.Join(h.cfg.Dir, indexFileName))
		return err == nil && !strings.Contains(string(body), "begun") && !strings.Contains(string(body), "resumable\": false")
	})
}

// j. The service manager starts the program again and again. See also cmd/ob1.
func TestGentleInARestartLoop(t *testing.T) {
	const count, starts = 30, 30
	// restarts starts the engine 30 times, a "minute" after it was killed, and kills it after
	// 40 "seconds": writing a file is not 1000 times as fast here, and has to be done by then.
	// The result is the ceiling for connections: 11, then 3 with waits of 2, 4 and 8 minutes,
	// and then one in 10 minutes.
	restarts := func(h *harness) (connections int) {
		started := time.Now()
		for range starts {
			h.kill()
			time.Sleep(minute)
			h.start()
			time.Sleep(40 * second)
		}
		connections = 11 + 3 + max(0, int((time.Since(started)-14*minute)/(10*minute)))
		if connections >= starts {
			t.Skip("this machine is too slow")
		}
		return connections
	}

	t.Run("healthy", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, manyFiles(count), scaled)
		connections := restarts(h)
		h.within(testserver.Traffic{}, testserver.Traffic{Attempts: connections, FullListings: 2, Pulls: count, Pings: 5 * starts})
	})
	t.Run("mirror full", func(t *testing.T) {
		t.Parallel()
		h := startHarness(t, newServer(t, manyFiles(count)), func(cfg *Config) {
			scaled(cfg)
			cfg.writeError = func(int64) error { return syscall.ENOSPC }
		})
		connections := restarts(h)
		h.within(testserver.Traffic{}, testserver.Traffic{Attempts: connections, FullListings: 2, Pings: 5 * starts}) // and no pulls
	})
	t.Run("large files do not fit", func(t *testing.T) {
		t.Parallel()
		h := startHarness(t, newServer(t, manyFiles(count)), func(cfg *Config) {
			scaled(cfg)
			cfg.writeError = func(size int64) error {
				if size > 1 {
					return syscall.ENOSPC
				}
				return nil
			}
		})
		connections := restarts(h)
		// Only the first download shows it. The next runs test that with a file of the size. A
		// run that is killed before it has saved that costs one more.
		h.within(testserver.Traffic{}, testserver.Traffic{Attempts: connections, FullListings: 2, Pulls: 5, Pings: 5 * starts})
	})
	t.Run("state cannot be saved", func(t *testing.T) {
		skipIfRoot(t)
		t.Parallel()
		h := newHarness(t, manyFiles(count), scaled)
		before := h.server.Traffic()
		lockDir(t, h.cfg.Dir)
		restarts(h)
		h.within(before, testserver.Traffic{Pings: 5}) // no connection at all
	})
	t.Run("mirror deleted", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, manyFiles(count), scaled)
		before := h.server.Traffic()
		h.kill()
		makeWritable(h.engine.FilesDir())
		must(t, os.RemoveAll(h.engine.FilesDir()))
		h.start()
		connections := restarts(h)
		h.within(before, testserver.Traffic{Attempts: connections, FullListings: 3, Pulls: count + 3, Pings: 5 * starts})
	})
	t.Run("visible mirror deleted", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, manyFiles(count), visible(t, scaled))
		h.kill()
		before := h.server.Traffic()
		makeWritable(h.engine.FilesDir())
		must(t, os.RemoveAll(h.engine.FilesDir()))
		for range starts {
			h.startFails("--mirror-moved")
		}
		h.within(before, testserver.Traffic{})
	})
}

var savedTime = regexp.MustCompile(`"\d{4}-\d\d-\d\dT[^"]*"`)

// shiftTimes changes all times in the state, as if the clock had been set by -by.
func shiftTimes(t *testing.T, dir string, by time.Duration) {
	t.Helper()
	for _, name := range []string{indexFileName, "connections.json"} {
		name = filepath.Join(dir, name)
		body, err := os.ReadFile(name)
		must(t, err)
		body = savedTime.ReplaceAllFunc(body, func(text []byte) []byte {
			var at time.Time
			must(t, json.Unmarshal(text, &at))
			if at.IsZero() {
				return text
			}
			text, err := json.Marshal(at.Add(by))
			must(t, err)
			return text
		})
		must(t, os.WriteFile(name, body, 0o600))
	}
}

// k. The clock jumps by a day between two starts.
func TestGentleWhenTheClockJumps(t *testing.T) {
	for name, by := range map[string]time.Duration{"forward": -24 * time.Hour, "backward": 24 * time.Hour} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, manyFiles(5), scaled)
			dropSoon(h.server)
			h.server.DropConnections()
			h.eventually("the waits are long", func() bool { return h.engine.Status().Connections.Early >= slowAfter+4 })
			before := h.server.Traffic()
			for range 5 {
				h.kill()
				shiftTimes(t, h.cfg.Dir, by)
				h.start()
				time.Sleep(4 * minute)
			}
			time.Sleep(12 * minute)
			got := h.server.Traffic().Attempts - before.Attempts
			ceiling := testserver.Traffic{Attempts: 3, Pings: 3}
			if by < 0 {
				// The clock says that a day has passed, so each jump allows a connection.
				ceiling.Attempts += 5
				ceiling.Pings += 5
			}
			ceiling.FullListings = ceiling.Attempts // the last listing seems to be old, or in the future
			h.within(before, ceiling)
			if by < 0 && got == 0 {
				t.Fatal("it does not connect any more")
			}
		})
	}
	// After one jump backward, the wait is the usual one and not a day.
	t.Run("backward, once", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, manyFiles(5), scaled)
		h.server.SetHook(func(ev testserver.Event) testserver.Fault { return testserver.Fault{Drop: ev.Op == "init"} })
		h.server.DropConnections()
		h.eventually("the waits are long", func() bool { return h.engine.Status().Connections.Early >= slowAfter+4 })
		h.kill()
		shiftTimes(t, h.cfg.Dir, 24*time.Hour)
		h.server.SetHook(nil)
		h.start()
		for range 5 { // nor does it begin anew with each start
			time.Sleep(3 * minute)
			h.kill()
			h.start()
		}
		h.sync()
	})
}

// l. A client repeats a write while the server cannot be reached.
func TestNoWritesAfterTheConnectionReturns(t *testing.T) {
	const tries = 20
	for _, fault := range []string{"init", "ping"} { // no connection, and one that hangs
		t.Run("fails at "+fault, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, map[string]string{"a.md": "a"}, func(cfg *Config) {
				scaled(cfg)
				cfg.PingTimeout = 50 * time.Millisecond
				cfg.KeepaliveInterval = time.Hour
			})
			before := h.server.Traffic()
			var broken atomic.Bool
			broken.Store(true)
			h.server.SetHook(func(ev testserver.Event) testserver.Fault {
				if broken.Load() {
					return testserver.Fault{Drop: ev.Op == "init", Silent: ev.Op == "ping"}
				}
				return testserver.Fault{}
			})
			if fault == "init" {
				h.server.DropConnections()
				h.eventually("the connection is gone", func() bool { return !h.engine.Status().Connected })
			}
			var writes sync.WaitGroup
			for i := range tries {
				writes.Go(func() {
					var err error
					if i%2 == 0 {
						_, err = h.engine.Put(h.ctx, "a.md", []byte("mine"), anything)
					} else {
						_, err = h.engine.Append(h.ctx, "a.md", []byte("mine"), AppendOptions{}, anything)
					}
					var notReady *NotReadyError
					if !errors.As(err, &notReady) {
						t.Errorf("write: %v", err)
					}
				})
			}
			writes.Wait()
			broken.Store(false)
			h.eventually("it is connected", func() bool { return h.engine.Status().CaughtUp })
			h.sync()
			time.Sleep(5 * minute)
			h.within(before, testserver.Traffic{Attempts: flapping, Pings: 2 * tries}) // no upload
			h.requireRemote("a.md", "a")
			h.put("a.md", "b")
		})
	}
}

// These are the numbers in doc/running-as-a-service.md, for days that take no time.
func TestConnectionsPerDay(t *testing.T) {
	cfg := Config{}.withDefaults()
	for _, tc := range []struct {
		name string
		// how long the nth connection lasts
		lasts   func(n int) time.Duration
		restart time.Duration // start again this long after each connection, instead of the usual wait
		ceiling int
	}{
		{"every connection fails at once", func(int) time.Duration { return 0 }, 0, 157},
		{"every connection ends just before it is stable", func(int) time.Duration { return cfg.StableAfter - time.Second }, 0, 108},
		{"every connection ends when it is stable", func(int) time.Duration { return cfg.StableAfter }, 0, 287},
		{"a restart every 60 seconds", func(int) time.Duration { return 0 }, time.Minute, 155},
		{"a restart loop without a pause", func(int) time.Duration { return 0 }, time.Millisecond, 157},
		// The worst that a network could do: a connection that lasts before each long wait.
		{"one of 11 is stable", func(n int) time.Duration {
			if n%(slowAfter+1) == slowAfter {
				return cfg.StableAfter
			}
			return 0
		}, 0, 1500},
	} {
		start := time.Unix(1_000_000_000, 0)
		now, end := start, start.Add(24*time.Hour)
		b := budget{max: cfg.MaxConnections, window: cfg.ConnectionWindow, retryMin: cfg.RetryMin, retryMax: cfg.RetryMax, slowMax: cfg.RetrySlowMax, pauseMax: cfg.RefusedRetryMax}
		n := 0
		for now.Before(end) {
			if wait, _, _ := b.wait(now); wait > 0 {
				now = now.Add(wait)
				continue
			}
			b.take(now)
			lasts := tc.lasts(n)
			n++
			now = now.Add(lasts)
			if lasts >= cfg.StableAfter {
				b.Early = 0
			}
			if tc.restart != 0 {
				now = now.Add(tc.restart)
			} else {
				now = now.Add(b.delay())
			}
		}
		t.Logf("%s: %d connections in a day", tc.name, n)
		if n > tc.ceiling {
			t.Errorf("%s: %d connections in a day, want at most %d", tc.name, n, tc.ceiling)
		}
	}
}

// dropSoon ends every connection shortly after it has caught up.
func dropSoon(server *testserver.Server) {
	server.SetHook(func(ev testserver.Event) testserver.Fault {
		if ev.Op == "replay" {
			time.AfterFunc(5*second, server.DropConnections)
		}
		return testserver.Fault{}
	})
}

// A start without the full listing must not miss anything.
func TestStartWithoutTheFullListing(t *testing.T) {
	setIndex := func(t *testing.T, h *harness, field string, value any) {
		name := filepath.Join(h.cfg.Dir, indexFileName)
		body, err := os.ReadFile(name)
		must(t, err)
		var index map[string]any
		must(t, json.Unmarshal(body, &index))
		index[field] = value
		body, err = json.Marshal(index)
		must(t, err)
		must(t, os.WriteFile(name, body, 0o600))
	}
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, h *harness)
		want   []string // the connections of the second run
	}{
		{"nothing special", func(*testing.T, *harness) {}, []string{"full=false"}},
		{"last listing two hours ago", func(t *testing.T, h *harness) {
			setIndex(t, h, "last_full_sync", time.Now().Add(-2*time.Hour))
		}, []string{"full=true"}},
		{"last listing in the future", func(t *testing.T, h *harness) {
			setIndex(t, h, "last_full_sync", time.Now().Add(2*time.Hour))
		}, []string{"full=true"}},
		{"index of an earlier version", func(t *testing.T, h *harness) { setIndex(t, h, "resumable", false) }, []string{"full=true"}},
		{"index of another vault", func(t *testing.T, h *harness) { setIndex(t, h, "vault", "other@host") }, []string{"full=true"}},
		{"file missing in the mirror", func(t *testing.T, h *harness) { h.meddle(func() { must(t, os.Remove(h.file("keep.md"))) }) }, []string{"full=true"}},
		{"file added to the mirror", func(_ *testing.T, h *harness) { h.tamper("foreign.md", "x") }, []string{"full=true"}},
		{"server set back", func(t *testing.T, h *harness) { setIndex(t, h, "version", 1_000_000) }, []string{"full=false", "full=true"}},
		{"cursor refused", func(_ *testing.T, h *harness) {
			h.server.SetHook(func(ev testserver.Event) testserver.Fault {
				if ev.Op == "init" && !ev.Initial {
					return testserver.Fault{Reply: `{"res":"err","msg":"bad version"}`}
				}
				return testserver.Fault{}
			})
		}, []string{"full=false", "full=true"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, map[string]string{"a.md": "a", "gone.md": "x", "dir/gone.md": "x", "from.md": "f", "keep.md": "k"}, nil)
			h.stop()
			h.setRemote("a.md", "a2")
			must(t, errors.Join(h.server.DeleteFile("gone.md"), h.server.DeleteFile("dir/gone.md"), h.server.DeleteFile("dir"), h.server.RenameFile("from.md", "to.md")))
			h.setRemote("new/n.md", "n")
			tc.change(t, h)
			h.start()
			h.eventually("it is synchronized", func() bool { return h.engine.Status().State == StateLive && h.diff() == "" })
			if got := h.connects()[1:]; fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Fatalf("connections %v, want %v", got, tc.want)
			}
		})
	}
}

// A listing that is asked for because something is in doubt is not forgotten.
func TestDoubtSurvivesARestart(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "a"}, func(cfg *Config) { cfg.IndexInterval = 5 * time.Millisecond })
	h.server.SetHook(func(ev testserver.Event) testserver.Fault { return testserver.Fault{Drop: ev.Op == "init"} })
	h.engine.mu.Lock()
	h.engine.setLocked("ghost", version{uid: 1, folder: true}, SourceSync)
	h.engine.resyncLocked("test")
	h.engine.mu.Unlock()
	h.eventually("it is in the index", func() bool {
		body, err := os.ReadFile(filepath.Join(h.cfg.Dir, indexFileName))
		return err == nil && strings.Contains(string(body), "ghost") && !strings.Contains(string(body), "resumable")
	})
	h.kill()
	h.server.SetHook(nil)
	h.start()
	h.sync()
	h.requireEqual()
}

// A deleted file is not in the index. So without a listing at the start, a repeated append
// could take a note that was created and deleted for one that never was.
func TestDeletedNoteStaysDeletedAfterARestart(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "a"}, nil)
	var once sync.Once
	h.server.SetHook(func(ev testserver.Event) (fault testserver.Fault) {
		if ev.Op == "chunk" {
			once.Do(func() { fault.LoseReply = true })
		}
		return fault
	})
	opts := AppendOptions{Key: "k"}
	var unknown *UnknownOutcomeError
	if _, err := h.engine.Append(h.ctx, "new.md", []byte("x"), opts, anything); !errors.As(err, &unknown) {
		t.Fatalf("append: %v", err)
	}
	h.sync()
	must(t, h.server.DeleteFile("new.md"))
	h.sync()
	h.restart()
	if got := h.server.Traffic().FullListings; got != 1 {
		t.Fatalf("%d listings", got)
	}
	if _, err := h.engine.Append(h.ctx, "new.md", []byte("x"), opts, anything); !errors.Is(err, ErrUnresolvedMissing) {
		t.Fatalf("repeated append: %v", err)
	}
}
