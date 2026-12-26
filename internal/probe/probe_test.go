package probe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/wojas/ob1/internal/remotelist"
	"github.com/wojas/ob1/internal/testserver"
	"github.com/wojas/ob1/internal/userstore"
	"github.com/wojas/ob1/internal/vaultstore"
)

var fastPace = pace{
	Step:      time.Millisecond,
	Reply:     5 * time.Second,
	Settle:    100 * time.Millisecond,
	Abandon:   20 * time.Millisecond,
	Keepalive: time.Hour,
}

var otherFiles = map[string][]byte{
	"note.md":              []byte("a note"),
	"dir/ob1-probe-not.md": []byte("not a file of the probe"),
	"ob1-probe.md":         []byte("neither"),
	"Ob1-probe-case.md":    []byte("nor this"),
}

func TestRunAllSteps(t *testing.T) {
	server := newServer(t, testserver.Options{InitialFiles: otherFiles})
	before := server.Contents()
	opts, transcript := newOptions(server)

	report, err := run(t.Context(), opts)
	must(t, err)
	if !maps.Equal(server.Contents(), before) {
		t.Fatalf("the vault has changed: %q", server.Contents())
	}
	if report.Stopped != "" || len(report.Remaining) != 0 || len(report.Unexpected) != 0 {
		t.Fatalf("not a clean run: %+v", report)
	}
	for _, step := range report.Steps {
		if step.Status != "done" || len(step.Facts) == 0 {
			t.Errorf("step %d is %s with %d facts", step.Number, step.Status, len(step.Facts))
		}
	}
	// The test server closes the connection after the error of step 7.
	accepted, _ := server.Connections()
	if got := report.Totals; accepted != maxConnections || got.Connections != accepted || got.MessagesSent > 60 || got.BytesSent > 8*mib {
		t.Errorf("%d connections accepted, totals %+v", accepted, got)
	}
	t.Logf("totals: %+v", report.Totals)

	for _, want := range []struct {
		step  int
		what  string
		value any
	}{
		{1, "events before ready", 5},
		{2, "the listing has the same paths and uids as that of A1", true},
		{3, "first version: the echo comes before the final reply", true},
		{4, "the new version has a new uid", true},
		{4, "history of the note: number of items", 2},
		{4, "pull of the old uid: the body is the expected one", true},
		{5, "it is the hash of an empty file", true},
		{5, "pull of the empty note: the body is the expected one", true},
		{6, "pull of the file: the body is the expected one", true},
		{6, "pieces of the pull", 3},
		{6, "the event comes between two pieces", "inconclusive, it came after the last piece"},
		{7, "it is an error reply", true},
		{8, "the path is in a new listing", false},
		{9, "events for that note", 1},
		{9, "the replay has a tombstone for the empty note", true},
		{9, "they are in uid order", true},
		{10, "the server asks for the body", false},
		{10, "history of the new path: number of items", 1},
		{11, "history of the old path: number of items", 3},
		{12, "the replay has a tombstone for the folder", true},
		{13, "a ping after the silence", "pong"},
		{14, "a new listing: the same paths as in step 1", true},
	} {
		if got := fact(t, report, want.step, want.what); got != want.value {
			t.Errorf("step %d, %s: %v, want %v", want.step, want.what, got, want.value)
		}
	}

	for _, secret := range []string{opts.Token, opts.Vault.KeyHash, opts.Vault.EncryptionKey} {
		body, err := report.json()
		must(t, err)
		if strings.Contains(transcript.String()+report.markdown()+string(body), secret) {
			t.Errorf("a secret was written")
		}
	}
	if got := strings.Count(transcript.String(), `"keyhash":"<redacted>"`); got != maxConnections {
		t.Errorf("%d init messages in the transcript", got)
	}
	if !strings.Contains(transcript.String(), `"path_decrypted":"note.md"`) || !strings.Contains(transcript.String(), `"relatedpath_decrypted":"ob1-probe-`) {
		t.Error("the transcript has no decrypted paths")
	}
	if !strings.Contains(transcript.String(), `"binary":{"bytes":2097152,"sha256":"`) {
		t.Error("the transcript has no pieces")
	}
	sent := strings.Count(transcript.String(), `"dir":"sent"`)
	if sent != report.Totals.MessagesSent {
		t.Errorf("transcript has %d sent messages, the totals %d", sent, report.Totals.MessagesSent)
	}
}

