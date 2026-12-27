package syncengine

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wojas/ob1/internal/remotelist"
	"github.com/wojas/ob1/internal/testserver"
	"github.com/wojas/ob1/internal/vaultcrypto"
)

// TestSoak changes the vault from both sides at random while the connection
// fails in every way the test server knows. When it is quiet again, the server,
// the state and the files on disk must agree.
//
// It runs for a few seconds. OB1_SOAK_SECONDS sets another time per variant, and
// OB1_SOAK_SEED repeats the choices of an earlier run, though not its timing.
func TestSoak(t *testing.T) {
	duration := 1500 * time.Millisecond
	if value := os.Getenv("OB1_SOAK_SECONDS"); value != "" {
		seconds, err := strconv.ParseFloat(value, 64)
		if err != nil {
			t.Fatal(err)
		}
		duration = time.Duration(seconds * float64(time.Second))
	}
	seed := uint64(time.Now().UnixNano())
	if value := os.Getenv("OB1_SOAK_SEED"); value != "" {
		var err error
		if seed, err = strconv.ParseUint(value, 10, 64); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("OB1_SOAK_SEED=%d", seed)

	folding := func(*os.Root) (NameRules, error) { return NameRules{FoldsCase: true, FoldsUnicode: true}, nil }
	for _, echo := range []bool{true, false} {
		for _, probe := range []func(*os.Root) (NameRules, error){nil, folding} {
			t.Run(fmt.Sprintf("echo=%v,folding=%v", echo, probe != nil), func(t *testing.T) {
				soak(t, duration, seed, echo, probe, false)
			})
		}
	}
	t.Run("foreign changes", func(t *testing.T) { soak(t, duration, seed, true, nil, true) })
}

func soak(t *testing.T, duration time.Duration, seed uint64, echo bool, probe func(*os.Root) (NameRules, error), foreign bool) {
	const deadline = 60 * time.Millisecond
	h := newHarness(t, map[string]string{"a.md": "a", "x/y/b.md": "b", "z.md": "z"}, func(cfg *Config) {
		cfg.RequestTimeout, cfg.PingTimeout, cfg.TransferTimeout = deadline, deadline, deadline
		cfg.KeepaliveInterval = deadline
		cfg.RetryMax = 20 * time.Millisecond
		cfg.IndexInterval = 10 * time.Millisecond
		cfg.MaxConnections = 1_000_000
		cfg.ProbeNames = probe
		if foreign {
			cfg.MirrorDir = filepath.Join(t.TempDir(), "mirror")
			cfg.ScanInterval = 20 * time.Millisecond
		}
	})
	h.server.SetEcho(echo)

	paths := []string{"a.md", "A.md", "x", "X", "x/a.md", "x/y", "x/y/b.md", "x/Y/b.md", "caf\u00e9.md", "cafe\u0301.md", "n/e/w.md", "z.md"}
	random := func(r *rand.Rand) string { return paths[r.IntN(len(paths))] }
	body := func(r *rand.Rand) []byte {
		if r.IntN(50) == 0 {
			return []byte(strings.Repeat(fmt.Sprint(r.Uint64()), 200_000)) // two pieces
		}
		return fmt.Appendf(nil, "%d", r.IntN(1000))
	}
	remoteChange := func(r *rand.Rand) {
		// Errors are fine: the server refuses what makes no sense.
		switch r.IntN(6) {
		case 0:
			_ = h.server.DeleteFile(random(r))
		case 1:
			_ = h.server.RenameFile(random(r), random(r))
		default:
			_ = h.server.SetFileBody(random(r), body(r))
		}
	}

	var hookMu sync.Mutex
	hookRand := rand.New(rand.NewPCG(seed, 0))
	faults := 0
	h.server.SetHook(func(ev testserver.Event) testserver.Fault {
		hookMu.Lock()
		defer hookMu.Unlock()
		r := hookRand
		fault := testserver.Fault{Delay: time.Duration(r.IntN(500)) * time.Microsecond}
		change := rand.New(rand.NewPCG(r.Uint64(), 1))
		if r.IntN(100) >= 6 {
			return fault
		}
		faults++
		switch r.IntN(7) {
		case 0:
			fault.Drop = true
		case 1:
			fault.LoseReply = true
		case 2:
			fault.Silent = true
		case 3:
			fault.Delay = deadline / 2
		case 4:
			if ev.Op != "ping" && ev.Op != "replay" {
				fault.Reply = `{"err":"boom"}`
			}
		case 5:
			fault.Before = func() { remoteChange(change) }
		case 6:
			fault.MidPull = func() { remoteChange(change) }
		}
		return fault
	})

	stop := time.Now().Add(duration)
	var workers sync.WaitGroup
	var countMu sync.Mutex
	outcomes := make(map[string]int)
	count := func(what string) {
		countMu.Lock()
		defer countMu.Unlock()
		outcomes[what]++
	}
	workers.Go(func() {
		r := rand.New(rand.NewPCG(seed, 2))
		for time.Now().Before(stop) {
			remoteChange(r)
			time.Sleep(time.Duration(r.IntN(6000)) * time.Microsecond)
		}
	})
	if foreign {
		workers.Go(func() {
			r := rand.New(rand.NewPCG(seed, 10))
			for time.Now().Before(stop) {
				// Errors are fine here too.
				makeWritable(h.engine.FilesDir())
				name := filepath.Join(h.engine.FilesDir(), filepath.FromSlash(random(r)))
				switch r.IntN(6) {
				case 0:
					_ = os.RemoveAll(name)
				case 1:
					_ = os.Rename(name, filepath.Join(h.engine.FilesDir(), filepath.FromSlash(random(r))))
				case 2:
					_ = os.Symlink("a.md", name)
				case 3:
					_ = os.MkdirAll(name, 0o755)
				default:
					_ = os.Remove(name)
					_ = os.WriteFile(name, body(r), 0o644)
				}
				time.Sleep(time.Duration(r.IntN(6000)) * time.Microsecond)
			}
		})
	}
	for worker := range 3 {
		workers.Go(func() {
			r := rand.New(rand.NewPCG(seed, 3+uint64(worker)))
			for time.Now().Before(stop) {
				path := random(r)
				before := ""
				if file, err := h.engine.Read(path); err == nil {
					before = file.Hash
					if vaultcrypto.PlaintextHash(file.Body) != file.Hash {
						t.Errorf("%s: body does not match its hash", path)
					}
				}
				check := func(current *Version) error {
					if current == nil && before == "" || current != nil && current.Hash == before {
						return nil
					}
					return errStale
				}
				var err error
				switch r.IntN(8) {
				case 0, 1:
					_, err = h.engine.Delete(h.ctx, path, check)
				case 2:
					_, err = h.engine.Rename(h.ctx, path, random(r), false, check)
				case 3:
					_, err = h.engine.Append(h.ctx, path, body(r), AppendOptions{}, anything)
				default:
					_, err = h.engine.Put(h.ctx, path, body(r), check)
				}
				count(classify(t, err))
				time.Sleep(time.Duration(r.IntN(4000)) * time.Microsecond)
			}
		})
	}
	workers.Wait()
	h.server.SetHook(nil)
	hookMu.Lock()
	t.Logf("%d connections, %d faults, writes %v", h.connections(), faults, outcomes)
	hookMu.Unlock()

	h.sync()
	for deadline := time.Now().Add(5 * time.Second); h.diff() != "" && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond) // files with a problem are retried
	}
	h.requireEqual()
	if status := h.engine.Status(); status.Pending.Count != 0 || status.Unavailable.Count != 0 {
		t.Fatalf("status %+v", status)
	}
	h.restart()
	h.requireEqual()
	h.requireReadOnly()
}

// classify fails the test for errors that a write must not have.
func classify(t *testing.T, err error) string {
	var (
		notReady *NotReadyError
		unknown  *UnknownOutcomeError
		parent   *ParentIsFileError
		refused  *remotelist.RefusedError
		other    *OtherNameError
		busy     *ContendedError
		missing  *NotMirroredError
	)
	switch {
	case err == nil:
		return "stored"
	case errors.As(err, &notReady):
		return "not ready"
	case errors.As(err, &unknown):
		return "unknown"
	case errors.As(err, &refused):
		return "refused"
	case errors.As(err, &busy):
		return "contended"
	case errors.As(err, &missing):
		return "not mirrored"
	case errors.Is(err, ErrTargetExists), errors.Is(err, ErrTargetSame), errors.Is(err, ErrSamePath):
		return "conflict"
	case errors.As(err, &parent), errors.As(err, &other), errors.Is(err, ErrIsFolder), errors.Is(err, os.ErrNotExist), errors.Is(err, errStale):
		return "conflict"
	}
	t.Errorf("unexpected error from a write: %v", err)
	return "other"
}
