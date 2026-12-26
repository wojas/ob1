package syncengine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/wojas/ob1/internal/remotelist"
	"github.com/wojas/ob1/internal/vaultcrypto"
)

// A write is checked and sent on the connection that delivers the changes of
// other devices. The protocol cannot make an upload conditional, so this order
// is what protects those changes:
//
//  1. A ping. When the pong is in, everything the server sent before is known.
//  2. The caller's check against the remote version, and the registration of the
//     write, in one step.
//  3. The upload. It is given up if a change of the same file comes in before
//     the last piece is sent.
//
// A change that the server accepts from another device after that, and before it
// has our last piece, is still overwritten. That takes about one round trip. It is
// noticed and reported, see Overwritten.

// ownWrite is a change that is being sent. The worker does not download its path.
type ownWrite struct {
	path string
	want version

	echoed    bool // the server sent it back as an event
	overtaken bool // the server sent another change of the same path
	// other is the last such change, and replaced the last one before the echo.
	other, replaced *Overwritten
}

func (own *ownWrite) matches(v version) bool {
	return own.want.sameContent(v)
}

// Put creates or replaces a file, and creates its parent folders. Without an
// error, the server has confirmed that it stored the file. An existing file is
// only replaced under its exact path, see OtherNameError. If ctx ends before the
// upload starts, Put returns its error and has written nothing.
// If it fails after it has created parent folders, the error is a CreatedFoldersError.
func (e *Engine) Put(ctx context.Context, path string, body []byte, check Check) (_ PutResult, err error) {
	if err := e.beginWrite(ctx, path); err != nil {
		return PutResult{}, err
	}
	defer e.endWrite()
	defer func() { err = e.withCreated(err) }()

	hash := vaultcrypto.PlaintextHash(body)
	target, over, err := e.send(ctx, path, version{hash: hash, size: int64(len(body))}, body, check)
	if err != nil {
		return PutResult{}, err
	}
	return PutResult{Path: target, Hash: hash, Size: int64(len(body)), MirrorPending: !e.keep(target, body), Overwrote: over}, nil
}

// keep puts a body that the server has stored in the mirror. If it reports false,
// the worker does that later.
func (e *Engine) keep(path string, body []byte) bool {
	err := e.install(path, 0, body)
	if err != nil {
		e.logger.Warn("stored a file on the server, but not in the mirror", "path", path, "error", err)
		e.action("put_mirror_error", "path", path, "error", err.Error())
	}
	return err == nil
}

// Delete deletes a file. It fails with os.ErrNotExist if there is none. The result is
// nil, unless a version was deleted that check has not seen.
func (e *Engine) Delete(ctx context.Context, path string, check Check) (*Overwritten, error) {
	if err := e.beginWrite(ctx, path); err != nil {
		return nil, err
	}
	defer e.endWrite()

	target, over, err := e.send(ctx, path, version{deleted: true}, nil, check)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	e.finishLocked()
	e.mu.Unlock()
	e.settle(target) // if this fails, the worker tries again
	return over, nil
}

// beginWrite checks that the paths may be changed, and waits for the write before this
// one. Every write starts here.
func (e *Engine) beginWrite(ctx context.Context, path string, more ...string) error {
	if e.cfg.AllowWrite != nil {
		if err := e.cfg.AllowWrite(append([]string{path}, more...)...); err != nil {
			return err
		}
	}
	timer := time.NewTimer(e.cfg.WriteWait)
	defer timer.Stop()
	select {
	case <-e.stopping: // Close does not give the token back
		return e.notReady("")
	case e.writing <- struct{}{}:
	case <-timer.C:
		return e.notReady("another write is still in progress")
	case <-ctx.Done():
		return ctx.Err()
	}
	e.mu.Lock()
	closing := e.closing
	e.mu.Unlock()
	if closing {
		<-e.writing
		return e.notReady("")
	}
	e.created = nil
	return nil
}

func (e *Engine) endWrite() {
	e.mu.Lock()
	e.finishLocked()
	e.broadcastLocked()
	e.mu.Unlock()
	<-e.writing
}

// withCreated adds the folders that this write has created to its error.
func (e *Engine) withCreated(err error) error {
	if err == nil || len(e.created) == 0 {
		return err
	}
	return &CreatedFoldersError{Folders: e.created, Err: err}
}

