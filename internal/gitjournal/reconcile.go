package gitjournal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
)

// reconciler makes a tree equal to a directory.
type reconciler struct {
	store   *store
	root    *os.Root
	repo    fs.FileInfo // git directory, never recorded in itself
	skip    func(path string, d fs.DirEntry) bool
	buf     bytes.Buffer
	changes []Change
	skipped []string
}

func (r *reconciler) removed(p string) {
	r.changes = append(r.changes, Change{Path: p, Delete: true})
}

// folder makes n equal to the folder at path; path is "" for the top folder.
func (r *reconciler) folder(ctx context.Context, n *node, path string) error {
	if err := n.load(r.store); err != nil {
		return err
	}
	list, err := r.readDir(path)
	if err != nil {
		return err
	}
	seen := make(map[string]bool, len(list))
	for _, d := range list {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := d.Name()
		p := name
		if path != "" {
			p = path + "/" + name
		}
		if r.skip != nil && r.skip(p, d) {
			continue
		}
		if checkSegment(name) != nil {
			r.skipped = append(r.skipped, p)
			continue
		}
		var present bool
		switch {
		case d.IsDir():
			present, err = r.subfolder(ctx, n, name, p, d)
		case d.Type().IsRegular():
			present, err = r.file(n, name, p)
		default: // symbolic link, socket, ...
			r.skipped = append(r.skipped, p)
		}
		if err != nil {
			return err
		}
		seen[name] = present
	}
	for name, e := range n.entries {
		if seen[name] {
			continue
		}
		p := name
		if path != "" {
			p = path + "/" + name
		}
		if err := e.files(r.store, p, r.removed); err != nil {
			return err
		}
		delete(n.entries, name)
		n.dirty = true
	}
	return nil
}

// subfolder reports whether the folder has any content that is recorded.
func (r *reconciler) subfolder(ctx context.Context, n *node, name, p string, d fs.DirEntry) (bool, error) {
	if fi, err := d.Info(); err == nil && os.SameFile(fi, r.repo) {
		r.skipped = append(r.skipped, p)
		return false, nil
	}
	e := n.entries[name]
	if e == nil || e.dir == nil {
		e = newDirEntry()
	}
	if err := r.folder(ctx, e.dir, p); err != nil {
		return false, err
	}
	if len(e.dir.entries) == 0 {
		return false, nil
	}
	if old := n.entries[name]; old != e {
		if old != nil {
			r.removed(p)
		}
		n.entries[name] = e
	}
	n.dirty = n.dirty || e.dir.dirty
	return true, nil
}

// file reports whether the file still exists.
func (r *reconciler) file(n *node, name, p string) (bool, error) {
	f, err := r.open(p, fs.FileMode.IsRegular)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	r.buf.Reset()
	if _, err := r.buf.ReadFrom(f); err != nil {
		return false, err
	}
	data := r.buf.Bytes()
	h := plumbing.ComputeHash(plumbing.BlobObject, data)
	old := n.entries[name]
	if old.isFile(h) {
		return true, nil
	}
	if err := r.store.writeObject(plumbing.BlobObject, h, data); err != nil {
		return false, err
	}
	if old != nil && old.dir != nil {
		if err := old.files(r.store, p, r.removed); err != nil {
			return false, err
		}
	}
	n.entries[name] = &entry{mode: filemode.Regular, hash: h}
	n.dirty = true
	r.changes = append(r.changes, Change{Path: p})
	return true, nil
}

// readDir lists a folder. One that vanished is empty, except the top folder:
// a missing mirror must not be recorded as "everything deleted".
func (r *reconciler) readDir(path string) ([]fs.DirEntry, error) {
	name := path
	if name == "" {
		name = "."
	}
	f, err := r.open(name, fs.FileMode.IsDir)
	if errors.Is(err, fs.ErrNotExist) && path != "" {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	list, err := f.ReadDir(-1)
	slices.SortFunc(list, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return list, err
}

// open opens a file or folder below the root and makes sure that it did not go
// through a symbolic link at path. (os.Root alone allows links that stay inside
// the root.) A file that is being replaced gets a few attempts.
func (r *reconciler) open(path string, want func(fs.FileMode) bool) (*os.File, error) {
	for range 5 {
		before, err := r.root.Lstat(path)
		if err != nil {
			return nil, err
		}
		if !want(before.Mode()) {
			break
		}
		f, err := r.root.Open(path)
		if err != nil {
			return nil, err
		}
		after, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, err
		}
		if os.SameFile(before, after) {
			return f, nil
		}
		f.Close()
	}
	return nil, fmt.Errorf("%s changed while it was read", path)
}
