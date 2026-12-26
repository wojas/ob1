package gitjournal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp/capability"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	"golang.org/x/crypto/ssh"
)

const (
	// pushLoadLimit is the size up to which objects are loaded when a push is
	// prepared. Larger ones are streamed from disk.
	pushLoadLimit = 4096
	// cancelGrace is how long a cancelled push may take to clean up before it
	// is left behind. go-git cannot cancel connecting to an ssh server.
	cancelGrace = 2 * time.Second
)

// pusher sends the branch to the remote from its own goroutine.
//
// It does not use go-git's Remote.Push. That walks the whole history on both
// sides for every push, loads everything it sends into memory, and does not
// tell a rejected push from other errors.
type pusher struct {
	j        *Journal
	endpoint transport.Endpoint
	auth     transport.AuthMethod // nil: go-git's default
	interval time.Duration
	backoff  time.Duration // maximum
	timeout  time.Duration
	logger   *slog.Logger

	tips    chan plumbing.Hash // newest tip, at most one
	closing chan struct{}
	done    chan struct{}
	ctx     context.Context
	cancel  context.CancelFunc
}

// parseRemote checks a URL or path to push to.
func parseRemote(target string, key ssh.Signer) (ep *transport.Endpoint, auth transport.AuthMethod, err error) {
	ep, err = transport.NewEndpoint(target)
	if err == nil {
		_, err = client.NewClient(ep)
	}
	if err != nil {
		// Leave out the error, which may have the URL with a password.
		return nil, nil, fmt.Errorf("%w: push remote %q: unsupported or invalid URL", ErrInvalidOptions, redactURL(target))
	}
	if key != nil {
		auth, err = keyAuth(ep, key)
	}
	return ep, auth, err
}

func newPusher(j *Journal, cfg *config.Config, opts Options) (*pusher, error) {
	target := opts.PushRemote
	named := false
	if r, ok := cfg.Remotes[target]; ok {
		named = true
		if len(r.URLs) == 0 {
			return nil, fmt.Errorf("%w: %w: %q has no URL", ErrInvalidOptions, ErrRemoteConfig, target)
		}
		target = r.URLs[len(r.URLs)-1] // a pushurl comes last
		if ep, err := transport.NewEndpoint(target); err == nil && ep.Protocol == "file" && !strings.Contains(target, "://") {
			target = resolve(opts.Path, target)
		}
	} else if !strings.ContainsAny(target, `/\:`) {
		return nil, fmt.Errorf("%w: %w: %q is not in the repository config, and is not a URL or path", ErrInvalidOptions, ErrRemoteConfig, target)
	}
	ep, auth, err := parseRemote(target, opts.PushKey)
	if err != nil && named {
		err = fmt.Errorf("%w: %w", ErrRemoteConfig, err)
	}
	if err != nil {
		return nil, err
	}
	p := &pusher{
		j:        j,
		endpoint: *ep,
		auth:     auth,
		interval: durationOr(opts.PushInterval, time.Minute),
		backoff:  durationOr(opts.PushMaxBackoff, time.Hour),
		timeout:  durationOr(opts.PushTimeout, 30*time.Minute),
		tips:     make(chan plumbing.Hash, 1),
		logger:   opts.Logger,
		closing:  make(chan struct{}),
		done:     make(chan struct{}),
	}
	if p.logger == nil {
		p.logger = slog.New(slog.DiscardHandler)
	}
	p.backoff = max(p.backoff, p.interval)
	p.ctx, p.cancel = context.WithCancel(context.Background())
	return p, nil
}

func durationOr(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

func redactURL(s string) string {
	scheme, rest, ok := strings.Cut(s, "://")
	if !ok {
		return s
	}
	if i := strings.LastIndex(rest, "@"); i >= 0 {
		rest = "***" + rest[i:]
	}
	return scheme + "://" + rest
}

// notify announces a new tip. The caller holds Journal.lock, so there is only
// one sender and this never blocks.
func (p *pusher) notify(tip plumbing.Hash) {
	select {
	case <-p.tips:
	default:
	}
	p.tips <- tip
}

// stop makes one last push if needed, waits for it until ctx is done, and stops
// the goroutine.
func (p *pusher) stop(ctx context.Context) {
	defer p.cancel()
	if ctx.Err() == nil {
		close(p.closing)
		select {
		case <-p.done:
			return
		case <-ctx.Done():
		}
	}
	p.cancel()
	<-p.done
}

func (p *pusher) run(tip plumbing.Hash) {
	defer close(p.done)
	pending := !tip.IsZero()
	delay := p.interval
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		var due <-chan time.Time // nil: nothing to push
		if pending {
			due = timer.C
		}
		last := false
		select {
		case <-p.ctx.Done():
			return
		case tip = <-p.tips:
			if !pending {
				pending = true
				timer.Reset(delay)
			}
			continue
		case <-p.closing:
			last = true
			select {
			case tip = <-p.tips:
				pending = true
			default:
			}
		case <-due:
		}
		if pending {
			err := p.attempt(tip)
			if p.report(tip, err) {
				return // rejected
			}
			pending = err != nil
			if err != nil {
				timer.Reset(delay)
				delay = min(delay*2, p.backoff)
			} else {
				delay = p.interval
			}
		}
		if last {
			return
		}
	}
}

