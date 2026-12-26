package syncengine

import (
	"errors"
	"fmt"
	"syscall"
	"time"
)

// A download is wasted if the body cannot be stored, and the server is not to be
// bothered again and again because of a local problem. So before every download, a
// small temporary file shows whether the mirror takes files at that place. If it
// takes none at all, everything waits, and only that test is repeated.

// mirrorFailed records that a change of the mirror for ent did not work, and finds
// out if that is about this file or about the whole mirror. The caller holds
// mirrorMu.
func (e *Engine) mirrorFailed(ent *entry, err error) {
	err = fmt.Errorf("update mirror: %w", err)
	e.mu.Lock()
	paused := e.mirrorErr != nil
	e.mu.Unlock()
	var all error
	if !paused {
		all = e.mirror.probeAll()
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	ent.local, e.dirty = true, true // the next run has to test this file first, too
	if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
		if size := max(ent.remote.size, 1); e.noRoom == 0 || size < e.noRoom {
			e.noRoom = size
		}
	}
	if all != nil {
		e.pauseLocked(all)
	}
	if e.mirrorErr != nil {
		e.blockLocked(ent)
		return
	}
	e.problemLocked(ent, err)
}

// pauseLocked stops all downloads until testMirror finds that the mirror can be
// used again.
func (e *Engine) pauseLocked(err error) {
	e.mirrorErr = err
	e.mirrorFailures++
	delay := retryDelay(e.mirrorFailures, e.cfg.FileRetryMin, e.cfg.FileRetryMax)
	e.mirrorRetryAt = time.Now().Add(delay)
	e.logger.Warn("cannot store files in the mirror; nothing is downloaded until that works", "path", e.files, "error", err, "retry_in", delay)
	e.action("mirror_error", "failures", e.mirrorFailures, "retry_in", delay.String(), "error", err.Error())
	for path := range e.blocked {
		if ent := e.state.entries[path]; ent != nil && ent.problem != "" {
			e.blockLocked(ent)
		}
	}
	e.saveSoonLocked()
	e.wakeLocked()
}

// blockLocked makes an entry wait for the mirror instead of a time of its own.
func (e *Engine) blockLocked(ent *entry) {
	ent.problem = fmt.Sprintf("update mirror: %v", e.mirrorErr)
	ent.retryAt = e.mirrorRetryAt
	delete(e.failing, ent.path)
	e.blocked[ent.path] = true
}

// testMirror ends the pause if the mirror takes files again.
func (e *Engine) testMirror() {
	e.mirrorMu.Lock()
	defer e.mirrorMu.Unlock()
	err := e.mirror.probeAll()
	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil {
		e.pauseLocked(err)
		return
	}
	e.logger.Info("the mirror can be used again", "path", e.files, "waiting", len(e.blocked))
	e.action("mirror_usable", "waiting", len(e.blocked))
	// mirrorFailures stays until a file was stored, in case this was not true.
	e.mirrorErr, e.mirrorRetryAt = nil, time.Time{}
	for path := range e.blocked {
		if ent := e.state.entries[path]; ent != nil {
			ent.problem, ent.retryAt = "", time.Time{}
			e.settleLocked(path)
		}
	}
	clear(e.blocked)
}

// mirrorSeen is told by a scan whether the folder of the mirror is where it was.
func (e *Engine) mirrorSeen(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var gone *MirrorGoneError
	switch {
	case err != nil && e.mirrorErr == nil:
		e.pauseLocked(err)
	case err == nil && errors.As(e.mirrorErr, &gone):
		e.mirrorRetryAt = time.Now() // do not wait for the next test
		e.wakeLocked()
	}
}

// prepare finds out, before a download, whether the mirror will take the file.
func (e *Engine) prepare(path string) bool {
	e.mirrorMu.Lock()
	defer e.mirrorMu.Unlock()
	e.mu.Lock()
	ent := e.state.entries[path]
	if ent == nil || !ent.outdated() {
		e.mu.Unlock()
		return true // beginDownload looks at that
	}
	remote, side, again := ent.remote, e.state.collides(ent), ent.local
	size := int64(1)
	if again || e.noRoom != 0 && remote.size >= e.noRoom {
		size = max(remote.size, 1)
	}
	e.mu.Unlock()

	var err error
	if again && !side {
		// What was in the way the last time can still be there.
		err = e.makeRoom(ent, remote.hash)
	}
	if err == nil {
		err = e.mirror.probe(path, side, size)
	}
	if err != nil {
		e.mirrorFailed(ent, err)
	}
	return err == nil
}
