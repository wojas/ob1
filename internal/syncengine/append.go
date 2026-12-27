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

// appendAttempts limits how often an append starts again because another device
// changed the file.
const appendAttempts = 5

// AppendOptions says how Append works.
type AppendOptions struct {
	// NoNewline appends right after the existing text. Otherwise a newline comes in
	// between, unless the file is empty or ends with one.
	NoNewline bool
	MustExist bool // do not create the file
	// Key makes a repeated call with the same key and arguments safe: the text is
	// not appended twice, also if the outcome of the first call was unknown, and after a
	// restart. See Keys for how long it is remembered.
	Key string
	// Accept can refuse what the file would have after the append. exists says whether
	// there is a file already. Nil accepts everything.
	Accept func(body []byte, exists bool) error
	// Rule names what Accept demands, as one word. A call with the same Key and another Rule
	// is another request.
	Rule string
}

// AppendResult describes a version that the server has stored.
type AppendResult struct {
	PutResult
	Created bool
	// Repeated says that an earlier call with the same key has appended the text.
	Repeated bool
	// Merged says that another device changed the file in the same moment, and that the
	// text was appended to its version too, so that both changes are in the file.
	Merged bool
}

var (
	// ErrUnresolved is returned by Append if an earlier call with the key had an
	// unknown outcome, and the file has changed since then.
	ErrUnresolved = errors.New("it cannot be determined whether the earlier append was stored, because the file was changed since")
	// ErrUnresolvedMissing is an ErrUnresolved for a file that does not exist now, but
	// did at some time since the earlier call began, or could have.
	ErrUnresolvedMissing = fmt.Errorf("%w: it was deleted or renamed", ErrUnresolved)
)

// errChanged says that the file is not what the new text was made from.
var errChanged = errors.New("the file was changed")

// Append adds text at the end of a file as the server has it now, or creates the
// file. If other devices change the file at the same time, it starts again from
// their version, at most appendAttempts times. The same goes if their version turns out to
// have been overwritten, see mergeAppend. The errors are those of Put, and
// ErrNotText, NotMirroredError, ContendedError and those above.
func (e *Engine) Append(ctx context.Context, path string, text []byte, opts AppendOptions, check Check) (_ AppendResult, err error) {
	if err := e.beginWrite(ctx, path); err != nil {
		return AppendResult{}, err
	}
	defer e.endWrite()
	defer func() { err = e.withCreated(err) }()

	// Without a Rule, this is what earlier versions recorded.
	request := vaultcrypto.PlaintextHash([]byte(opts.Rule + strconv.Quote(path) + fmt.Sprint(opts.NoNewline, opts.MustExist) + string(text)))
	var earlier *KeyRecord
	if opts.Key != "" {
		var err error
		if earlier, err = e.keys.Find(opts.Key, "append", request); err != nil {
			return AppendResult{}, err
		}
		if earlier != nil {
			if earlier.Done {
				return repeatedAppend(earlier), nil
			}
			path = earlier.Path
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
		before := e.Snapshot(target)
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
			switch {
			case base == earlier.Base && earlier.Before.Same(before):
				// It was not stored, as far as known here.
			case !exists:
				// Either it was stored before the file went away, or not. Creating the file
				// would bring back a deleted note, or add the text to a second one.
				return AppendResult{}, ErrUnresolvedMissing
			case base == earlier.Result:
				earlier.Done = true
				e.endKey(opts.Key, earlier)
				return repeatedAppend(earlier), nil
			default:
				// Also if the text is in the file: another device can have written it.
				return AppendResult{}, ErrUnresolved
			}
		}

		body := appended(old, text, opts)
		if opts.Accept != nil && (exists || !opts.MustExist) {
			if err := opts.Accept(body, exists); err != nil {
				return AppendResult{}, err
			}
		}
		result := AppendResult{PutResult: PutResult{Path: target, Hash: vaultcrypto.PlaintextHash(body), Size: int64(len(body))}, Created: !exists}
		record := KeyRecord{Operation: "append", Request: request, Path: target, Base: base, Before: before, Result: result.Hash, Size: result.Size}
		if opts.Key != "" {
			// Before the check, so that writing the file does not come between that and the
			// upload.
			if err := e.keys.Begin(opts.Key, record); err != nil {
				return AppendResult{}, err
			}
		}

		_, result.Overwrote, err = e.send(ctx, target, version{hash: result.Hash, size: result.Size}, body, func(current *Version) error {
			if err := check(current); err != nil {
				return err
			}
			switch {
			case current == nil && !exists && opts.MustExist:
				return os.ErrNotExist
			case (current != nil) != exists, exists && current.Hash != base:
				return errChanged
			case opts.Key != "" && !before.Same(e.snapshotLocked(target)):
				return errChanged
			}
			return nil
		})
		var unknown *UnknownOutcomeError
		switch {
		case opts.Key == "":
		case err == nil:
			record.Done, record.Overwrote = true, result.Overwrote
			e.endKey(opts.Key, &record)
		case !errors.As(err, &unknown):
			e.endKey(opts.Key, earlier) // this attempt has stored nothing
		}
		switch {
		case err == nil:
			result.MirrorPending = !e.keep(target, body)
			if result.Overwrote != nil {
				result = e.mergeAppend(context.WithoutCancel(ctx), result, text, opts)
				if opts.Key != "" && result.Merged {
					record.Result, record.Size, record.Overwrote, record.Merged = result.Hash, result.Size, result.Overwrote, true
					e.endKey(opts.Key, &record)
				}
			}
			return result, nil
		case !errors.Is(err, errChanged):
			return AppendResult{}, err
		}
		e.action("append_again", "path", target, "attempt", attempt+1)
	}
	return AppendResult{}, &ContendedError{Path: path}
}

