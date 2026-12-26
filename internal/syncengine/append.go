package syncengine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/wojas/ob1/internal/remotelist"
	"github.com/wojas/ob1/internal/vaultcrypto"
)

const (
	// appendAttempts limits how often an append starts again because another device
	// changed the file.
	appendAttempts = 5
	// maxAppendRecords is how many keys are remembered.
	maxAppendRecords = 256
)

// AppendOptions says how Append works.
type AppendOptions struct {
	// NoNewline appends right after the existing text. Otherwise a newline comes in
	// between, unless the file is empty or ends with one.
	NoNewline bool
	MustExist bool // do not create the file
	// Key makes a repeated call with the same key and arguments safe: the text is
	// not appended twice, also if the outcome of the first call was unknown. The
	// last maxAppendRecords keys are remembered, until the engine is closed.
	Key string
}

// AppendResult describes a version that the server has stored.
type AppendResult struct {
	PutResult
	Created bool
	// Repeated says that an earlier call with the same key has appended the text.
	Repeated bool
}

var (
	// ErrKeyReused is returned by Append for a key that was used for other text or
	// another path.
	ErrKeyReused = errors.New("the key was used for another append")
	// ErrUnresolved is returned by Append if an earlier call with the key had an
	// unknown outcome, and the file has changed too much since then to find out.
	ErrUnresolved = errors.New("it cannot be determined whether the earlier append was stored, because the file was changed since")
	// ErrUnresolvedMissing is an ErrUnresolved for a file that does not exist now, but
	// did at some time since the earlier call began, or could have.
	ErrUnresolvedMissing = fmt.Errorf("%w: it was deleted or renamed", ErrUnresolved)
)

// errChanged says that the file is not what the new text was made from.
var errChanged = errors.New("the file was changed")

// appendRecord is what an append with a key has done, or may have done.
type appendRecord struct {
	request string // hash of the arguments
	target  string
	done    bool
	result  AppendResult // what it is, or would be
	base    string       // hash of the file before; empty if there was none
	before  snapshot
	// had says that the file contained the text before.
	had bool
}

// snapshot identifies what the server had for a path. As long as it is the same,
// nobody has changed the file, or created and deleted one.
type snapshot struct {
	known       bool // the path is in the state, maybe as a deleted one
	exists      bool
	uid         int64
	unconfirmed bool // the uid is not known, see version
	// listed is when the state was last compared with the full listing, which has no
	// deleted files. Only used for a file that does not exist.
	listed time.Time
}

func (e *Engine) snapshotLocked(path string) snapshot {
	ent := e.state.entries[path]
	if ent == nil {
		return snapshot{listed: e.lastFull}
	}
	if ent.remote.deleted {
		return snapshot{known: true, uid: ent.remote.uid, listed: e.lastFull}
	}
	return snapshot{known: true, exists: true, uid: ent.remote.uid, unconfirmed: ent.remote.unconfirmed}
}

func (s snapshot) same(now snapshot) bool {
	if s.exists && now.exists && s.unconfirmed {
		return true // the uid can only have become known; the caller compares the contents
	}
	return s == now
}

type appendRecords struct {
	byKey map[string]*appendRecord
	order []string // oldest first
}

func (r *appendRecords) add(key string, record *appendRecord) {
	if r.byKey[key] == nil {
		r.order = append(r.order, key)
	}
	r.byKey[key] = record
	if len(r.order) > maxAppendRecords {
		delete(r.byKey, r.order[0])
		r.order = r.order[1:]
	}
}

