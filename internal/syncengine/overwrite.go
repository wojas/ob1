package syncengine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/wojas/ob1/internal/remotelist"
)

// The protocol has no conditional write, so a change that the server accepts from another
// device after the check of a write, and before that write is complete, is replaced. That
// cannot be prevented, but it can be seen: the server sends all events in the order in which
// it stores the changes, and that of our own change before the final reply. If one of
// another device comes in between the check and our own, our change replaced it.
//
// Without an echo the order is not known. Then nothing is reported, and confirm asks for the
// full listing. If the connection breaks before the echo, it cannot be known either.

// Overwritten is a revision of another device that a write has replaced. The server keeps
// it in the history of its path.
type Overwritten struct {
	Path   string    `json:"path"`
	UID    int64     `json:"uid"`
	Device string    `json:"device"`
	Time   time.Time `json:"time"` // its modification time, or when it came in if it has none
	// Deleted says that the other device deleted the file.
	Deleted bool `json:"deleted,omitempty"`

	hash string // empty if not known
	size int64
}

// Overwrite is an entry in the list of them.
type Overwrite struct {
	Overwritten
	At time.Time `json:"at"`
	// Merged says that the change was made again on top of that revision, so the file has
	// both.
	Merged bool `json:"merged"`
}

const (
	// maxOverwrites limits the ones that are listed, not those that are counted.
	maxOverwrites = 20
	// MergeRounds is how often a change is made again because of an Overwritten.
	MergeRounds = 2
)

func overwrittenBy(push remotelist.Push, v version) *Overwritten {
	at := time.Now()
	if v.mtime > 0 {
		at = time.UnixMilli(v.mtime)
	}
	return &Overwritten{Path: push.Path, UID: v.uid, Device: push.Device, Time: at.UTC(), Deleted: v.deleted, hash: v.hash, size: v.size}
}

// noteOverwrite returns the revision that a change has replaced, or nil, and puts it on the
// list. It is called once for each change, whatever its outcome is.
func (e *Engine) noteOverwrite(own *ownWrite) *Overwritten {
	e.mu.Lock()
	over := own.replaced
	if over == nil || own.want.folder {
		e.mu.Unlock()
		return nil
	}
	e.overwriteCount++
	e.overwrites = append(e.overwrites, Overwrite{Overwritten: *over, At: time.Now().UTC()})
	e.overwrites = slices.Clone(e.overwrites[max(len(e.overwrites)-maxOverwrites, 0):])
	e.dirty = true
	e.mu.Unlock()
	e.logger.Warn("a write replaced a version that another device had stored at the same moment; it is in the version history", "path", over.Path, "uid", over.UID, "device", over.Device, "time", over.Time, "deleted", over.Deleted)
	e.action("overwrote", "path", over.Path, "uid", over.UID, "device", over.Device, "time", over.Time, "deleted", over.Deleted)
	return over
}

// NoteMerged records that the file has the changes of a replaced revision again.
func (e *Engine) NoteMerged(over *Overwritten) {
	e.mu.Lock()
	for i := range e.overwrites {
		if e.overwrites[i].UID == over.UID {
			e.overwrites[i].Merged = true
			e.dirty = true
		}
	}
	e.mu.Unlock()
	e.logger.Info("merged the replaced version of another device", "path", over.Path, "uid", over.UID)
	e.action("overwrote_merged", "path", over.Path, "uid", over.UID)
}

// Revision downloads the body of a replaced revision.
func (e *Engine) Revision(ctx context.Context, over *Overwritten) ([]byte, error) {
	if over.Deleted {
		return nil, errors.New("the other device deleted the file")
	}
	e.mu.Lock()
	s := e.session
	e.mu.Unlock()
	if s == nil {
		return nil, e.notReady("")
	}
	if err := e.take(ctx, s); err != nil {
		return nil, err
	}
	encrypted, err := s.pull(over.UID)
	s.release()
	var body []byte
	if err == nil {
		body, err = s.codec.DecryptBody(encrypted)
	}
	if err == nil {
		err = remotelist.VerifyBody(over.hash, over.size, body)
	}
	if err != nil {
		return nil, fmt.Errorf("download revision %d of %q: %w", over.UID, over.Path, err)
	}
	return body, nil
}