func appended(old []byte, text []byte, opts AppendOptions) []byte {
	body := bytes.Clone(old)
	if len(body) != 0 && body[len(body)-1] != '\n' && !opts.NoNewline {
		body = append(body, '\n')
	}
	return append(body, text...)
}

// mergeAppend repairs an append that has replaced a version of another device: it appends
// the text to that version and stores the result. The append itself is stored already, so
// a problem leaves the file as it is and Overwrote in the result.
func (e *Engine) mergeAppend(ctx context.Context, result AppendResult, text []byte, opts AppendOptions) AppendResult {
	device := result.Overwrote.Device
	for range MergeRounds {
		over := result.Overwrote
		theirs, err := e.Revision(ctx, over)
		if err == nil && !utf8.Valid(theirs) {
			err = ErrNotText
		}
		// A version from after the append can be based on it, and then has the text. One of
		// a third device can miss what was merged before.
		if err == nil && result.Merged && (over.Device != device || bytes.Contains(theirs, text)) {
			err = errors.New("it is not known what the version is based on")
		}
		var next *Overwritten
		body := appended(theirs, text, opts)
		if err == nil && opts.Accept != nil {
			err = opts.Accept(body, true)
		}
		hash := vaultcrypto.PlaintextHash(body)
		if err == nil {
			_, next, err = e.send(ctx, result.Path, version{hash: hash, size: int64(len(body))}, body, func(current *Version) error {
				if current == nil || current.Hash != result.Hash {
					return errChanged
				}
				return nil
			})
		}
		if err != nil {
			e.logger.Warn("cannot merge the replaced version of another device", "path", result.Path, "uid", over.UID, "error", err)
			e.action("overwrote_merge_error", "path", result.Path, "uid", over.UID, "error", err.Error())
			return result
		}
		e.NoteMerged(over)
		result.Merged = true
		result.PutResult = PutResult{Path: result.Path, Hash: hash, Size: int64(len(body)), MirrorPending: !e.keep(result.Path, body), Overwrote: next}
		if next == nil {
			return result
		}
	}
	return result
}

func repeatedAppend(record *KeyRecord) AppendResult {
	return AppendResult{PutResult: PutResult{Path: record.Path, Hash: record.Result, Size: record.Size, Overwrote: record.Overwrote}, Created: record.Base == "", Repeated: true, Merged: record.Merged}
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
	var failing *NotMirroredError
	if ent != nil && ent.outdated() && time.Now().Before(ent.askAgain) {
		// The server did not deliver it a moment ago. A client that does not wait must not
		// make the server fail as often as it asks.
		failing = &NotMirroredError{Path: target, Problem: "the server did not deliver it a moment ago", RetryAt: ent.askAgain}
	}
	e.mu.Unlock()
	switch {
	case s == nil:
		return "", nil, false, e.notReady("")
	case failing != nil && err == nil:
		return "", nil, false, failing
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
		err = remotelist.VerifyBody(remote.hash, remote.size, body)
	}
	if err != nil {
		again := time.Now().Add(e.cfg.FileRetryMin)
		e.mu.Lock()
		if ent.remote == remote {
			ent.askAgain = again
		}
		e.mu.Unlock()
		return "", nil, false, &NotMirroredError{Path: target, Problem: err.Error(), RetryAt: again}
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
