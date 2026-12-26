package gitjournal

import (
	"io"
	"slices"
	"sort"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// emptyTree is the hash of a tree without entries.
var emptyTree = plumbing.ComputeHash(plumbing.TreeObject, nil)

// node is a folder of the tree being edited. Its entries are read when they are
// first needed, so untouched folders are never read.
type node struct {
	hash    plumbing.Hash
	entries map[string]*entry // nil: not read yet
	dirty   bool              // hash is out of date
}

type entry struct {
	mode filemode.FileMode
	hash plumbing.Hash // unused for folders
	dir  *node         // set for folders
}

func newNode() *node { return &node{hash: emptyTree, entries: map[string]*entry{}} }

func newDirEntry() *entry { return &entry{mode: filemode.Dir, dir: newNode()} }

func (n *node) load(s *store) error {
	if n.entries != nil {
		return nil
	}
	list, err := s.readTree(n.hash)
	if err != nil {
		return err
	}
	n.entries = make(map[string]*entry, len(list))
	for _, te := range list {
		e := &entry{mode: te.Mode, hash: te.Hash}
		if te.Mode == filemode.Dir {
			e.dir = &node{hash: te.Hash}
		}
		n.entries[te.Name] = e
	}
	return nil
}

// isFile reports whether e is exactly the file that set would create.
func (e *entry) isFile(h plumbing.Hash) bool {
	return e != nil && e.mode == filemode.Regular && e.hash == h
}

// set makes path a file with the given blob. A file in the place of one of its
// parent folders, or a folder in its own place, is replaced. It reports whether
// anything changed.
func (n *node) set(s *store, path string, h plumbing.Hash) (bool, error) {
	if err := n.load(s); err != nil {
		return false, err
	}
	name, rest, nested := strings.Cut(path, "/")
	e := n.entries[name]
	if !nested {
		if e.isFile(h) {
			return false, nil
		}
		n.entries[name] = &entry{mode: filemode.Regular, hash: h}
		n.dirty = true
		return true, nil
	}
	if e == nil || e.dir == nil {
		e = newDirEntry()
		n.entries[name] = e
	}
	changed, err := e.dir.set(s, rest, h)
	n.dirty = n.dirty || changed
	return changed, err
}

// remove deletes the file at path. It does nothing if there is no such file or
// if path is a folder. It reports whether anything changed.
func (n *node) remove(s *store, path string) (bool, error) {
	if err := n.load(s); err != nil {
		return false, err
	}
	name, rest, nested := strings.Cut(path, "/")
	e := n.entries[name]
	if e == nil || nested != (e.dir != nil) {
		return false, nil
	}
	if !nested {
		delete(n.entries, name)
		n.dirty = true
		return true, nil
	}
	changed, err := e.dir.remove(s, rest)
	n.dirty = n.dirty || changed
	return changed, err
}

// files calls fn with the path of every file in the entry at path.
func (e *entry) files(s *store, path string, fn func(string)) error {
	if e.dir == nil {
		fn(path)
		return nil
	}
	if err := e.dir.load(s); err != nil {
		return err
	}
	for name, child := range e.dir.entries {
		if err := child.files(s, path+"/"+name, fn); err != nil {
			return err
		}
	}
	return nil
}

// rawObject is an encoded object that is not written yet.
type rawObject struct {
	typ  plumbing.ObjectType
	hash plumbing.Hash
	data []byte
}

// encodable is implemented by *object.Tree and *object.Commit.
type encodable interface {
	Encode(plumbing.EncodedObject) error
}

func encode(typ plumbing.ObjectType, v encodable) (rawObject, error) {
	var mem plumbing.MemoryObject
	if err := v.Encode(&mem); err != nil {
		return rawObject{}, err
	}
	r, err := mem.Reader()
	if err != nil {
		return rawObject{}, err
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	return rawObject{typ, plumbing.ComputeHash(typ, data), data}, err
}

// build updates the hashes of all changed folders, drops the ones that became
// empty, and appends the new tree objects to out, children first.
func (n *node) build(out *[]rawObject) error {
	if !n.dirty {
		return nil
	}
	list := make([]object.TreeEntry, 0, len(n.entries))
	for name, e := range n.entries {
		h := e.hash
		if e.dir != nil {
			if err := e.dir.build(out); err != nil {
				return err
			}
			if h = e.dir.hash; h == emptyTree {
				delete(n.entries, name)
				continue
			}
		}
		list = append(list, object.TreeEntry{Name: name, Mode: e.mode, Hash: h})
	}
	sort.Sort(object.TreeEntrySorter(list))
	obj, err := encode(plumbing.TreeObject, &object.Tree{Entries: slices.Clip(list)})
	if err != nil {
		return err
	}
	n.hash = obj.hash
	n.dirty = false
	*out = append(*out, obj)
	return nil
}
