// Package mirrorjournal keeps a history of the mirror of a sync engine in a git
// repository, see package gitjournal.
//
// One worker does everything that touches the repository. The engine only tells it
// which paths have changed, so git can neither delay nor fail a sync or a write to
// the vault. The worker reads the bodies from the engine when it records them, and
// commits a burst of changes at once.
//
// Whenever changes may have been missed, the worker compares the branch with all
// files of the vault, and makes up for the difference in one commit: at the start,
// after a failure, and after more changes than it wants to remember.
package mirrorjournal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/ssh"

	"github.com/wojas/ob1/internal/gitjournal"
	"github.com/wojas/ob1/internal/syncengine"
)

// MaxTextSize is the size in bytes from which a text file is left out, unless
// Options.All is set. Every commit stores a changed file completely.
const MaxTextSize = 5 << 20

// Options configures a Worker. Repo, Branch and VaultDir are required.
type Options struct {
	Repo   string // see gitjournal.Options.Path
	Branch string
	// All records all files, instead of only UTF-8 text up to MaxTextSize.
	All bool

	AuthorName   string
	AuthorEmail  string
	PushRemote   string
	PushInterval time.Duration
	SSHKey       string // private key file for an ssh remote, instead of an ssh-agent

	VaultDir  string // the directory with .ob1
	MirrorDir string // empty if the mirror is in .ob1
	Logger    *slog.Logger

	// Zero values mean the defaults.
	Debounce   time.Duration // commit after this much silence (2 s)
	MaxDelay   time.Duration // or this long after the first change (30 s)
	MaxPending int           // compare everything if more paths than this have changed (10,000)
	RetryMin   time.Duration // first wait after a failure (5 s)
	RetryMax   time.Duration // the wait doubles up to this (5 min)
	FlushLimit time.Duration // for recording what is pending at the end (3 s)
	PushLimit  time.Duration // for pushing it (5 s)
}

// Source is the part of a sync engine that the worker needs.
type Source interface {
	Read(path string) (syncengine.File, error)
	Entries() []syncengine.Entry
	WaitSynced(ctx context.Context) error
}

// Status is the "journal" section of GET /api/status.
type Status struct {
	Enabled    bool      `json:"enabled"`
	Repo       string    `json:"repo"`
	Branch     string    `json:"branch"`
	Content    string    `json:"content"`          // "text" or "all"
	Commit     string    `json:"commit,omitempty"` // tip of the branch
	CommitTime time.Time `json:"commit_time,omitzero"`
	// Pending is the number of changed files that are not recorded yet.
	Pending int `json:"pending"`
	// ReconcilePending says that all files are to be compared with the branch, now
	// or later. Pending does not count what that will find.
	ReconcilePending bool `json:"reconcile_pending"`
	// Stopped says why nothing is recorded until somebody does something.
	Stopped   string      `json:"stopped,omitempty"`
	LastError string      `json:"last_error,omitempty"` // cleared by a success
	RetryAt   time.Time   `json:"retry_at,omitzero"`
	Push      *PushStatus `json:"push,omitempty"` // nil without a remote
}

type PushState string

const (
	PushDone     PushState = "done"     // the remote has everything that is recorded
	PushPending  PushState = "pending"  // the next push is due within the interval
	PushFailing  PushState = "failing"  // the last push failed and will be repeated
	PushRejected PushState = "rejected" // the remote branch has other commits; no more pushes
)

type PushStatus struct {
	Remote    string    `json:"remote"` // without credentials
	State     PushState `json:"state"`
	LastPush  time.Time `json:"last_push,omitzero"`
	LastError string    `json:"last_error,omitempty"`
}

