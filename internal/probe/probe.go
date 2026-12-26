// Package probe runs one scripted pass against a sync server and records what the
// server does. It does not judge the replies: the script goes on after a reply in
// an unknown shape, and ends at the first error that it did not ask for. See
// spec/real-server-probe.md.
package probe

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/wojas/ob1/internal/remotelist"
	"github.com/wojas/ob1/internal/vaultcrypto"
	"github.com/wojas/ob1/internal/vaultstore"
)

type options struct {
	Vault      vaultstore.VaultState
	Token      string
	Transcript io.Writer
	Progress   io.Writer
	Idle       time.Duration // the silence of step 13
	Limits     limits
	Pace       pace
}

type totals struct {
	Connections      int     `json:"connections"`
	MessagesSent     int     `json:"messages_sent"`
	MessagesReceived int     `json:"messages_received"`
	BytesSent        int64   `json:"body_bytes_sent"`
	BytesReceived    int64   `json:"body_bytes_received"`
	Seconds          float64 `json:"seconds"`
}

type prober struct {
	opts     options
	limits   limits
	pace     pace
	codec    remotelist.Codec
	ctx      context.Context
	cancel   context.CancelFunc
	started  time.Time
	deadline time.Time
	report   *Report
	script   script // only used by the steps

	mu         sync.Mutex
	err        error         // why the run ends; nothing is sent after it
	changed    chan struct{} // closed and replaced when something was received
	transcript *transcript
	totals     totals
	conns      []*conn
	roles      map[string]int              // connections opened per letter
	state      map[string]*remotelist.Push // newest event per path, of all connections
	highest    int64                       // highest uid or cursor seen
	remains    map[string]bool             // probe paths that probably exist; true for a folder
	unexpected []string                    // frames that no request asked for
}

func newProber(ctx context.Context, opts options) (*prober, error) {
	if err := checkVaultName(opts.Vault.VaultName); err != nil {
		return nil, err
	}
	if opts.Token == "" {
		return nil, errors.New("no account token")
	}
	codec, err := remotelist.NewCodec(opts.Vault)
	if err != nil {
		return nil, err
	}
	if opts.Progress == nil {
		opts.Progress = io.Discard
	}
	p := &prober{
		opts:       opts,
		limits:     opts.Limits,
		pace:       opts.Pace,
		codec:      codec,
		started:    time.Now(),
		changed:    make(chan struct{}),
		transcript: &transcript{out: opts.Transcript, codec: codec, secrets: []string{opts.Token, opts.Vault.KeyHash}},
		roles:      make(map[string]int),
		state:      make(map[string]*remotelist.Push),
		remains:    make(map[string]bool),
	}
	p.deadline = p.started.Add(p.limits.Duration)
	p.ctx, p.cancel = context.WithDeadlineCause(ctx, p.deadline, p.timeLimit())
	context.AfterFunc(p.ctx, func() { p.fail(context.Cause(p.ctx)) })
	return p, nil
}

// stopped is the panic that takes the script out of the step it is in.
type stopped struct{}

// guard runs a part of the script and returns why it ended early, if it did.
func (p *prober) guard(part func()) error {
	func() {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(stopped); !ok {
					panic(r)
				}
			}
		}()
		part()
		p.check()
	}()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

// stop ends the run. Only the script may call it, because it panics.
func (p *prober) stop(err error) {
	p.fail(err)
	panic(stopped{})
}

func (p *prober) check() {
	p.mu.Lock()
	err := p.err
	p.mu.Unlock()
	if err != nil {
		panic(stopped{})
	}
}

// fail makes the run end. Only the first reason counts.
func (p *prober) fail(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failLocked(err)
}

func (p *prober) failLocked(err error) {
	if p.err == nil {
		p.err = errors.New(p.transcript.hide(err.Error()))
	}
	p.wakeLocked()
}

func (p *prober) wakeLocked() {
	close(p.changed)
	p.changed = make(chan struct{})
}

// closeAll ends all connections. It sends no messages.
func (p *prober) closeAll() {
	p.mu.Lock()
	conns := slices.Clone(p.conns)
	p.mu.Unlock()
	for _, c := range conns {
		c.close()
	}
}

