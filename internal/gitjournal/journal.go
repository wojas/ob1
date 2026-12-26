package gitjournal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"golang.org/x/crypto/ssh"
)

var (
	// ErrBranchMoved means that something other than this Journal moved,
	// created or deleted the branch. Nothing is overwritten.
	ErrBranchMoved = errors.New("journal branch was moved by someone else")
	// ErrBranchCheckedOut means that the branch is checked out in a worktree,
	// which would look modified after every commit.
	ErrBranchCheckedOut = errors.New("journal branch is checked out in a worktree")
	// ErrInvalidOptions means that Open can never work with these Options.
	ErrInvalidOptions = errors.New("invalid journal settings")
	// ErrRemoteConfig comes with ErrInvalidOptions if the reason is what the config of the
	// repository says, or does not say, about the push remote.
	ErrRemoteConfig = errors.New("push remote in the repository config")
	// ErrIncomplete means that a part of the repository is missing, such as the branch at
	// Options.Last. It can be about to be restored, so nothing is written.
	ErrIncomplete = errors.New("the repository is not complete")
	// ErrInvalidPath means that a Change has a path that cannot be recorded.
	ErrInvalidPath = errors.New("invalid path")
	// ErrPushRejected means that the branch on the remote has commits that are
	// not in the local branch.
	ErrPushRejected = errors.New("push rejected: not a fast-forward, the remote branch has other commits")
	// ErrClosed is returned after Close.
	ErrClosed = errors.New("journal is closed")
)

// Change.Open can return these instead of contents.
var (
	// ErrGone means that the file does not exist any more. It is deleted.
	ErrGone = errors.New("file is gone")
	// ErrLeaveOut means that the file exists but is not to be recorded. It is
	// deleted from the branch, and the commit message says why.
	ErrLeaveOut = errors.New("file is left out")
	// ErrKeep means that the contents are not known now. The branch keeps what it
	// has.
	ErrKeep = errors.New("contents are not known")
)

// Options configures a Journal. Path and Branch are required.
type Options struct {
	// Path is a bare repository, a git directory or the top folder of a
	// worktree. If it does not exist or is an empty directory, a bare
	// repository is created there, with HEAD at the journal branch.
	Path string
	// Branch is the short branch name, such as "ob1/myhost".
	Branch string
	// Last is the commit at which the caller last saw the branch, or empty if it never
	// had one. With it, Open neither creates the repository nor begins the branch again.
	Last string

	// AuthorName and AuthorEmail are used for the author and the committer.
	// They default to "ob1" and "ob1@localhost".
	AuthorName  string
	AuthorEmail string

	// PushRemote is the name of a remote in the repository config, a URL or a
	// path. If empty, nothing is pushed. See the package documentation for the
	// authentication that works.
	PushRemote string
	// PushKey is used for ssh instead of an ssh-agent, see LoadSSHKey. PushRemote must
	// be an ssh URL then. The host key still has to be in known_hosts.
	PushKey ssh.Signer
	// PushInterval is the delay between a commit and its push, during which
	// later commits join the same push. It defaults to one minute.
	PushInterval time.Duration
	// PushMaxBackoff limits the delay after failed pushes, which starts at
	// PushInterval and doubles every time. It defaults to one hour.
	PushMaxBackoff time.Duration
	// PushTimeout limits one push. It defaults to 30 minutes, because the
	// first push sends everything.
	PushTimeout time.Duration

	// Logger is told about every push. It defaults to nothing.
	Logger *slog.Logger
}

// Change is the new state of one file. Either Delete is set, or the content is
// in Body, or it is read from Open if that is not nil. Open is called while
// recording, so only one body at a time is in memory.
type Change struct {
	Path   string // slash-separated, relative to the top of the vault
	Body   []byte
	Open   func() (io.ReadCloser, error)
	Delete bool
	// LeftOut says of a Delete that the file still exists, see ErrLeaveOut.
	LeftOut bool
	// Origin says in the commit message where the change comes from. It defaults
	// to "sync".
	Origin string
}

// Result describes what Record or Reconcile did.
type Result struct {
	Commit  string // hash of the new commit, empty if nothing changed
	Changed int    // number of files updated or deleted
	// Skipped lists the paths that Reconcile found but cannot record: symbolic
	// links, special files, and names that Record would reject.
	Skipped []string
}