// Worker records the changes of a mirror. Use its methods in this order: New,
// Open, Start, Stop before the engine closes, and Close after that.
type Worker struct {
	opts   Options
	seen   seenBranch
	key    ssh.Signer // of Options.SSHKey, or nil
	logger *slog.Logger
	source Source

	ctx     context.Context // for work in the repository
	cancel  context.CancelFunc
	closing chan struct{}
	done    chan struct{} // closed when the loop has ended; nil before Start
	wake    chan struct{}
	synced  bool // only used by the loop

	mu        sync.Mutex
	journal   *gitjournal.Journal // nil while the repository cannot be opened
	pending   map[string]syncengine.Source
	first     time.Time // when the oldest pending change came in
	last      time.Time // and the newest
	active    int       // changes that are being recorded
	reconcile bool      // pending is not enough
	comparing bool      // a comparison is running
	failures  int
	retryAt   time.Time
	lastErr   string
	stopped   string
	ended     bool // the loop has ended, so Observe records
	flushLeft time.Duration
}

// New checks the options as far as that is possible without changing anything.
func New(opts Options) (*Worker, error) {
	for _, d := range []struct {
		value    *time.Duration
		fallback time.Duration
	}{
		{&opts.Debounce, 2 * time.Second},
		{&opts.MaxDelay, 30 * time.Second},
		{&opts.RetryMin, 5 * time.Second},
		{&opts.RetryMax, 5 * time.Minute},
		{&opts.FlushLimit, 3 * time.Second},
		{&opts.PushLimit, 5 * time.Second},
	} {
		if *d.value <= 0 {
			*d.value = d.fallback
		}
	}
	if opts.MaxPending <= 0 {
		opts.MaxPending = 10000
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if err := checkPlace(opts.Repo, opts.VaultDir, opts.MirrorDir); err != nil {
		return nil, fmt.Errorf("git repository %s: %w", opts.Repo, err)
	}
	// As it was given, because a link to a disk that is not mounted cannot be resolved.
	name, err := filepath.Abs(opts.Repo)
	if err != nil {
		return nil, fmt.Errorf("git repository %s: %w", opts.Repo, err)
	}
	repo, err := resolve(opts.Repo)
	if err != nil {
		return nil, fmt.Errorf("git repository %s: %w", opts.Repo, err)
	}
	opts.Repo = repo
	var key ssh.Signer
	if opts.SSHKey != "" {
		if key, err = gitjournal.LoadSSHKey(opts.SSHKey); err != nil {
			return nil, fmt.Errorf("the ssh key file for the git journal cannot be used: %w", err)
		}
	}
	w := &Worker{
		opts:      opts,
		seen:      seenBranch{file: filepath.Join(opts.VaultDir, ".ob1", seenFileName), repo: name, branch: opts.Branch},
		key:       key,
		logger:    opts.Logger,
		closing:   make(chan struct{}),
		wake:      make(chan struct{}, 1),
		reconcile: true,
		flushLeft: opts.FlushLimit,
	}
	w.ctx, w.cancel = context.WithCancel(context.Background())
	return w, nil
}

// DefaultBranch is a branch name for this machine.
func DefaultBranch() string {
	host, _ := os.Hostname()
	return "ob1/" + branchPart(host)
}

// branchPart turns a host name into something that is valid in a branch name. The
// domain is left out, because on a laptop it changes with the network.
func branchPart(host string) string {
	host, _, _ = strings.Cut(host, ".")
	host = strings.Trim(strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' {
			return r
		}
		return '-'
	}, host), "-")
	if host == "" {
		return "journal"
	}
	return host
}

// Open opens the repository, and creates it if there never was one. It only fails if
// the options can never work. Anything else is a problem that can go away, so the
// worker reports it in the status and tries again. That includes a repository of which a
// part is missing.
func (w *Worker) Open() error {
	err := w.open()
	if errors.Is(err, gitjournal.ErrInvalidOptions) && !w.restoring(err) {
		return fmt.Errorf("git repository %s: %w", w.opts.Repo, err)
	}
	if err != nil {
		w.failed("open the repository", err)
	}
	return nil
}

// restoring reports whether err can come from a repository that worked before, and has not
// got its config back yet.
func (w *Worker) restoring(err error) bool {
	last, _ := w.seen.last()
	return last != "" && errors.Is(err, gitjournal.ErrRemoteConfig)
}