// finishLocked hands the path of a write back to the worker.
func (e *Engine) finishLocked() {
	if own := e.own; own != nil {
		e.own = nil
		e.settleLocked(own.path)
	}
}

// send makes a change on the server and in the state, and returns the path that
// it applies to, and what it replaced unseen. The caller finishes the write after updating
// the mirror.
func (e *Engine) send(ctx context.Context, path string, want version, body []byte, check Check) (string, *Overwritten, error) {
	e.mu.Lock()
	s := e.session
	e.mu.Unlock()
	if s == nil {
		return "", nil, e.notReady("")
	}

	// Encrypt first, to have nothing slow between the check and the upload.
	encrypted, err := s.encrypt(path, body)
	if err != nil {
		return "", nil, err
	}
	if err := e.take(ctx, s); err != nil {
		return "", nil, err
	}
	defer s.release()
	if err := e.barrier(ctx, s); err != nil {
		return "", nil, err
	}

	// Each round creates one missing parent folder; the last one does the write.
	for range len(parents(path)) + 3 {
		target, own, err := e.admit(path, want, check)
		if err != nil {
			return "", nil, err
		}
		if own == nil {
			return target, nil, nil // the server has this version already
		}
		over, err := e.push(ctx, s, own, "", encrypted)
		if err == nil {
			if own.path == target {
				return target, over, nil
			}
			continue
		}
		var lost *lostError
		switch {
		case errors.Is(err, errOvertaken):
			if _, _, err := e.admit(path, want, check); err != nil {
				return "", nil, err
			}
			return "", nil, e.notReady("another device changed the file at the same time")
		case errors.As(err, &lost) && own.path != target:
			return "", nil, e.notReady("connection lost before the upload: " + err.Error())
		case errors.As(err, &lost):
			return "", nil, &UnknownOutcomeError{Err: err, Timeout: lost.timeout}
		case ctx.Err() != nil && errors.Is(err, ctx.Err()):
			return "", nil, err // it was not sent
		default:
			return "", nil, fmt.Errorf("server refused to change %q: %w", own.path, err)
		}
	}
	return "", nil, e.notReady("the parent folders keep changing")
}

// push sends the registered change, and makes it part of the state when the
// server has acknowledged it. The server links the history of a file with a
// renamedFrom to that path. encrypted is the body of a file.
//
// The error of ctx means that nothing was sent, because nobody waits for the
// result any more. A push that was sent is not given up, because its outcome would
// be unknown. See session.push for the other errors.
func (e *Engine) push(ctx context.Context, s *session, own *ownWrite, renamedFrom string, encrypted []byte) (*Overwritten, error) {
	var req remotelist.PushRequest
	var payload []byte
	var err error
	switch {
	case own.want.folder:
		req, err = s.codec.FolderPush(own.path)
	case own.want.deleted:
		req, err = s.codec.DeletePush(own.path, own.want.ctime, own.want.mtime)
	case renamedFrom != "":
		payload = encrypted
		req, err = s.codec.RenamePush(renamedFrom, own.path, own.want.hash, len(encrypted), own.want.ctime, own.want.mtime)
	default:
		payload = encrypted
		req, err = s.codec.FilePush(own.path, own.want.hash, len(encrypted), own.want.ctime, own.want.mtime)
	}
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.action("push", "path", own.path, "folder", own.want.folder, "deleted", own.want.deleted, "renamed_from", renamedFrom, "bytes", len(payload))
	err = s.push(req, payload, func() bool { return e.isOvertaken(own) })
	over := e.noteOverwrite(own)
	if err != nil {
		e.action("push_error", "path", own.path, "error", err.Error())
		return nil, err
	}
	e.confirm(own)
	if own.want.folder {
		e.created = append(e.created, own.path)
	}
	return over, nil
}

func (s *session) encrypt(path string, body []byte) ([]byte, error) {
	encrypted, err := s.codec.EncryptBody(body)
	if err != nil {
		return nil, fmt.Errorf("encrypt %q: %w", path, err)
	}
	if int64(len(encrypted)) > s.fileMax {
		return nil, &TooLargeError{Size: int64(len(encrypted)), Limit: s.fileMax}
	}
	return encrypted, nil
}