// Servers that differ from the test server in what the probe wants to find out.
func TestRunRecordsOtherBehavior(t *testing.T) {
	t.Run("history refused", func(t *testing.T) {
		server := newServer(t, testserver.Options{})
		var asked atomic.Int32
		server.SetHook(func(ev testserver.Event) (fault testserver.Fault) {
			if ev.Op == "history" {
				asked.Add(1)
				fault.Reply = `{"err":"Bad request (last)"}`
			}
			return fault
		})
		opts, _ := newOptions(server)
		report, err := run(t.Context(), opts)
		must(t, err)
		if got := asked.Load(); got != 1 {
			t.Errorf("%d history requests, want 1", got)
		}
		if got := fact(t, report, 4, "history of the note: a ping after it on the same connection"); got != "pong" {
			t.Errorf("ping after the refusal: %v", got)
		}
		if got, _ := fact(t, report, 11, "history of the new path").(string); !strings.HasPrefix(got, "not asked") {
			t.Errorf("second history request: %v", got)
		}
		if report.Totals.Connections != maxConnections {
			t.Errorf("%d connections", report.Totals.Connections)
		}
	})

	t.Run("connection closed after history and after the pull of an old uid", func(t *testing.T) {
		server := newServer(t, testserver.Options{})
		server.SetHook(func(ev testserver.Event) (fault testserver.Fault) {
			switch {
			case ev.Op == "history":
				fault.Drop = true
			case ev.Op == "pull" && strings.HasSuffix(ev.Path, "-note.md"):
				fault.Reply = `{"err":"gone"}`
			}
			return fault
		})
		opts, _ := newOptions(server)
		report, err := run(t.Context(), opts)
		must(t, err)
		if got, _ := fact(t, report, 4, "history of the note: reply").(string); !strings.HasPrefix(got, "no reply, the connection was closed") {
			t.Errorf("history reply: %v", got)
		}
		if got := fact(t, report, 4, "history of the note: connected again as A2, events replayed"); got == nil {
			t.Error("A did not connect again")
		}
		body, err := encodeJSON(fact(t, report, 4, "pull of the old uid: reply"))
		if must(t, err); string(body) != `{"err":"gone"}` {
			t.Errorf("pull reply %s", body)
		}
		// The test server closes B after the error of step 7, so this run needs
		// every connection of the limit but the last.
		if report.Totals.Connections != maxConnections+1 {
			t.Errorf("%d connections", report.Totals.Connections)
		}
	})

	t.Run("no echo, open after an error, rename with a body", func(t *testing.T) {
		server := newServer(t, testserver.Options{})
		server.SetEcho(false)
		server.SetRenameNeedsBody(true)
		server.SetHook(func(ev testserver.Event) (fault testserver.Fault) {
			if ev.Op == "pull" && ev.Path == "" {
				fault.Reply = `{"err":"not found"}`
			}
			return fault
		})
		opts, _ := newOptions(server)
		report, err := run(t.Context(), opts)
		must(t, err)
		if got := fact(t, report, 3, "first version: A1 gets an echo"); got != nil {
			t.Errorf("echo %v", got)
		}
		if got := fact(t, report, 7, "a ping after it on the same connection"); got != "pong" {
			t.Errorf("ping after an error: %v", got)
		}
		if got := fact(t, report, 10, "the server asks for the body"); got != true {
			t.Errorf("server asks for the body: %v", got)
		}
		if report.Totals.Connections != maxConnections-1 {
			t.Errorf("%d connections", report.Totals.Connections)
		}
	})

	t.Run("event between two pieces", func(t *testing.T) {
		server := newServer(t, testserver.Options{})
		server.SetHook(func(ev testserver.Event) (fault testserver.Fault) {
			if strings.HasSuffix(ev.Path, "-big.bin") {
				fault.MidPull = func() {
					waitFor(func() bool {
						for path := range server.Contents() {
							if strings.HasSuffix(path, "-small.md") {
								return true
							}
						}
						return false
					})
				}
			}
			return fault
		})
		opts, _ := newOptions(server)
		report, err := run(t.Context(), opts)
		must(t, err)
		if got := fact(t, report, 6, "the event comes between two pieces"); got != true {
			t.Errorf("event between two pieces: %v", got)
		}
	})

	t.Run("replies in an unknown shape", func(t *testing.T) {
		server := newServer(t, testserver.Options{})
		var once sync.Once
		server.SetHook(func(ev testserver.Event) (fault testserver.Fault) {
			if ev.Op == "history" {
				once.Do(func() { fault.Reply = `[1,"what"]` })
			}
			return fault
		})
		opts, _ := newOptions(server)
		report, err := run(t.Context(), opts)
		must(t, err)
		body, err := encodeJSON(fact(t, report, 4, "history of the note: reply"))
		if must(t, err); string(body) != `[1,"what"]` {
			t.Errorf("reply %s", body)
		}
	})
}