// Status is a snapshot for a status endpoint.
type Status struct {
	Branch     string    `json:"branch"`
	Commit     string    `json:"commit,omitempty"` // tip of the branch
	CommitTime time.Time `json:"commit_time,omitzero"`
	Error      string    `json:"error,omitempty"` // of the last Record or Reconcile, cleared by a success

	Push         bool      `json:"push"`                  // a remote is configured
	PushRemote   string    `json:"push_remote,omitempty"` // as in Options, without credentials
	PushPending  bool      `json:"push_pending"`          // the tip is not known to be on the remote
	PushRejected bool      `json:"push_rejected"`         // see ErrPushRejected; no more pushes until the next Open
	PushTime     time.Time `json:"push_time,omitzero"`
	PushError    string    `json:"push_error,omitempty"` // of the last push, cleared by a success
}

// Journal records changes on one branch. It is safe for concurrent use.
type Journal struct {
	store  *store
	name   string
	email  string
	pusher *pusher // nil without a remote

	// lock is held while committing. It is a channel, so that waiting for it
	// can be cancelled. It guards the fields below and store.objects.
	lock   chan struct{}
	closed bool
	tip    plumbing.Hash // zero if the branch does not exist
	tree   plumbing.Hash // tree of tip

	mu     sync.Mutex // guards status, never held during I/O
	status Status
}

// Open opens or creates the repository. It fails with ErrBranchCheckedOut if
// the branch is checked out, and with ErrIncomplete if a part is missing. A branch that is not on the remote yet is pushed
// even if nothing is recorded.
func Open(opts Options) (*Journal, error) {
	if opts.Path == "" {
		return nil, fmt.Errorf("%w: no repository path", ErrInvalidOptions)
	}
	ref := plumbing.NewBranchReferenceName(opts.Branch)
	if err := ref.Validate(); err != nil || strings.HasPrefix(opts.Branch, "refs/") {
		return nil, fmt.Errorf("%w: branch name %q", ErrInvalidOptions, opts.Branch)
	}
	j := &Journal{
		name:   orDefault(opts.AuthorName, "ob1"),
		email:  orDefault(opts.AuthorEmail, "ob1@localhost"),
		lock:   make(chan struct{}, 1),
		tree:   emptyTree,
		status: Status{Branch: opts.Branch},
	}
	if strings.ContainsAny(j.name+j.email, "<>\n\x00") {
		return nil, fmt.Errorf("%w: author %q <%s>", ErrInvalidOptions, j.name, j.email)
	}

	if strings.Contains(opts.PushRemote, ":") { // not the name of a remote
		if _, _, err := parseRemote(opts.PushRemote, opts.PushKey); err != nil {
			return nil, err
		}
	}

	st, cfg, err := openStore(opts.Path, ref, opts.Last != "")
	if err != nil {
		return nil, err
	}
	j.store = st
	if err := st.checkNotCheckedOut(); err != nil {
		return nil, err
	}
	if j.tip, err = st.tip(); err != nil {
		return nil, err
	}
	if err := st.checkComplete(j.tip, opts.Last); err != nil {
		return nil, err
	}
	if j.tip.IsZero() {
		if err := st.checkNamespace(); err != nil {
			return nil, err
		}
	} else {
		c, err := st.readCommit(j.tip)
		if err != nil {
			return nil, err
		}
		j.tree = c.TreeHash
		j.status.Commit = j.tip.String()
		j.status.CommitTime = c.Committer.When
	}
	if opts.PushRemote != "" {
		if j.pusher, err = newPusher(j, cfg, opts); err != nil {
			return nil, err
		}
		j.status.Push = true
		j.status.PushRemote = redactURL(opts.PushRemote)
		j.status.PushPending = !j.tip.IsZero()
		go j.pusher.run(j.tip)
	}
	return j, nil
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// Record applies the changes in order on top of the branch and creates one
// commit, or none if the files are already in that state. An empty message
// means Message(changes), with only the changes that had an effect.
//
// Writing a file replaces a file in the place of one of its parent folders, and
// a folder in its own place with everything in it. Deleting a missing file, or
// a path that is a folder, does nothing. So the order of a delete and a write
// does not matter when a file and a folder trade places. If any path is invalid,
// nothing is recorded and the error is ErrInvalidPath.
func (j *Journal) Record(ctx context.Context, changes []Change, message string) (Result, error) {
	if err := checkPaths(changes); err != nil {
		return Result{}, j.done(err)
	}
	return j.update(ctx, message, func(root *node) (Result, []Change, error) {
		applied, err := j.applyAll(ctx, root, changes)
		return Result{}, applied, err
	})
}

// ReconcileFiles is like Record, but files names everything that exists: all
// other files are deleted from the branch. The commit message calls every change
// a "reconcile". A file whose Open returns ErrKeep stays as it is in the branch.
//
// Unlike Reconcile, it depends neither on how a filesystem spells the names of
// the files, nor on all of them being there.
func (j *Journal) ReconcileFiles(ctx context.Context, files []Change, message string) (Result, error) {
	if err := checkPaths(files); err != nil {
		return Result{}, j.done(err)
	}
	files = slices.Clone(files)
	named := make(map[string]bool, len(files))
	for i := range files {
		files[i].Origin = originReconcile
		named[files[i].Path] = true
	}
	return j.update(ctx, message, func(root *node) (Result, []Change, error) {
		var before []string
		top := &entry{dir: root}
		if err := top.files(j.store, "", func(p string) { before = append(before, strings.TrimPrefix(p, "/")) }); err != nil {
			return Result{}, nil, err
		}
		slices.Sort(before)
		applied, err := j.applyAll(ctx, root, files)
		if err != nil {
			return Result{}, nil, err
		}
		for _, p := range before {
			if named[p] {
				continue
			}
			// It does nothing if another file has taken the place already.
			if _, err := root.remove(j.store, p); err != nil {
				return Result{}, nil, err
			}
			applied = append(applied, Change{Path: p, Delete: true, Origin: originReconcile})
		}
		return Result{}, applied, nil
	})
}

func checkPaths(changes []Change) error {
	for _, c := range changes {
		if err := CheckPath(c.Path); err != nil {
			return err
		}
	}
	return nil
}

// applyAll returns the changes that had an effect, without their contents.
func (j *Journal) applyAll(ctx context.Context, root *node, changes []Change) ([]Change, error) {
	var applied []Change
	for _, c := range changes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		changed, err := j.apply(root, &c)
		if err != nil {
			return nil, fmt.Errorf("record %q: %w", c.Path, err)
		}
		if changed {
			applied = append(applied, Change{Path: c.Path, Delete: c.Delete, LeftOut: c.LeftOut, Origin: c.Origin})
		}
	}
	return applied, nil
}