// report notes the outcome of a push in the status. It returns true if there is
// no point in trying again.
func (p *pusher) report(tip plumbing.Hash, err error) (rejected bool) {
	st := &p.j.status
	p.j.mu.Lock()
	if err == nil {
		st.PushError = ""
		st.PushTime = time.Now()
		st.PushPending = st.Commit != tip.String()
	} else {
		st.PushError = p.redact(err.Error())
		st.PushRejected = errors.Is(err, ErrPushRejected)
	}
	now := *st
	p.j.mu.Unlock()

	if err == nil {
		p.logger.Info("journal pushed", "branch", now.Branch, "commit", tip.String())
	} else {
		p.logger.Warn("cannot push the journal", "branch", now.Branch, "error", now.PushError, "gives_up", now.PushRejected)
	}
	return now.PushRejected
}

// redact removes the password from msg. For http(s) a user name without a
// password is usually a token, so it is treated the same.
func (p *pusher) redact(msg string) string {
	secret := p.endpoint.Password
	if secret == "" && strings.HasPrefix(p.endpoint.Protocol, "http") {
		secret = p.endpoint.User
	}
	if secret == "" {
		return msg
	}
	for _, s := range []string{secret, url.QueryEscape(secret), url.PathEscape(secret)} {
		msg = strings.ReplaceAll(msg, s, "***")
	}
	return msg
}

// attempt pushes tip, and returns soon after the timeout or a cancellation even
// if go-git does not.
func (p *pusher) attempt(tip plumbing.Hash) error {
	ctx, cancel := context.WithTimeout(p.ctx, p.timeout)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- p.push(ctx, tip) }()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
	}
	select {
	case err := <-result:
		return err
	case <-time.After(cancelGrace):
		return ctx.Err()
	}
}

func (p *pusher) push(ctx context.Context, tip plumbing.Hash) (err error) {
	ep := p.endpoint // copied, because http changes it after a redirect
	c, err := client.NewClient(&ep)
	if err != nil {
		return err
	}
	sess, err := c.NewReceivePackSession(&ep, p.auth)
	if err != nil {
		return err
	}
	defer sess.Close()
	if err := ctx.Err(); err != nil {
		return err
	}
	adv, err := sess.AdvertisedReferencesContext(ctx)
	if err != nil {
		return err
	}
	ref := p.j.store.ref
	old := adv.References[ref.String()] // zero if missing
	if old == tip {
		return nil
	}

	// A separate object store, because go-git's is not safe for concurrent use.
	s := &store{dir: p.j.store.dir, objects: openObjects(p.j.store.dir, pushLoadLimit)}
	hashes, err := s.missing(ctx, tip, old)
	if err != nil {
		return err
	}
	req := packp.NewReferenceUpdateRequestFromCapabilities(adv.Capabilities)
	req.Commands = []*packp.Command{{Name: ref, Old: old, New: tip}}
	pr, pw := io.Pipe()
	req.Packfile = pr
	packed := make(chan struct{})
	go func() {
		defer close(packed)
		refDeltas := !adv.Capabilities.Supports(capability.OFSDelta)
		_, err := packfile.NewEncoder(pw, s.objects, refDeltas).Encode(hashes, 0)
		pw.CloseWithError(err)
	}()
	defer func() {
		pr.Close() // unblocks the encoder if the push failed
		<-packed
	}()
	_, err = sess.ReceivePack(ctx, req)
	return err
}

// missing lists the objects of tip that a repository with the commit old does
// not have. It returns ErrPushRejected if old is not an ancestor of tip.
func (s *store) missing(ctx context.Context, tip, old plumbing.Hash) ([]plumbing.Hash, error) {
	var (
		commits []*object.Commit
		found   = old.IsZero()
		seen    = map[plumbing.Hash]bool{}
		todo    = []plumbing.Hash{tip}
	)
	for len(todo) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		h := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if h == old {
			found = true
			continue
		}
		if seen[h] {
			continue
		}
		seen[h] = true
		c, err := s.readCommit(h)
		if err != nil {
			return nil, err
		}
		commits = append(commits, c)
		todo = append(todo, c.ParentHashes...)
	}
	if !found {
		return nil, ErrPushRejected
	}

	var out []plumbing.Hash
	for _, c := range commits {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out = append(out, c.Hash)
		base := plumbing.ZeroHash
		if len(c.ParentHashes) > 0 {
			parent, err := s.readCommit(c.ParentHashes[0])
			if err != nil {
				return nil, err
			}
			base = parent.TreeHash
		}
		if err := s.newInTree(c.TreeHash, base, seen, &out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// newInTree appends the tree h and everything in it that is not at the same
// path in the tree base, which the remote has or is about to get.
func (s *store) newInTree(h, base plumbing.Hash, seen map[plumbing.Hash]bool, out *[]plumbing.Hash) error {
	if h == base || seen[h] {
		return nil
	}
	seen[h] = true
	*out = append(*out, h)
	entries, err := s.readTree(h)
	if err != nil {
		return err
	}
	old := map[string]object.TreeEntry{}
	if !base.IsZero() {
		list, err := s.readTree(base)
		if err != nil {
			return err
		}
		for _, e := range list {
			old[e.Name] = e
		}
	}
	for _, e := range entries {
		prev := old[e.Name]
		switch {
		case e.Mode == filemode.Submodule || e.Hash == prev.Hash:
		case e.Mode == filemode.Dir:
			sub := plumbing.ZeroHash
			if prev.Mode == filemode.Dir {
				sub = prev.Hash
			}
			if err := s.newInTree(e.Hash, sub, seen, out); err != nil {
				return err
			}
		case !seen[e.Hash]:
			seen[e.Hash] = true
			*out = append(*out, e.Hash)
		}
	}
	return nil
}
