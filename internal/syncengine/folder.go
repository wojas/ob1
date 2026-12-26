package syncengine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
)

// ErrIsFile is returned by DeleteFolder for a file.
var ErrIsFile = errors.New("path is a file")

// FolderNotEmptyError is returned by DeleteFolder.
type FolderNotEmptyError struct {
	Path    string
	Entries int // files and folders in it, at any depth
}

func (e *FolderNotEmptyError) Error() string {
	return fmt.Sprintf("folder %q is not empty: it has %d entries", e.Path, e.Entries)
}

// DeleteFolder deletes a folder that has nothing in it, as far as the server has
// told. If another device adds a file in the same moment, only the folder's own
// entry is deleted, never the file. The other errors are those of Delete.
func (e *Engine) DeleteFolder(ctx context.Context, path string) error {
	if err := e.beginWrite(ctx, path); err != nil {
		return err
	}
	defer e.endWrite()

	e.mu.Lock()
	s := e.session
	e.mu.Unlock()
	if s == nil {
		return e.notReady("")
	}
	if err := e.take(ctx, s); err != nil {
		return err
	}
	defer s.release()
	if err := e.barrier(ctx, s); err != nil {
		return err
	}
	own, err := e.admitFolderDelete(path)
	if err != nil {
		return err
	}
	req, err := s.codec.FolderPush(path)
	if err != nil {
		return err
	}
	req.Deleted = true
	if err := ctx.Err(); err != nil {
		return err
	}
	e.action("push", "path", path, "folder", true, "deleted", true)
	if err := s.push(req, nil, func() bool { return false }); err != nil {
		e.action("push_error", "path", path, "error", err.Error())
		var lost *lostError
		if errors.As(err, &lost) {
			return &UnknownOutcomeError{Err: err, Timeout: lost.timeout}
		}
		return fmt.Errorf("server refused to delete the folder %q: %w", path, err)
	}
	e.confirm(own)
	return nil
}

func (e *Engine) admitFolderDelete(path string) (*ownWrite, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.state.exists(path) {
		if other := e.state.alike(path, ""); other != "" {
			return nil, &OtherNameError{Path: path, Existing: other}
		}
		return nil, os.ErrNotExist
	}
	if !e.state.entries[path].remote.folder {
		return nil, ErrIsFile
	}
	inside := 0
	for _, ent := range e.state.entries {
		if !ent.remote.deleted && strings.HasPrefix(ent.path, path+"/") {
			inside++
		}
	}
	if inside != 0 {
		return nil, &FolderNotEmptyError{Path: path, Entries: inside}
	}
	e.own = &ownWrite{path: path, want: version{folder: true, deleted: true}}
	return e.own, nil
}
