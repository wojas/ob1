package syncengine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/wojas/ob1/internal/vaultcrypto"
)

// A rename is two changes for the server: the file under its new path, with a
// reference to the old one, and the deletion of the old path. In between, both
// exist. Nothing is deleted unless the server has the same contents under the new
// path, so a rename that stops halfway loses nothing, and doing it again finishes
// it.

// RenameResult describes the file under its new path.
type RenameResult struct {
	PutResult
	From string
	// Resumed says that the target was there already with the same contents, most
	// likely because of an earlier rename that did not come to its end.
	Resumed bool
}

// Existence is what is known about a path after a failed rename.
type Existence string

const (
	Exists        Existence = "exists"
	Missing       Existence = "missing"
	ExistsUnknown Existence = "unknown"
)

// RenameError is returned by Rename if it failed after it may have changed
// something.
type RenameError struct {
	From, To             string
	FromExists, ToExists Existence
	Err                  error
}

func (e *RenameError) Error() string {
	return fmt.Sprintf("the rename is not complete (%q: %s, %q: %s): %s", e.From, e.FromExists, e.To, e.ToExists, e.Err)
}

func (e *RenameError) Unwrap() error { return e.Err }

var (
	// ErrTargetExists is returned by Rename if the target has other contents than
	// the source, or is a folder.
	ErrTargetExists = errors.New("the target exists")
	// ErrSamePath is returned by Rename if both paths are the same file. New names
	// always have composed letters.
	ErrSamePath = errors.New("source and target are the same path")
)

// Rename moves a file to a path that does not exist, and creates the parent
// folders of that. check is called for the source. A target with the same contents
// is taken for the first half of an earlier rename, and only the source is
// deleted; without a source, there is nothing left to do.
func (e *Engine) Rename(ctx context.Context, from string, to string, check Check) (RenameResult, error) {
	if err := e.beginWrite(ctx); err != nil {
		return RenameResult{}, err
	}
	defer e.endWrite()

	// The server can ask for the body again. If the source is gone, admitRename
	// finds out what that means.
	_, body, exists, err := e.currentBody(ctx, from)
	var other *OtherNameError
	if err != nil && !errors.As(err, &other) {
		return RenameResult{}, err
	}
	hash := ""
	if exists {
		hash = vaultcrypto.PlaintextHash(body)
	}

	e.mu.Lock()
	s := e.session
	e.mu.Unlock()
	if s == nil {
		return RenameResult{}, e.notReady("")
	}
	encrypted, err := s.encrypt(to, body)
	if err != nil {
		return RenameResult{}, err
	}
	if err := e.take(ctx, s); err != nil {
		return RenameResult{}, err
	}
	defer s.release()
	if err := e.barrier(ctx, s); err != nil {
		return RenameResult{}, err
	}

	result := RenameResult{From: from, PutResult: PutResult{Path: to, Hash: hash, Size: int64(len(body))}}
	copied := false // the server has the target because of this call
	fail := func(fromExists Existence, toExists Existence, err error) (RenameResult, error) {
		return RenameResult{}, &RenameError{From: from, To: result.Path, FromExists: fromExists, ToExists: toExists, Err: err}
	}
	// Each round makes one change: a missing parent folder, the target, or the
	// deletion of the source.
	for range len(parents(to)) + 4 {
		target, own, err := e.admitRename(from, to, hash, copied, check)
		if err != nil {
			if copied {
				return fail(e.existence(from), e.existence(result.Path), err)
			}
			return RenameResult{}, err
		}
		result.Path = target
		if own == nil {
			// An earlier call has deleted the source, or the server did after copied.
			if !copied {
				result.Hash, result.Size = e.sizeOf(target)
				result.Resumed = true
			}
			e.settle(from)
			e.settle(target)
			return result, nil
		}
		renamedFrom := ""
		switch {
		case own.want.deleted:
			result.Resumed = !copied
		case !own.want.folder:
			renamedFrom = from
		}

		if err := e.push(ctx, s, own, renamedFrom, encrypted); err != nil {
			var lost *lostError
			unknown := errors.As(err, &lost)
			if unknown {
				err = &UnknownOutcomeError{Err: err, Timeout: lost.timeout}
			}
			switch {
			case own.want.deleted && unknown:
				return fail(ExistsUnknown, Exists, err)
			case own.want.deleted:
				return fail(Exists, Exists, err)
			case !own.want.folder && unknown:
				return fail(Exists, ExistsUnknown, err)
			case unknown:
				return RenameResult{}, e.notReady("connection lost before the rename: " + err.Error())
			case errors.Is(err, errOvertaken):
				return RenameResult{}, &ContendedError{Path: target}
			case ctx.Err() != nil && errors.Is(err, ctx.Err()):
				return RenameResult{}, err // it was not sent
			}
			return RenameResult{}, fmt.Errorf("server refused to change %q: %w", own.path, err)
		}

		switch {
		case own.want.folder:
		case own.want.deleted:
			e.mu.Lock()
			e.finishLocked()
			e.mu.Unlock()
			// In this order, because the names can be the same on this filesystem.
			e.settle(from)
			result.MirrorPending = !e.keep(target, body)
			e.settle(target)
			return result, nil
		default:
			copied = true
			// From here on it is not given up when the client goes away.
			ctx = context.WithoutCancel(ctx)
			e.keep(target, body)
			// The other device may have changed one of the two since.
			if err := e.barrier(ctx, s); err != nil {
				return fail(Exists, Exists, err)
			}
		}
	}
	return RenameResult{}, e.notReady("the parent folders keep changing")
}