// apply updates c if its Open turns it into a Delete.
func (j *Journal) apply(root *node, c *Change) (bool, error) {
	data := c.Body
	if c.Open != nil && !c.Delete {
		r, err := c.Open()
		switch {
		case errors.Is(err, ErrKeep):
			return false, nil
		case errors.Is(err, ErrGone):
			c.Delete = true
		case errors.Is(err, ErrLeaveOut):
			c.Delete, c.LeftOut = true, true
		case err != nil:
			return false, err
		default:
			data, err = io.ReadAll(r)
			if err := errors.Join(err, r.Close()); err != nil {
				return false, err
			}
		}
	}
	if c.Delete {
		return root.remove(j.store, c.Path)
	}
	h := plumbing.ComputeHash(plumbing.BlobObject, data)
	changed, err := root.set(j.store, c.Path, h)
	if err != nil || !changed {
		return false, err
	}
	return true, j.store.writeObject(plumbing.BlobObject, h, data)
}

// Reconcile makes the branch equal to the content of dir in one commit, or none
// if it already is. Every file is read, but only changed ones are written. An
// empty message means Message with the changes that were found.
//
// Paths for which skip returns true are treated as if they did not exist, and
// skipped folders are not read; skip may be nil. Symbolic links are never
// followed. They, special files, names that Record would reject (so also .git
// and .ob1) and the journal repository itself are left out and listed in
// Result.Skipped. A missing dir is an error, but an empty one is recorded as
// the deletion of all files.
func (j *Journal) Reconcile(ctx context.Context, dir string, skip func(path string, d fs.DirEntry) bool, message string) (Result, error) {
	return j.update(ctx, message, func(top *node) (Result, []Change, error) {
		root, err := os.OpenRoot(dir)
		if err != nil {
			return Result{}, nil, err
		}
		defer root.Close()
		repo, err := os.Stat(j.store.dir)
		if err != nil {
			return Result{}, nil, err
		}
		r := &reconciler{store: j.store, root: root, repo: repo, skip: skip}
		if err := r.folder(ctx, top, ""); err != nil {
			return Result{}, nil, fmt.Errorf("reconcile: %w", err)
		}
		return Result{Skipped: r.skipped}, r.changes, nil
	})
}

