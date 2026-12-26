package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/wojas/ob1/internal/testserver"
)

// These tests run ob1 as a process of its own, because they are about signals
// and about two programs in one directory.

const runMainEnv = "OB1_TEST_RUN_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(runMainEnv) != "" {
		main()
	}
	os.Exit(m.Run())
}

type process struct {
	t      *testing.T
	cmd    *exec.Cmd
	output lockedBuffer
	done   chan struct{} // closed when it has ended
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

// start runs ob1 in the working directory of the test.
func (h *cliHarness) start(args ...string) *process {
	h.t.Helper()
	p := &process{t: h.t, cmd: exec.Command(os.Args[0], args...), done: make(chan struct{})}
	p.cmd.Env = append(os.Environ(), runMainEnv+"=1")
	p.cmd.Stdout, p.cmd.Stderr = &p.output, &p.output
	if err := p.cmd.Start(); err != nil {
		h.t.Fatal(err)
	}
	go func() {
		_ = p.cmd.Wait()
		close(p.done)
	}()
	h.t.Cleanup(func() {
		_ = p.cmd.Process.Kill()
		<-p.done
	})
	return p
}

func (p *process) signal(sig os.Signal) {
	p.t.Helper()
	if err := p.cmd.Process.Signal(sig); err != nil {
		p.t.Fatal(err)
	}
}

// wait returns the exit code, or -1 if a signal ended the process.
func (p *process) wait() int {
	p.t.Helper()
	select {
	case <-p.done:
	case <-time.After(20 * time.Second):
		p.t.Fatalf("the process does not end:\n%s", p.output.String())
	}
	return p.cmd.ProcessState.ExitCode()
}

func (p *process) waitForOutput(want string) {
	p.t.Helper()
	eventually(p.t, "output "+want, p.output.String, func() bool { return strings.Contains(p.output.String(), want) })
}

func eventually(t *testing.T, what string, details func() string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timeout: %s\n%s", what, details())
		}
	}
}

func TestSignalStopsACommandThatWaitsForTheServer(t *testing.T) {
	server, err := testserver.New(testserver.Options{InitialFiles: map[string][]byte{"a.md": []byte("a")}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Close)
	cli := newCLIHarness(t, server.APIBaseURL())
	loginAndSetup(t, cli, server)

	pulling := make(chan struct{}, 1)
	server.SetHook(func(ev testserver.Event) testserver.Fault {
		if ev.Op != "pull" {
			return testserver.Fault{}
		}
		pulling <- struct{}{}
		return testserver.Fault{Silent: true}
	})
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		p := cli.start("pull")
		<-pulling
		p.signal(sig)
		if code := p.wait(); code != 1 || !strings.Contains(p.output.String(), "interrupted") {
			t.Fatalf("%v: exit code %d:\n%s", sig, code, p.output.String())
		}
	}
	if _, err := os.Stat("a.md"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a.md: %v", err)
	}
}