func TestSilence(t *testing.T) {
	for _, closes := range []bool{false, true} {
		server := newServer(t, testserver.Options{})
		opts, transcript := newOptions(server)
		opts.Idle = 600 * time.Millisecond
		opts.Pace.Keepalive = 100 * time.Millisecond
		if closes {
			opts.Progress = writerFunc(func(line []byte) {
				if bytes.HasPrefix(line, []byte("step 13")) {
					// Only A is to be closed, and it is the last but one.
					time.AfterFunc(100*time.Millisecond, func() {
						server.SetHook(func(ev testserver.Event) testserver.Fault {
							return testserver.Fault{Drop: ev.Op == "ping" && ev.Conn == 5}
						})
					})
				}
			})
		}
		report, err := run(t.Context(), opts)
		must(t, err)
		outcome, _ := fact(t, report, 13, "a ping after the silence").(string)
		if closes != strings.HasPrefix(outcome, "closed by the server") {
			t.Errorf("after the silence: %q", outcome)
		}

		pings := map[string]int{}
		inSilence := false
		for _, line := range lines(t, transcript) {
			message, _ := line.Message.(map[string]any)
			if line.Dir == "sent" && message["op"] == "init" {
				inSilence = line.Conn == "B3"
			}
			if inSilence && line.Dir == "sent" && message["op"] == "ping" {
				pings[line.Conn]++
			}
		}
		if pings["A3"] != 1 || pings["B3"] < 3 {
			t.Errorf("pings during the silence: %v", pings)
		}
	}
}

func TestDefaultLimits(t *testing.T) {
	if want := (limits{8, 150, 12 << 20, 25 * time.Minute}); defaultLimits != want {
		t.Fatalf("limits %+v", defaultLimits)
	}
	if defaultPace.Step != time.Second || defaultPace.Reply != 30*time.Second || defaultPace.Keepalive != 20*time.Second {
		t.Fatalf("pace %+v", defaultPace)
	}
}

func TestLimits(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*options)
		want   string
		check  func(totals) bool
	}{
		{"connections", func(o *options) { o.Limits.Connections = 2 }, "at most 2 connections", func(got totals) bool { return got.Connections == 2 }},
		{"messages", func(o *options) { o.Limits.Messages = 9 }, "at most 9 messages", func(got totals) bool { return got.MessagesSent == 9 }},
		{"bytes", func(o *options) { o.Limits.UploadBytes = 3 * mib }, "at most 3145728 bytes", func(got totals) bool { return got.BytesSent > 2*mib && got.BytesSent <= 3*mib }},
		{"time before a wait", func(o *options) { o.Limits.Duration = 10 * time.Second; o.Idle = time.Minute }, "at most 10s", func(got totals) bool { return got.Seconds < 10 }},
		{"time during a wait", func(o *options) { o.Limits.Duration = 300 * time.Millisecond; o.Pace.Settle = time.Minute }, "at most 300ms", func(got totals) bool { return got.Seconds < 5 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newServer(t, testserver.Options{})
			server.SetEcho(tc.name != "time during a wait")
			sent := countRequests(server)
			opts, _ := newOptions(server)
			tc.change(&opts)
			report, err := run(t.Context(), opts)
			if err == nil || !strings.Contains(err.Error(), "limit reached: "+tc.want) || !tc.check(report.Totals) {
				t.Fatalf("error %v, totals %+v", err, report.Totals)
			}
			if accepted, _ := server.Connections(); accepted != report.Totals.Connections || sent() > report.Totals.MessagesSent {
				t.Errorf("the server had %d connections and %d messages, totals %+v", accepted, sent(), report.Totals)
			}
		})
	}
}