func (w *Worker) open() error {
	// Again, because folders can have come into being.
	if err := checkPlace(w.opts.Repo, w.opts.VaultDir, w.opts.MirrorDir); err != nil {
		return err
	}
	last, err := w.seen.last()
	if err != nil {
		return err
	}
	// Only the owner may read the notes in a new repository. A missing parent is an
	// error, because it can mean that a disk is not mounted.
	created := false
	if _, err := os.Stat(w.opts.Repo); errors.Is(err, fs.ErrNotExist) && last == "" {
		if err := os.Mkdir(w.opts.Repo, 0o700); err != nil {
			return err
		}
		created = true
	}
	journal, err := gitjournal.Open(gitjournal.Options{
		Path:         w.opts.Repo,
		Branch:       w.opts.Branch,
		Last:         last,
		AuthorName:   w.opts.AuthorName,
		AuthorEmail:  w.opts.AuthorEmail,
		PushRemote:   w.opts.PushRemote,
		PushInterval: w.opts.PushInterval,
		PushKey:      w.key,
		Logger:       w.logger,
	})
	if err != nil {
		if created {
			_ = os.Remove(w.opts.Repo) // only if it is still empty
		}
		return err
	}
	commit := journal.Status().Commit
	w.logger.Info("git journal opened", "repo", w.opts.Repo, "branch", w.opts.Branch, "commit", commit)
	w.remember(commit)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.journal = journal
	return nil
}

// remember notes the tip of the branch for the next start.
func (w *Worker) remember(commit string) {
	if commit == "" {
		return
	}
	if err := w.seen.save(commit); err != nil {
		w.logger.Warn("cannot record where the branch of the git journal is; if it is missing at the next start, ob1 would begin a new one", "error", err)
	}
}

// Start starts to record. The first thing is a comparison with all files, once
// they are synchronized.
func (w *Worker) Start(source Source) {
	w.source = source
	w.done = make(chan struct{})
	go w.run()
}

// Observe is told about changes, see syncengine.Config.Observer. It returns at
// once, except between Stop and Close: then it records them itself, within
// FlushLimit in all, because the engine closes the mirror after it returns.
func (w *Worker) Observe(changes []syncengine.Change) {
	w.mu.Lock()
	if !w.reconcile {
		if w.pending == nil {
			w.pending = make(map[string]syncengine.Source)
		}
		now := time.Now()
		if len(w.pending) == 0 {
			w.first = now
		}
		w.last = now
		for _, change := range changes {
			w.pending[change.Path] = change.Source
		}
		if len(w.pending) > w.opts.MaxPending {
			w.pending, w.reconcile = nil, true
		}
	}
	ended := w.ended
	w.mu.Unlock()
	if ended {
		w.flush()
		return
	}
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *Worker) run() {
	defer close(w.done)
	for w.wait() {
		w.step()
	}
	if w.recordable() {
		w.record(w.ctx)
	}
}

// wait returns when there is something to do now, or false when it is time to
// stop.
func (w *Worker) wait() bool {
	for {
		var due <-chan time.Time
		if at, ok := w.due(); ok {
			due = time.After(time.Until(at))
		}
		select {
		case <-w.closing:
			return false
		case <-w.wake:
		case <-due:
			return !isDone(w.closing)
		}
	}
}

func (w *Worker) due() (time.Time, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	switch {
	case w.reconcile || w.journal == nil:
		return w.retryAt, true
	case len(w.pending) != 0:
		at, limit := w.last.Add(w.opts.Debounce), w.first.Add(w.opts.MaxDelay)
		if limit.Before(at) {
			at = limit
		}
		return at, true
	}
	return time.Time{}, false
}

func (w *Worker) step() {
	w.mu.Lock()
	opened, reconcile := w.journal != nil, w.reconcile
	w.mu.Unlock()
	switch {
	case !opened:
		if err := w.open(); err != nil {
			w.failed("open the repository", err)
		}
	case !reconcile:
		w.record(w.ctx)
	case w.waitSynced():
		w.compare()
	}
}

// waitSynced waits until the mirror has everything for the first time in this
// run. Without a connection that is not possible, but no trouble of the journal.
func (w *Worker) waitSynced() bool {
	if w.synced {
		return true
	}
	ctx, cancel := context.WithCancel(w.ctx)
	defer cancel()
	go func() {
		select {
		case <-w.closing:
			cancel()
		case <-ctx.Done():
		}
	}()
	if err := w.source.WaitSynced(ctx); err != nil {
		w.mu.Lock()
		w.retryAt = time.Now().Add(w.opts.RetryMin)
		w.mu.Unlock()
		return false
	}
	w.synced = true
	return true
}