// sleep ends the run if the time limit would pass during the wait.
func (p *prober) sleep(d time.Duration) {
	p.check()
	if time.Now().Add(d).After(p.deadline) {
		p.stop(p.timeLimit())
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		p.mu.Lock()
		err, changed := p.err, p.changed
		p.mu.Unlock()
		if err != nil {
			panic(stopped{})
		}
		select {
		case <-changed:
		case <-timer.C:
			return
		}
	}
}

func (p *prober) progress(format string, args ...any) {
	fmt.Fprintln(p.opts.Progress, p.transcript.hide(fmt.Sprintf(format, args...)))
}

// remaining returns the paths that probably still exist, in an order in which
// they can be deleted.
func (p *prober) remaining() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return deletionOrder(p.remains)
}

// deletionOrder puts files first, then folders with the deepest first. The value of
// a path is true for a folder.
func deletionOrder(paths map[string]bool) []string {
	return slices.SortedFunc(maps.Keys(paths), func(a, b string) int {
		switch {
		case paths[a] != paths[b]:
			if paths[b] {
				return -1
			}
			return 1
		case paths[a] && strings.Count(a, "/") != strings.Count(b, "/"):
			return strings.Count(b, "/") - strings.Count(a, "/")
		}
		return cmp.Compare(a, b)
	})
}

// run goes through all steps. There is a report even when it returns an error.
func run(ctx context.Context, opts options) (*Report, error) {
	return runScript(ctx, opts, steps, func(s *script) error {
		if !s.sameListing {
			return errors.New("the final listing differs from the first one, see step 14 in the report")
		}
		return nil
	})
}

// runScript goes through the given steps. check is for a run that came to its end.
func runScript(ctx context.Context, opts options, steps []step, check func(*script) error) (*Report, error) {
	p, err := newProber(ctx, opts)
	if err != nil {
		return nil, err
	}
	defer p.cancel()
	id := make([]byte, 4)
	if _, err := rand.Read(id); err != nil {
		return nil, err
	}
	p.script.id = hex.EncodeToString(id)
	p.report = newReport(p.script.id, p.started, p.opts.Idle, steps)

	err = p.guard(func() {
		for i, step := range steps {
			if i > 0 {
				p.sleep(p.pace.Step)
			}
			p.progress("step %d: %s", i+1, step.title)
			p.report.begin(i)
			step.run(p)
			p.check()
			p.report.end()
		}
	})
	p.closeAll()

	p.mu.Lock()
	p.totals.Seconds = time.Since(p.started).Round(time.Millisecond).Seconds()
	p.report.Totals = p.totals
	p.report.Unexpected = p.unexpected
	p.mu.Unlock()
	if err != nil {
		p.report.Stopped = err.Error()
	}
	p.report.Remaining = p.remaining()
	if err == nil && len(p.report.Remaining) != 0 {
		err = errors.New("some paths of the probe probably still exist")
	}
	if err == nil {
		err = check(&p.script)
	}
	return p.report, err
}

// cleanup deletes everything in the vault that has the prefix of the probe, and
// returns what it deleted, also with an error.
func cleanup(ctx context.Context, opts options) (deleted []string, err error) {
	p, err := newProber(ctx, opts)
	if err != nil {
		return nil, err
	}
	defer p.cancel()
	err = p.guard(func() {
		c := p.connect("C", 0, true)
		found := make(map[string]bool)
		files := make(map[string]*remotelist.Push)
		for _, f := range c.replay {
			if f.unreadable {
				p.progress("left alone, its path cannot be read: uid %d", f.push.UID)
			}
			if !strings.HasPrefix(f.push.Path, PathPrefix) {
				continue
			}
			delete(found, f.push.Path)
			if !f.push.Deleted {
				found[f.push.Path] = f.push.Folder
				files[f.push.Path] = f.push
			}
		}
		p.progress("%d paths of the probe found", len(found))
		for _, path := range deletionOrder(found) {
			reply := c.remove(path, found[path], files[path].CTime, files[path].MTime)
			if reply.isOK() || c.event(reply.index, path, true) != nil {
				deleted = append(deleted, path)
				p.progress("deleted %s", path)
				continue
			}
			p.progress("not known if deleted: %s, the reply was %s", path, reply)
		}
		if len(deleted) != len(found) {
			p.stop(errors.New("some deletions were not confirmed"))
		}
	})
	p.closeAll()
	return deleted, err
}

func hashOf(body []byte) string { return vaultcrypto.PlaintextHash(body) }