func TestOtherVaultIsRefused(t *testing.T) {
	for _, name := range []string{"test", "Test ", "Test Vault", "Notes"} {
		server := newServer(t, testserver.Options{VaultName: name})
		opts, _ := newOptions(server)
		_, runErr := run(t.Context(), opts)
		_, cleanupErr := cleanup(t.Context(), opts)
		for _, err := range []error{runErr, cleanupErr} {
			if err == nil || !strings.Contains(err.Error(), "only works on a vault") {
				t.Errorf("vault %q: %v", name, err)
			}
		}
		if accepted, _ := server.Connections(); accepted != 0 {
			t.Errorf("vault %q was contacted", name)
		}
	}
}

func TestOnlyProbePathsAreSent(t *testing.T) {
	server := newServer(t, testserver.Options{InitialFiles: otherFiles})
	before := server.Contents()
	attempt := func(send func(*prober, *conn)) error {
		opts, _ := newOptions(server)
		p, err := newProber(t.Context(), opts)
		must(t, err)
		defer p.cancel()
		defer p.closeAll()
		return p.guard(func() { send(p, p.connect("A", 0, true)) })
	}
	note := func(path string) version { return version{path: path, body: []byte("x")} }

	for _, path := range []string{"note.md", "", "Ob1-probe-case.md", "dir/ob1-probe-not.md", "ob1-probe-x/../note.md", `ob1-probe-x\..\..\note.md`, "ob1-probe-x//y"} {
		for name, send := range map[string]func(*prober, *conn){
			"upload":      func(_ *prober, c *conn) { c.upload(note(path), "", allPieces) },
			"rename to":   func(_ *prober, c *conn) { c.upload(note(path), "ob1-probe-old", allPieces) },
			"rename from": func(_ *prober, c *conn) { c.upload(note("ob1-probe-new"), path+"/", allPieces) },
			"delete":      func(_ *prober, c *conn) { c.remove(path, false, 0, 0) },
			"folder":      func(_ *prober, c *conn) { c.createFolder(path) },
		} {
			if err := attempt(send); err == nil || !strings.Contains(err.Error(), "refusing to change") {
				t.Errorf("%s %q: %v", name, path, err)
			}
		}
	}
	for name, message := range map[string]any{
		"purge":           map[string]any{"op": "purge"},
		"restore":         map[string]any{"op": "restore", "uid": 1},
		"unreadable path": remotelist.PushRequest{Op: "push", Path: "note.md", Deleted: true},
	} {
		if err := attempt(func(_ *prober, c *conn) { c.request(message) }); err == nil || !strings.Contains(err.Error(), "refusing to send") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := attempt(func(p *prober, c *conn) { _ = c.send(websocket.BinaryMessage, []byte("x")) }); err == nil || !strings.Contains(err.Error(), "without an upload") {
		t.Errorf("piece without an upload: %v", err)
	}
	if !maps.Equal(server.Contents(), before) {
		t.Fatalf("the vault has changed: %q", server.Contents())
	}
}

func TestStopSendsNothingMore(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fault testserver.Fault
		want  string
	}{
		{"error reply", testserver.Fault{Reply: `{"err":"slow down"}`}, "slow down"},
		{"error status", testserver.Fault{Reply: `{"status":"err","msg":"enough"}`}, "enough"},
		{"closed", testserver.Fault{Drop: true}, "was closed by the server"},
		{"no reply", testserver.Fault{Silent: true}, "did not arrive on A1 within"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newServer(t, testserver.Options{})
			var mu sync.Mutex
			failed, after := false, 0
			server.SetHook(func(ev testserver.Event) testserver.Fault {
				mu.Lock()
				defer mu.Unlock()
				if failed {
					after++
				}
				if ev.Op == "chunk" && strings.HasSuffix(ev.Path, "-small.md") {
					failed = true
					return tc.fault
				}
				return testserver.Fault{}
			})
			opts, _ := newOptions(server)
			opts.Pace.Reply = time.Second
			report, err := run(t.Context(), opts)
			if err == nil || !strings.Contains(err.Error(), tc.want) || report.Stopped != err.Error() {
				t.Fatalf("error %v, report says %q", err, report.Stopped)
			}
			time.Sleep(50 * time.Millisecond)
			mu.Lock()
			defer mu.Unlock()
			if accepted, _ := server.Connections(); after != 0 || accepted != 2 {
				t.Errorf("%d requests after the failure, %d connections", after, accepted)
			}
			var names []string
			for _, path := range report.Remaining {
				names = append(names, strings.TrimPrefix(path, PathPrefix+report.RunID+"-"))
			}
			if !slices.Equal(names, []string{"big.bin", "empty.md", "note.md", "small.md"}) {
				t.Errorf("remaining paths %q", names)
			}
			if report.Steps[5].Status != "incomplete" || report.Steps[6].Status != "not run" {
				t.Errorf("step 6 is %q, step 7 %q", report.Steps[5].Status, report.Steps[6].Status)
			}
		})
	}
}

