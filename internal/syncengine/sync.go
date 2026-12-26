package syncengine

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"time"

	"github.com/wojas/ob1/internal/remotelist"
	"github.com/wojas/ob1/internal/vaultcrypto"
)

// settleLocked makes the worker look at a path.
func (e *Engine) settleLocked(path string) {
	ent := e.state.entries[path]
	if ent == nil || ent.settling {
		return
	}
	ent.settling = true
	e.settling = append(e.settling, path)
	e.wakeLocked()
}

// workLoop brings the mirror in line with the state. Local work goes first, so
// that deleted files are gone before new ones need their place.
func (e *Engine) workLoop(ctx context.Context) {
	for ctx.Err() == nil {
		e.mu.Lock()
		retry := e.retryLocked(time.Now())
		var local, download string
		s := e.session
		switch {
		case len(e.settling) != 0:
			local, e.settling = e.settling[0], e.settling[1:]
			if ent := e.state.entries[local]; ent != nil {
				ent.settling = false
			}
		case len(e.downloads) != 0 && s != nil:
			download, e.downloads = e.downloads[0], e.downloads[1:]
			if ent := e.state.entries[download]; ent != nil {
				ent.waiting = false
			}
		}
		e.downloading = download != ""
		e.busy = local != "" || e.downloading
		if !e.busy {
			if s != nil && !e.complete && e.idleLocked() {
				e.complete, e.dirty = true, true
				e.action("initial_sync_complete", "entries", len(e.state.entries))
			}
			e.broadcastLocked()
		}
		e.mu.Unlock()

		switch {
		case local != "":
			e.settle(local)
		case download != "":
			e.download(ctx, s, download)
		default:
			timer := time.NewTimer(retry)
			select {
			case <-e.workerWake:
			case <-timer.C:
			case <-ctx.Done():
			}
			timer.Stop()
		}
	}
}

// retryLocked puts entries back to work whose retry time has come, and returns
// the time until the next one.
func (e *Engine) retryLocked(now time.Time) time.Duration {
	next := time.Hour
	for path := range e.failing {
		ent := e.state.entries[path]
		if ent == nil || ent.problem == "" {
			delete(e.failing, path)
			continue
		}
		if wait := ent.retryAt.Sub(now); wait > 0 {
			next = min(next, wait)
			continue
		}
		delete(e.failing, path)
		e.settleLocked(path)
	}
	return next
}

// problemLocked records why an entry cannot be mirrored. The rest continues.
func (e *Engine) problemLocked(ent *entry, err error) {
	ent.failures++
	delay := retryDelay(ent.failures, e.cfg.FileRetryMin, e.cfg.FileRetryMax)
	ent.problem = err.Error()
	ent.retryAt = time.Now().Add(delay)
	e.failing[ent.path] = true
	e.logger.Warn("cannot mirror a file; trying again later", "path", ent.path, "error", err, "retry_in", delay)
	e.action("file_unavailable", "path", ent.path, "uid", ent.remote.uid, "failures", ent.failures, "retry_in", delay.String(), "error", err.Error())
}

// settle does everything for a path that needs no network: remove the copy of a
// deleted file, move a copy to where it belongs, and queue a download.
func (e *Engine) settle(path string) {
	e.mirrorMu.Lock()
	defer e.mirrorMu.Unlock()

	e.mu.Lock()
	ent := e.state.entries[path]
	if ent == nil {
		e.mu.Unlock()
		return
	}
	wanted, side := ent.remote.isFile(), e.state.collides(ent)
	has := ent.copy
	e.mu.Unlock()

	var err error
	switch {
	case has.hash == "":
	case !wanted:
		err = e.discard(ent)
	case has.side != side:
		err = e.move(ent, side)
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case err != nil:
		e.problemLocked(ent, fmt.Errorf("update mirror: %w", err))
	case ent.outdated():
		if !ent.waiting && (ent.problem == "" || !time.Now().Before(ent.retryAt)) {
			ent.waiting = true
			e.downloads = append(e.downloads, path)
		}
	default:
		ent.clearProblem()
		if ent.expired && ent.copy.hash == "" {
			delete(e.state.entries, path)
		}
	}
}

// look reads the changing parts of an entry.
func (e *Engine) look(ent *entry) (version, localCopy) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return ent.remote, ent.copy
}

// discard removes the copy of an entry. The caller holds mirrorMu.
func (e *Engine) discard(ent *entry) error {
	_, has := e.look(ent)
	if err := e.removeCopy(ent, has.side); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.state.setCopy(ent, localCopy{})
	e.dirty = true
	if !ent.remote.isFile() {
		e.reportLocked(Change{Path: ent.path, Deleted: true, Source: ent.source})
	}
	e.action("remove_cache_file", "path", ent.path)
	return nil
}

// move stores the copy of an entry in the other place. A copy that cannot be
// read is dropped, so that it is downloaded again. The caller holds mirrorMu.
func (e *Engine) move(ent *entry, side bool) error {
	_, has := e.look(ent)
	body, err := e.mirror.read(ent.path, has.side)
	if err != nil || vaultcrypto.PlaintextHash(body) != has.hash {
		return e.discard(ent)
	}
	modified, err := e.store(ent, body, side)
	if err != nil {
		return err
	}
	if err := e.removeCopy(ent, has.side); err != nil {
		e.logger.Warn("cannot remove a moved mirror file", "path", ent.path, "error", err)
	}
	has.side, has.modified = side, modified
	e.mu.Lock()
	defer e.mu.Unlock()
	e.state.setCopy(ent, has)
	e.dirty = true
	e.action("move_cache_file", "path", ent.path, "side", side)
	return nil
}

