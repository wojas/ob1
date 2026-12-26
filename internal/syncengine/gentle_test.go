package syncengine

import (
	"os"
	"testing"
	"time"

	"github.com/wojas/ob1/internal/testserver"
)

// These tests are about how much the server has to bear in each kind of failure. They run
// with one millisecond for a second of the real settings: see scaled.

const (
	second = time.Millisecond
	minute = 60 * second
)

// scaled has the default times that decide about connections, 1000 times as short. Those
// that only end something that hangs are longer than that, for slow test machines.
func scaled(cfg *Config) {
	cfg.RetryMin, cfg.RetryMax, cfg.RetrySlowMax, cfg.RefusedRetryMax = 2*second, minute, 10*minute, 60*minute
	cfg.StableAfter = 5 * minute
	cfg.MaxConnections, cfg.ConnectionWindow = 12, 10*minute
	cfg.FileRetryMin, cfg.FileRetryMax = minute, 60*minute
}

// skipIfRoot is for tests that take away the permission to write.
func skipIfRoot(t *testing.T) {
	if os.Geteuid() <= 0 {
		t.Skip("the mode of a folder does not stop this user")
	}
}

func setMode(t *testing.T, name string, mode os.FileMode) {
	t.Helper()
	must(t, os.Chmod(name, mode))
	t.Cleanup(func() { _ = os.Chmod(name, 0o700) })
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

func TestNoConnectionThatCannotBeRecorded(t *testing.T) {
	skipIfRoot(t)
	h := newHarness(t, map[string]string{"a.md": "a"}, scaled)
	h.stop()
	setMode(t, h.cfg.Dir, 0o500)
	before := h.server.Traffic().Attempts
	for range 5 {
		h.start()
		time.Sleep(20 * time.Millisecond)
		_ = h.engine.Close() // fails too
	}
	// None: what cannot be counted could go on without a limit.
	if got := h.server.Traffic().Attempts - before; got != 0 {
		t.Fatalf("%d connections, want 0", got)
	}
}

func TestSustainedFlapping(t *testing.T) {
	h := startHarness(t, newServer(t, map[string]string{"a.md": "a"}), scaled)
	h.sync()
	dropSoon(h.server)
	h.server.DropConnections()
	time.Sleep(50 * minute)
	// 11 in the first 6 minutes; the waits are 2, 4, 8 and 10 minutes after that.
	if got := h.server.Traffic(); got.Attempts > 18 || got.FullListings > 1 {
		t.Fatalf("%+v in 50 minutes, want 18 connections and 1 full listing", got)
	}
}

func TestRestartDoesNotAskForTheFullListing(t *testing.T) {
	h := newHarness(t, map[string]string{"a.md": "a"}, nil)
	for range 5 {
		h.restart()
	}
	if got := h.server.Traffic(); got.FullListings != 1 {
		t.Fatalf("%+v", got)
	}
}