// admitRename checks a rename against the current state and registers the next
// change to send. There is none if the rename is complete already.
func (e *Engine) admitRename(from string, to string, hash string, copied bool, check Check) (target string, own *ownWrite, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.finishLocked()

	var source *Version
	known := e.state.entries[from]
	if e.state.exists(from) {
		if known.remote.folder {
			return "", nil, ErrIsFolder
		}
		source = &Version{Path: from, Hash: known.remote.hash, Mirrored: !known.outdated()}
	}
	if target, err = e.state.target(to, from); err != nil {
		return "", nil, err
	}
	if err := CheckPath(target); err != nil {
		return "", nil, err
	}
	if target == from {
		return "", nil, ErrSamePath
	}
	there := e.state.entries[target]
	exists := e.state.exists(target)

	if source == nil {
		// The end of an earlier attempt, if the target is what the caller wants to
		// have there.
		if exists && there.remote.isFile() && there.remote.hash != "" && check(&Version{Path: target, Hash: there.remote.hash, Mirrored: !there.outdated()}) == nil {
			return target, nil, nil
		}
		if other := e.state.alike(from, ""); other != "" {
			return "", nil, &OtherNameError{Path: from, Existing: other}
		}
		return "", nil, os.ErrNotExist
	}
	if err := check(source); err != nil {
		return "", nil, err
	}
	if source.Hash != hash {
		return "", nil, &ContendedError{Path: from}
	}
	if exists {
		if !there.remote.isFile() || there.remote.hash != hash {
			return "", nil, ErrTargetExists
		}
		own = &ownWrite{path: from, want: version{deleted: true, ctime: known.remote.ctime, mtime: known.remote.mtime}}
		e.own = own
		return target, own, nil
	}
	if copied {
		// Somebody deleted the target. Leave it at that.
		return "", nil, &ContendedError{Path: target}
	}

	missing, err := e.missingParentLocked(target)
	if err != nil {
		return "", nil, err
	}
	if missing != "" {
		own = &ownWrite{path: missing, want: version{folder: true}}
	} else {
		own = &ownWrite{path: target, want: version{hash: hash, size: known.remote.size, ctime: known.remote.ctime, mtime: known.remote.mtime}}
	}
	if own.want.hash != "" && own.want.mtime <= 0 {
		own.want.mtime = time.Now().UnixMilli()
	}
	e.own = own
	return target, own, nil
}

func (e *Engine) existence(path string) Existence {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.state.exists(path) {
		return Exists
	}
	return Missing
}

func (e *Engine) sizeOf(path string) (hash string, size int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	remote := e.state.entries[path].remote
	return remote.hash, remote.size
}