// Append adds text at the end of a file as the server has it now, or creates the
// file. If other devices change the file at the same time, it starts again from
// their version, at most appendAttempts times. The errors are those of Put, and
// ErrNotText, NotMirroredError, ContendedError and those above.
func (e *Engine) Append(ctx context.Context, path string, text []byte, opts AppendOptions, check Check) (AppendResult, error) {
	if err := e.beginWrite(ctx); err != nil {
		return AppendResult{}, err
	}
	defer e.endWrite()

	request := vaultcrypto.PlaintextHash([]byte(strconv.Quote(path) + fmt.Sprint(opts.NoNewline, opts.MustExist) + string(text)))
	var earlier *appendRecord
	if opts.Key != "" {
		if earlier = e.appends.byKey[opts.Key]; earlier != nil {
			if earlier.request != request {
				return AppendResult{}, ErrKeyReused
			}
			if earlier.done {
				return earlier.repeat(), nil
			}
			path = earlier.target
		}
	}

	for attempt := range appendAttempts {
		if attempt != 0 {
			// To stop an upload that another device has overtaken, the connection was
			// closed.
			if err := e.waitConnected(ctx); err != nil {
				return AppendResult{}, err
			}
		}
		target, old, exists, err := e.currentBody(ctx, path)
		if err != nil {
			return AppendResult{}, err
		}
		if !utf8.Valid(old) {
			return AppendResult{}, ErrNotText
		}
		base := ""
		if exists {
			base = vaultcrypto.PlaintextHash(old)
		}
		// This is done for each attempt, because the state can be from before a
		// reconnect. Only the check in send makes sure that it is current.
		if earlier != nil {
			e.mu.Lock()
			untouched := earlier.before.same(e.snapshotLocked(target))
			e.mu.Unlock()
			switch {
			case base == earlier.base && untouched:
				// It was not stored, as far as known here.
			case !exists:
				// Either it was stored before the file went away, or not. Creating the file
				// would bring back a deleted note, or add the text to a second one.
				return AppendResult{}, ErrUnresolvedMissing
			case base == earlier.result.Hash || !earlier.had && bytes.Contains(old, text):
				earlier.done = true
				earlier.result.Hash, earlier.result.Size = base, int64(len(old))
				return earlier.repeat(), nil
			default:
				return AppendResult{}, ErrUnresolved
			}
		}

		body := bytes.Clone(old)
		if len(body) != 0 && body[len(body)-1] != '\n' && !opts.NoNewline {
			body = append(body, '\n')
		}
		body = append(body, text...)
		result := AppendResult{PutResult: PutResult{Path: target, Hash: vaultcrypto.PlaintextHash(body), Size: int64(len(body))}, Created: !exists}
		record := &appendRecord{request: request, target: target, result: result, base: base, had: bytes.Contains(old, text)}

		_, err = e.send(ctx, target, version{hash: result.Hash, size: result.Size}, body, func(current *Version) error {
			if err := check(current); err != nil {
				return err
			}
			switch {
			case current == nil && !exists && opts.MustExist:
				return os.ErrNotExist
			case (current != nil) != exists, exists && current.Hash != base:
				return errChanged
			}
			before := e.snapshotLocked(target)
			if earlier != nil && !earlier.before.same(before) {
				return errChanged
			}
			record.before = before
			return nil
		})
		var unknown *UnknownOutcomeError
		if opts.Key != "" && (err == nil || errors.As(err, &unknown)) {
			record.done = err == nil
			e.appends.add(opts.Key, record)
		}
		switch {
		case err == nil:
			result.MirrorPending = !e.keep(target, body)
			return result, nil
		case !errors.Is(err, errChanged):
			return AppendResult{}, err
		}
		e.action("append_again", "path", target, "attempt", attempt+1)
	}
	return AppendResult{}, &ContendedError{Path: path}
}

func (r *appendRecord) repeat() AppendResult {
	result := r.result
	result.Repeated = true
	return result
}

// currentBody returns the path that a write to path changes, and the body of the
// newest known version, which is downloaded if the mirror does not have it.
func (e *Engine) currentBody(ctx context.Context, path string) (target string, body []byte, exists bool, err error) {
	e.mu.Lock()
	target, err = e.state.target(path, "")
	var remote version
	var has localCopy
	ent := e.state.entries[target]
	if ent != nil {
		remote, has = ent.remote, ent.copy
	}
	s := e.session
	e.mu.Unlock()
	switch {
	case s == nil:
		return "", nil, false, e.notReady("")
	case err != nil:
		return "", nil, false, err
	case ent == nil || remote.deleted:
		return target, nil, false, nil
	case remote.folder:
		return "", nil, false, ErrIsFolder
	}

	if remote.hash != "" && has.hash == remote.hash {
		body, err := e.mirror.read(target, has.side)
		if err == nil && vaultcrypto.PlaintextHash(body) == has.hash {
			return target, body, true, nil
		}
	}
	if remote.unconfirmed {
		return "", nil, false, e.notReady("the server did not tell the uid of the last change")
	}
	if err := e.take(ctx, s); err != nil {
		return "", nil, false, err
	}
	encrypted, err := s.pull(remote.uid)
	s.release()
	if err == nil {
		body, err = s.codec.DecryptBody(encrypted)
	}
	if err == nil {
		err = remotelist.VerifyBody(remotelist.Entry{Hash: remote.hash, Size: remote.size}, body)
	}
	if err != nil {
		return "", nil, false, &NotMirroredError{Path: target, Problem: err.Error(), RetryAt: time.Now().Add(e.cfg.FileRetryMin)}
	}
	// The worker would download the same. This also records a hash that the server
	// did not tell.
	if err := e.install(target, remote.uid, body); err != nil {
		if remote.hash == "" {
			return "", nil, false, &NotMirroredError{Path: target, Problem: err.Error(), RetryAt: time.Now().Add(e.cfg.FileRetryMin)}
		}
		e.logger.Warn("cannot store a file in the mirror", "path", target, "error", err)
	}
	return target, body, true, nil
}

// waitConnected waits until writes are possible.
func (e *Engine) waitConnected(ctx context.Context) error {
	limit := time.NewTimer(e.cfg.WriteWait)
	defer limit.Stop()
	for {
		e.mu.Lock()
		s, changed, closing := e.session, e.changed, e.closing
		e.mu.Unlock()
		if s != nil && !isDone(s.done) {
			return nil
		}
		if closing {
			return e.notReady("")
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		case <-limit.C:
			return e.notReady("")
		}
	}
}