func TestRefusedConnection(t *testing.T) {
	server := newServer(t, testserver.Options{})
	opts, transcript := newOptions(server)
	server.SetHook(func(ev testserver.Event) testserver.Fault {
		return testserver.Fault{Reply: `{"res":"err","msg":"bad token ` + opts.Token + `"}`}
	})
	report, err := run(t.Context(), opts)
	if err == nil || !strings.Contains(err.Error(), "bad token <redacted>") {
		t.Fatalf("error %v", err)
	}
	if strings.Contains(transcript.String()+report.markdown()+err.Error(), opts.Token) {
		t.Error("the token was written")
	}
	if accepted, _ := server.Connections(); accepted != 1 {
		t.Errorf("%d connections", accepted)
	}
}

func TestInterrupt(t *testing.T) {
	server := newServer(t, testserver.Options{})
	opts, _ := newOptions(server)
	opts.Idle = time.Minute
	ctx, cancel := context.WithCancel(t.Context())
	opts.Progress = writerFunc(func(line []byte) {
		if bytes.HasPrefix(line, []byte("step 13")) {
			time.AfterFunc(20*time.Millisecond, cancel)
		}
	})
	report, err := run(ctx, opts)
	if err == nil || report.Stopped != "context canceled" || len(report.Remaining) != 3 {
		t.Fatalf("error %v, report %+v", err, report)
	}
}