// compare makes the branch equal to the vault.
func (w *Worker) compare() {
	w.mu.Lock()
	// What changes from now on is pending again, even if this includes it.
	w.pending, w.reconcile, w.comparing = nil, false, true
	journal := w.journal
	w.mu.Unlock()

	var files []gitjournal.Change
	for _, entry := range w.source.Entries() {
		if !entry.Folder && w.possible(entry.Path) {
			files = append(files, w.change(entry.Path, "", entry.Size))
		}
	}
	result, err := journal.ReconcileFiles(w.ctx, files, "")
	w.finished("compare all files", result, err)
}

func (w *Worker) recordable() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.reconcile && w.journal != nil && len(w.pending) != 0
}

// record commits everything that is pending. What happened to a file is not
// important, only what it is now.
func (w *Worker) record(ctx context.Context) {
	w.mu.Lock()
	pending := w.pending
	w.pending, w.active = nil, len(pending)
	journal := w.journal
	w.mu.Unlock()

	var changes []gitjournal.Change
	for _, path := range slices.Sorted(maps.Keys(pending)) {
		if w.possible(path) {
			changes = append(changes, w.change(path, pending[path], 0))
		}
	}
	result, err := journal.Record(ctx, changes, "")
	w.finished("record changes", result, err)
}

// possible reports whether git can have a file with this path. If not, for
// instance because of a folder named .git, there is nothing to be done about it.
func (w *Worker) possible(path string) bool {
	err := gitjournal.CheckPath(path)
	if err != nil {
		w.logger.Debug("the git journal cannot have this file", "path", path, "error", err)
	}
	return err == nil
}

// change describes the current state of a file, which is read when it is needed.
func (w *Worker) change(path string, source syncengine.Source, size int64) gitjournal.Change {
	return gitjournal.Change{Path: path, Origin: string(source), Open: func() (io.ReadCloser, error) {
		if !w.opts.All && size > MaxTextSize {
			return nil, gitjournal.ErrLeaveOut
		}
		file, err := w.source.Read(path)
		switch {
		case errors.Is(err, os.ErrNotExist), err == nil && file.Path != path: // it can return another Unicode form
			return nil, gitjournal.ErrGone
		case err != nil:
			// It is still to be downloaded, or again. That is another change.
			return nil, gitjournal.ErrKeep
		case !w.opts.All && !isText(file.Body):
			return nil, gitjournal.ErrLeaveOut
		}
		return io.NopCloser(bytes.NewReader(file.Body)), nil
	}}
}

func isText(body []byte) bool {
	return len(body) <= MaxTextSize && !bytes.ContainsRune(body, 0) && utf8.Valid(body)
}

func (w *Worker) finished(what string, result gitjournal.Result, err error) {
	if err != nil {
		w.failed(what, err)
		return
	}
	w.mu.Lock()
	w.active, w.comparing = 0, false
	w.failures, w.retryAt, w.lastErr, w.stopped = 0, time.Time{}, "", ""
	w.mu.Unlock()
	w.remember(result.Commit)
	if result.Commit != "" {
		w.logger.Info("git journal commit", "commit", result.Commit, "files", result.Changed)
	}
}