// take waits for the connection. The caller releases it.
func (e *Engine) take(ctx context.Context, s *session) error {
	waitCtx, cancel := context.WithTimeout(ctx, e.cfg.WriteWait)
	defer cancel()
	if err := s.acquire(waitCtx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return e.notReady("the connection is busy or was lost: " + err.Error())
	}
	return nil
}

// barrier returns when everything that the server sent before is known.
func (e *Engine) barrier(ctx context.Context, s *session) error {
	if err := s.ping(ctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return e.notReady(err.Error())
	}
	return nil
}

// admit checks a write against the current state and registers the next change
// to send: a missing parent folder, or the write itself. There is none if the
// file has the wanted contents already.
func (e *Engine) admit(path string, want version, check Check) (target string, own *ownWrite, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.finishLocked()

	if target, err = e.state.target(path, ""); err != nil {
		return "", nil, err
	}
	if err := CheckPath(target); err != nil {
		return "", nil, err
	}
	var current *Version
	if known := e.state.entries[target]; known != nil && !known.remote.deleted {
		if known.remote.folder {
			return "", nil, ErrIsFolder
		}
		current = &Version{Path: target, Hash: known.remote.hash, Mirrored: !known.outdated(), Snapshot: e.snapshotLocked(target)}
		want.ctime = known.remote.ctime
		if want.deleted {
			want.mtime = known.remote.mtime
		}
	}
	missing := ""
	if want.deleted {
		if current == nil {
			return "", nil, os.ErrNotExist
		}
	} else {
		if missing, err = e.missingParentLocked(target); err != nil {
			return "", nil, err
		}
		want.mtime = time.Now().UnixMilli()
		if want.ctime <= 0 {
			want.ctime = want.mtime
		}
	}
	if err := check(current); err != nil {
		return "", nil, err
	}

	switch {
	case current != nil && !want.deleted && current.Hash == want.hash:
		return target, nil, nil
	case missing != "":
		own = &ownWrite{path: missing, want: version{folder: true}}
	default:
		own = &ownWrite{path: target, want: want}
	}
	e.own = own
	return target, own, nil
}

// missingParentLocked returns the first parent folder of a path that has to be
// created.
func (e *Engine) missingParentLocked(path string) (missing string, err error) {
	for _, parent := range parents(path) {
		known := e.state.entries[parent]
		switch {
		case known != nil && known.remote.isFile():
			return "", &ParentIsFileError{Parent: parent}
		case missing == "" && (known == nil || known.remote.deleted):
			missing = parent
		}
	}
	return missing, nil
}

func (e *Engine) isOvertaken(own *ownWrite) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return own.overtaken
}

// confirm makes a change that the server has acknowledged part of the state. An
// echo did that already, with its uid.
func (e *Engine) confirm(own *ownWrite) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if own.echoed {
		return
	}

	// Without the uid there is no telling whether a change that came in during
	// the upload is older or newer. The same goes for a folder that disappeared:
	// the server may have created it again.
	doubt := own.overtaken
	if !own.want.deleted {
		for _, parent := range parents(own.path) {
			known := e.state.entries[parent]
			doubt = doubt || known == nil || known.remote.deleted
		}
	}
	v := own.want
	v.unconfirmed = true
	if known := e.state.entries[own.path]; known != nil {
		v.uid = known.remote.uid
	}
	e.setLocked(own.path, v, SourceAPI)
	if doubt {
		e.resyncLocked("order of changes around " + own.path + " is unknown")
	}
}

// notReady describes why no write is possible. An empty reason means that there
// is no connection.
func (e *Engine) notReady(reason string) *NotReadyError {
	e.mu.Lock()
	defer e.mu.Unlock()
	retry := 5 * time.Second
	if wait := time.Until(e.nextAttempt); wait > 0 {
		retry = wait + 2*time.Second
	}
	if reason == "" {
		switch {
		case e.closing:
			reason = "shutting down"
		case e.connected:
			reason = "catching up with changes"
		case e.waiting != "":
			reason = "waiting before connecting again, because " + e.waiting
			if e.lastErr != "" {
				reason += "; the last error was: " + e.lastErr
			}
		case e.lastErr != "":
			reason = "reconnecting after: " + e.lastErr
		default:
			reason = "connecting"
		}
	}
	return &NotReadyError{Reason: reason, RetryAfter: retry, AuthRejected: e.refused}
}