// update runs edit on the current tree and commits the outcome.
func (j *Journal) update(ctx context.Context, message string, edit func(*node) (Result, []Change, error)) (Result, error) {
	select {
	case j.lock <- struct{}{}:
	case <-ctx.Done():
		return Result{}, j.done(ctx.Err())
	}
	defer func() { <-j.lock }()
	if j.closed {
		return Result{}, ErrClosed
	}

	res, err := func() (Result, error) {
		// moveTip checks this again. Checking first avoids useless work, and
		// reports a moved branch even if nothing changed.
		cur, err := j.store.tip()
		if err != nil {
			return Result{}, err
		}
		if cur != j.tip {
			return Result{}, movedError(j.store.ref, j.tip, cur)
		}
		if err := j.store.checkNotCheckedOut(); err != nil {
			return Result{}, err
		}
		root := &node{hash: j.tree}
		if j.tree == emptyTree {
			root = newNode() // the object itself may not exist
		}
		res, changes, err := edit(root)
		if err != nil {
			return Result{}, err
		}
		return j.commit(ctx, root, res, changes, message)
	}()
	return res, j.done(err)
}

func (j *Journal) commit(ctx context.Context, root *node, res Result, changes []Change, message string) (Result, error) {
	var objs []rawObject
	if err := root.build(&objs); err != nil {
		return Result{}, err
	}
	if root.hash == j.tree {
		return res, nil
	}
	if message == "" {
		message = Message(changes)
	}
	// NUL is the only byte that git does not allow here.
	message = strings.TrimRight(strings.ReplaceAll(message, "\x00", ""), "\n") + "\n"
	now := time.Now().Truncate(time.Second)
	sig := object.Signature{Name: j.name, Email: j.email, When: now}
	c := &object.Commit{Author: sig, Committer: sig, Message: message, TreeHash: root.hash}
	if !j.tip.IsZero() {
		c.ParentHashes = []plumbing.Hash{j.tip}
	}
	obj, err := encode(plumbing.CommitObject, c)
	if err != nil {
		return Result{}, err
	}
	for _, o := range append(objs, obj) {
		if err := j.store.writeObject(o.typ, o.hash, o.data); err != nil {
			return Result{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if err := j.store.moveTip(j.tip, obj.hash); err != nil {
		return Result{}, err
	}

	j.tip, j.tree = obj.hash, root.hash
	j.mu.Lock()
	j.status.Commit = obj.hash.String()
	j.status.CommitTime = now
	j.status.PushPending = j.status.Push
	j.mu.Unlock()
	if j.pusher != nil {
		j.pusher.notify(obj.hash)
	}
	res.Commit = obj.hash.String()
	res.Changed = len(changes)
	return res, nil
}

// done notes the outcome of Record or Reconcile in the status.
func (j *Journal) done(err error) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.status.Error = ""
	if err != nil {
		j.status.Error = err.Error()
	}
	return err
}

// Status returns the current state. It never waits for a commit or a push.
func (j *Journal) Status() Status {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.status
}

// Close waits for a running Record or Reconcile and stops the Journal. If
// commits have not been pushed, it pushes them right away and waits for that
// until ctx is done; pass a cancelled context to skip this. It returns an error
// if commits remain unpushed; the next Open pushes them. A second Close does
// nothing.
func (j *Journal) Close(ctx context.Context) error {
	j.lock <- struct{}{}
	closed := j.closed
	j.closed = true
	<-j.lock
	if closed || j.pusher == nil {
		return nil
	}
	j.pusher.stop(ctx)
	if st := j.Status(); st.PushPending {
		return fmt.Errorf("commits remain unpushed: %s", orDefault(st.PushError, "push not finished"))
	}
	return nil
}