func TestCommands(t *testing.T) {
	files := maps.Clone(otherFiles)
	files["ob1-probe-0-note.md"] = []byte("x")
	files["ob1-probe-0-dir/sub/note.md"] = []byte("x")
	server := newServer(t, testserver.Options{InitialFiles: files})
	dir := t.TempDir()
	t.Setenv("HOME", filepath.Join(dir, "home"))
	store, err := userstore.NewDefault()
	must(t, err)
	must(t, store.Save(userstore.UserState{Token: server.Token()}))
	vault := filepath.Join(dir, "vault")
	must(t, vaultstore.NewInDir(vault).Save(server.VaultState("probe-test")))
	execute := func(args ...string) (string, error) {
		command := newCommand(defaultLimits, fastPace)
		var out bytes.Buffer
		command.SetOut(&out)
		command.SetErr(&bytes.Buffer{})
		command.SetArgs(args)
		err := command.ExecuteContext(t.Context())
		return out.String(), err
	}

	out, err := execute("plan")
	if must(t, err); !strings.Contains(out, "14. Delete everything") || !strings.Contains(out, "8 connections, 150 messages") {
		t.Errorf("plan:\n%s", out)
	}
	if accepted, _ := server.Connections(); accepted != 0 {
		t.Fatal("plan made a connection")
	}

	transcript, report := filepath.Join(dir, "t.jsonl"), filepath.Join(dir, "r.md")
	_, err = execute("run", vault, "--transcript", transcript, "--report", report, "--idle", "10ms")
	must(t, err)
	var got Report
	body, err := os.ReadFile(filepath.Join(dir, "r.json"))
	must(t, err)
	must(t, json.Unmarshal(body, &got))
	markdown, err := os.ReadFile(report)
	must(t, err)
	if len(got.Steps) != 14 || got.Steps[13].Status != "done" || !strings.Contains(string(markdown), "## Step 14:") {
		t.Errorf("report:\n%s", markdown)
	}

	connections, _ := server.Connections()
	if _, err = execute("run", vault, "--transcript", filepath.Join(dir, "new.jsonl"), "--report", report); !errors.Is(err, os.ErrExist) {
		t.Errorf("run over an old report: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "new.jsonl")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused run left a file: %v", err)
	}
	if accepted, _ := server.Connections(); accepted != connections {
		t.Error("a refused run made a connection")
	}

	out, err = execute("cleanup", vault, "--transcript", filepath.Join(dir, "c.jsonl"))
	must(t, err)
	if out != "ob1-probe-0-dir/sub/note.md\nob1-probe-0-note.md\nob1-probe-0-dir/sub\nob1-probe-0-dir\n" {
		t.Errorf("deleted:\n%s", out)
	}
	if accepted, _ := server.Connections(); accepted != connections+1 {
		t.Errorf("cleanup made %d connections", accepted-connections)
	}
	left := server.Contents()
	delete(left, "dir/")
	for path, body := range otherFiles {
		if left[path] != string(body) {
			t.Errorf("%s is gone or changed", path)
		}
	}
	if len(left) != len(otherFiles) {
		t.Errorf("left in the vault: %q", left)
	}
}

type writerFunc func([]byte)

func (f writerFunc) Write(data []byte) (int, error) {
	f(data)
	return len(data), nil
}

func newServer(t *testing.T, opts testserver.Options) *testserver.Server {
	t.Helper()
	if opts.VaultName == "" {
		opts.VaultName = VaultName
	}
	opts.Token = "secret-token-1234"
	server, err := testserver.New(opts)
	must(t, err)
	t.Cleanup(server.Close)
	return server
}

func newOptions(server *testserver.Server) (options, *bytes.Buffer) {
	transcript := &bytes.Buffer{}
	return options{
		Vault:      server.VaultState("probe-test"),
		Token:      server.Token(),
		Transcript: transcript,
		Idle:       50 * time.Millisecond,
		Limits:     defaultLimits,
		Pace:       fastPace,
	}, transcript
}

// countRequests counts what the server receives, apart from init.
func countRequests(server *testserver.Server) func() int {
	var mu sync.Mutex
	count := 0
	server.SetHook(func(ev testserver.Event) testserver.Fault {
		mu.Lock()
		defer mu.Unlock()
		if ev.Op != "replay" {
			count++
		}
		return testserver.Fault{}
	})
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return count
	}
}

func lines(t *testing.T, transcript *bytes.Buffer) []transcriptLine {
	t.Helper()
	var out []transcriptLine
	for text := range strings.Lines(transcript.String()) {
		var line transcriptLine
		must(t, json.Unmarshal([]byte(text), &line))
		out = append(out, line)
	}
	return out
}

func fact(t *testing.T, report *Report, step int, what string) any {
	t.Helper()
	for _, fact := range report.Steps[step-1].Facts {
		if fact.What == what {
			return fact.Value
		}
	}
	t.Errorf("step %d has no fact %q", step, what)
	return nil
}

func waitFor(done func() bool) {
	for deadline := time.Now().Add(5 * time.Second); !done() && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
