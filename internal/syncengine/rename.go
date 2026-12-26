package syncengine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/wojas/ob1/internal/vaultcrypto"
)

// A rename is two changes for the server: the file under its new path, with a
// reference to the old one, and the deletion of the old path. In between, both
// exist. Nothing is deleted unless the server has the same contents under the new
// path, so a rename that stops halfway loses nothing, and doing it again finishes
// it. Two notes can have the same contents without any rename, though, so the
// source is only deleted for a target that this call or a known earlier one made,
// or if the caller says so.

// RenameResult describes the file under its new path.
type RenameResult struct {
	PutResult
	From string
	// Resumed says that the target was there already with the same contents, because
	// of an earlier rename that did not come to its end.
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
	// ErrTargetSame is returned by Rename if the target has the contents of the
	// source, and nothing says that an earlier rename made it.
	ErrTargetSame = errors.New("the target exists with the same contents")
	// ErrSamePath is returned by Rename if both paths are the same file. New names
	// always have composed letters.
	ErrSamePath = errors.New("source and target are the same path")
)

// maxInterrupted is how many interrupted renames are remembered.
const maxInterrupted = 256

// interruptedRename is a rename that failed after the server may have stored the
// target.
type interruptedRename struct {
	from, to, hash string
}

// interruptedRenames has the last ones, oldest first.
type interruptedRenames []interruptedRename

func (r *interruptedRenames) add(rename interruptedRename) {
	r.remove(rename.from, rename.to)
	*r = append(*r, rename)
	if len(*r) > maxInterrupted {
		*r = slices.Delete(*r, 0, 1)
	}
}

func (r *interruptedRenames) remove(from string, to string) {
	*r = slices.DeleteFunc(*r, func(known interruptedRename) bool { return known.from == from && known.to == to })
}

// Rename moves a file to a path that does not exist, and creates the parent
// folders of that. check is called for the source. If an earlier call was
// interrupted after it may have stored the target, the same call completes it: only
// the source is deleted. The engine remembers that until it is closed; resume says
// that the caller knows it. Without a source, there is nothing left to do.
func (e *Engine) Rename(ctx context.Context, from string, to string, resume bool, check Check) (RenameResult, error) {
	if err := e.beginWrite(ctx, from, to); err != nil {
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
	interrupted := func(fromExists Existence, toExists Existence, err error) (RenameResult, error) {
		e.renames.add(interruptedRename{from, result.Path, hash})
		return RenameResult{}, &RenameError{From: from, To: result.Path, FromExists: fromExists, ToExists: toExists, Err: err}
	}
	// Each round makes one change: a missing parent folder, the target, or the
	// deletion of the source.
	for range len(parents(to)) + 4 {
		target, own, err := e.admitRename(from, to, hash, copied, resume, check)
		if err != nil {
			if copied {
				// Another device changed one of them, so this is not to be resumed.
				return RenameResult{}, &RenameError{From: from, To: result.Path, FromExists: e.existence(from), ToExists: e.existence(result.Path), Err: err}
			}
			return RenameResult{}, err
		}
		result.Path = target
		if own == nil {
			// An earlier call has deleted the source, or the server did after copied.
			e.renames.remove(from, target)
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

		over, err := e.push(ctx, s, own, renamedFrom, encrypted)
		if over != nil {
			result.Overwrote = over // of the source, if there is one for both
		}
		if err != nil {
			var lost *lostError
			unknown := errors.As(err, &lost)
			if unknown {
				err = &UnknownOutcomeError{Err: err, Timeout: lost.timeout}
			}
			switch {
			case own.want.deleted && unknown:
				return interrupted(ExistsUnknown, Exists, err)
			case own.want.deleted:
				return interrupted(Exists, Exists, err)
			case !own.want.folder && unknown:
				return interrupted(Exists, ExistsUnknown, err)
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
			e.renames.remove(from, target)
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
				return interrupted(Exists, Exists, err)
			}
		}
	}
	return RenameResult{}, e.notReady("the parent folders keep changing")
}

// admitRename checks a rename against the current state and registers the next
// change to send. There is none if the rename is complete already.
func (e *Engine) admitRename(from string, to string, hash string, copied bool, resume bool, check Check) (target string, own *ownWrite, err error) {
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
		if !copied && !resume && !slices.Contains(e.renames, interruptedRename{from, target, hash}) {
			return "", nil, ErrTargetSame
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