// store writes a body for ent, after moving or removing what is in the way. The
// result is for localCopy.modified. The caller holds mirrorMu.
func (e *Engine) store(ent *entry, body []byte, side bool) (int64, error) {
	if !side {
		if err := e.mirror.reopen(); err != nil {
			return 0, err
		}
		folder := e.mirror.isFolder(ent.path)
		var blocking []*entry
		e.mu.Lock()
		for _, path := range e.state.inTheWay(ent, folder) {
			blocking = append(blocking, e.state.entries[path])
		}
		e.mu.Unlock()
		for _, other := range blocking {
			var err error
			if remote, _ := e.look(other); remote.isFile() {
				err = e.move(other, true)
			} else {
				err = e.discard(other)
			}
			if err != nil {
				return 0, fmt.Errorf("make room for %q: %w", other.path, err)
			}
			e.mu.Lock()
			e.settleLocked(other.path)
			e.mu.Unlock()
		}
		if err := e.makeWay(ent, vaultcrypto.PlaintextHash(body)); err != nil {
			return 0, err
		}
	}
	return e.mirror.write(ent.path, side, body)
}

// install puts a body in the mirror if it still is the current version of path.
// A file whose hash the server does not know is matched by uid.
func (e *Engine) install(path string, uid int64, body []byte) error {
	hash := vaultcrypto.PlaintextHash(body)
	e.mirrorMu.Lock()
	defer e.mirrorMu.Unlock()

	e.mu.Lock()
	ent := e.state.entries[path]
	if ent == nil || !ent.remote.isFile() || (ent.remote.hash != hash && (ent.remote.hash != "" || ent.remote.uid != uid)) {
		e.mu.Unlock()
		return nil
	}
	has, side := ent.copy, e.state.collides(ent)
	e.mu.Unlock()

	modified := has.modified
	if has.hash != hash || has.side != side {
		var err error
		if modified, err = e.store(ent, body, side); err != nil {
			return err
		}
		if has.hash != "" && has.side != side {
			if err := e.removeCopy(ent, has.side); err != nil {
				e.logger.Warn("cannot remove an old mirror file", "path", path, "error", err)
			}
		}
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if ent.remote.hash == "" && ent.remote.uid == uid {
		ent.remote.hash = hash
	}
	e.state.setCopy(ent, localCopy{hash: hash, size: int64(len(body)), mtime: ent.remote.mtime, side: side, modified: modified})
	ent.clearProblem()
	e.dirty = true
	if has.hash != hash {
		e.reportLocked(Change{Path: path, Source: ent.source})
		e.action("write_cache_file", "path", path, "bytes", len(body), "hash", hash, "side", side)
	}
	return nil
}

// download gets the current version of a file and puts it in the mirror.
func (e *Engine) download(ctx context.Context, s *session, path string) {
	if e.adopt(path) {
		return
	}
	if err := s.acquire(ctx); err != nil {
		e.mu.Lock()
		e.settleLocked(path)
		e.mu.Unlock()
		return
	}
	ent, version, ok := e.beginDownload(path)
	if !ok {
		s.release()
		return
	}
	encrypted, err := s.pull(version.uid)
	s.release()
	var body []byte
	if err == nil {
		body, err = s.codec.DecryptBody(encrypted)
	}
	if err == nil {
		err = remotelist.VerifyBody(remotelist.Entry{Hash: version.hash, Size: version.size}, body)
	}
	if err != nil {
		e.downloadFailed(ent, version, fmt.Errorf("download: %w", err), ctx.Err() != nil)
		return
	}

	if err := e.install(path, version.uid, body); err != nil {
		e.mu.Lock()
		if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) || errors.Is(err, syscall.EROFS) {
			e.diskFailures++
			e.diskProblem = err
			e.diskRetryAt = time.Now().Add(retryDelay(e.diskFailures, e.cfg.FileRetryMin, e.cfg.FileRetryMax))
		}
		e.mu.Unlock()
		e.downloadFailed(ent, version, fmt.Errorf("update mirror: %w", err), false)
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.diskFailures = 0
	e.settleLocked(path) // it may have changed during the download
}

// beginDownload returns the version to download, unless there is a reason not to
// ask the server for it.
func (e *Engine) beginDownload(path string) (ent *entry, v version, ok bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	ent = e.state.entries[path]
	switch {
	case ent == nil || !ent.outdated():
	case e.own != nil && e.own.path == path:
		// A write stores its own body, and has its path looked at after that.
	case time.Now().Before(e.diskRetryAt):
		// Do not make the server send what cannot be stored.
		e.problemLocked(ent, fmt.Errorf("update mirror: %w", e.diskProblem))
	case ent.remote.unconfirmed:
		// Only the server knows the uid, which it tells in a listing.
		e.problemLocked(ent, errors.New("the server did not tell the uid of this upload"))
		e.resyncLocked("uid of " + path + " is unknown")
	default:
		return ent, ent.remote, true
	}
	return nil, version{}, false
}

func (e *Engine) downloadFailed(ent *entry, v version, err error, stopping bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if ent.remote != v {
		e.settleLocked(ent.path) // there is another version to download
		return
	}
	var lost *lostError
	if errors.As(err, &lost) {
		// Once is bad luck, and says nothing about the file.
		if ent.lost++; ent.lost == 1 || errors.Is(err, errResync) || stopping {
			e.settleLocked(ent.path)
			return
		}
	}
	e.problemLocked(ent, err)
}