// failed arranges for a comparison later, which finds everything that was not
// recorded.
func (w *Worker) failed(what string, err error) {
	stopped := ""
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		w.mu.Lock()
		w.active, w.comparing = 0, false
		w.pending, w.reconcile = nil, true
		w.mu.Unlock()
		w.logger.Info("no time to finish the git journal; the next start does that")
		return
	case errors.Is(err, gitjournal.ErrIncomplete):
		stopped = "a part of the repository is missing, such as the branch " + w.opts.Branch + ", so nothing is written to it. If it is being restored, or its disk is not mounted, ob1 goes on by itself when all of it is back. To begin a new history instead, delete " + w.seen.file + ", and what is left of the repository"
	case errors.Is(err, gitjournal.ErrBranchMoved):
		stopped = "something else moved the branch " + w.opts.Branch + ", which belongs to ob1; put it back where it was, or restart ob1 to continue from where it is now"
	case errors.Is(err, gitjournal.ErrBranchCheckedOut):
		stopped = "the branch " + w.opts.Branch + " is checked out in a worktree; check out something else there"
	}

	w.mu.Lock()
	w.active, w.comparing = 0, false
	w.pending, w.reconcile = nil, true
	delay := w.opts.RetryMin
	for i := 0; i < w.failures && delay < w.opts.RetryMax; i++ {
		delay *= 2
	}
	delay = min(delay, w.opts.RetryMax)
	w.failures++
	w.retryAt = time.Now().Add(delay)
	w.lastErr = fmt.Sprintf("%s: %v", what, err)
	w.stopped = stopped
	w.mu.Unlock()

	if stopped != "" {
		w.logger.Warn("git journal stopped", "reason", stopped, "error", err, "next_check_in", delay)
	} else {
		w.logger.Warn("git journal failed; syncing goes on", "doing", what, "error", err, "retry_in", delay)
	}
}

// Status returns a snapshot. It never waits for the repository.
func (w *Worker) Status() Status {
	w.mu.Lock()
	defer w.mu.Unlock()
	status := Status{
		Enabled:          true,
		Repo:             w.opts.Repo,
		Branch:           w.opts.Branch,
		Content:          "text",
		Pending:          len(w.pending) + w.active,
		ReconcilePending: w.reconcile || w.comparing,
		Stopped:          w.stopped,
		LastError:        w.lastErr,
	}
	if w.opts.All {
		status.Content = "all"
	}
	if w.lastErr != "" {
		status.RetryAt = w.retryAt.UTC()
	}
	if w.journal == nil {
		return status
	}
	now := w.journal.Status()
	status.Commit = now.Commit
	if now.Commit != "" {
		status.CommitTime = now.CommitTime.UTC()
	}
	if now.Push {
		push := &PushStatus{Remote: now.PushRemote, State: PushDone, LastError: now.PushError}
		if !now.PushTime.IsZero() {
			push.LastPush = now.PushTime.UTC()
		}
		switch {
		case now.PushRejected:
			push.State = PushRejected
		case now.PushError != "":
			push.State = PushFailing
		case now.PushPending:
			push.State = PushPending
		}
		status.Push = push
	}
	return status
}

// Stop records what is pending, within about FlushLimit. After it, only Observe
// uses the source.
func (w *Worker) Stop() {
	if w.done == nil || isDone(w.closing) {
		return
	}
	close(w.closing)
	limit := time.AfterFunc(w.opts.FlushLimit, w.cancel)
	defer limit.Stop()
	select {
	case <-w.done:
	case <-time.After(w.opts.FlushLimit + time.Second):
		w.logger.Warn("the git journal does not stop in time")
		return
	}
	w.mu.Lock()
	w.ended = true
	w.mu.Unlock()
	w.flush() // what came in after the loop
}

// flush records what is pending after the loop has ended.
func (w *Worker) flush() {
	if !w.recordable() {
		return
	}
	w.mu.Lock()
	left := w.flushLeft
	w.mu.Unlock()
	started := time.Now()
	ctx, cancel := context.WithTimeout(w.ctx, left)
	defer cancel()
	w.record(ctx)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.flushLeft -= time.Since(started)
}

// Close pushes what is not pushed yet, within about PushLimit.
func (w *Worker) Close() {
	w.Stop()
	w.cancel()
	w.mu.Lock()
	journal := w.journal
	w.mu.Unlock()
	if journal == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), w.opts.PushLimit)
	defer cancel()
	closed := make(chan error, 1)
	go func() { closed <- journal.Close(ctx) }()
	var err error
	select {
	case err = <-closed:
	case <-time.After(w.opts.PushLimit + 3*time.Second):
		err = errors.New("timeout")
	}
	if err != nil {
		w.logger.Warn("the git journal is not pushed completely; the next start does that", "error", err)
	}
}

func isDone(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}
