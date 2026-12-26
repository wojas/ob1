package gitjournal

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/go-git/go-billy/v5/osfs"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/format/objfile"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/filesystem"
)

const (
	// lockWait is how long to wait for another process that holds the lock on
	// the branch.
	lockWait = 2 * time.Second
	// staleLock is the age at which a lock is taken to be left over from a
	// crash. git and this package hold it for milliseconds.
	staleLock = 10 * time.Minute
)

// store gives access to the objects and the one branch of a repository.
//
// Objects are read through go-git. Objects and the branch are written here,
// because go-git syncs neither to disk and rewrites a branch file in place: a
// crash could leave the branch empty or pointing at a missing object.
type store struct {
	dir     string // git directory; the shared one if there are linked worktrees
	bare    bool
	ref     plumbing.ReferenceName
	objects *filesystem.Storage
	noSync  bool // only for tests that write thousands of files
}

// openStore opens the repository at path, or creates a bare one if path does
// not exist or is an empty directory, unless there has been one.
func openStore(path string, ref plumbing.ReferenceName, existed bool) (*store, *config.Config, error) {
	entries, err := os.ReadDir(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, err
	}
	if len(entries) == 0 && existed {
		return nil, nil, fmt.Errorf("%w: there is nothing at %s", ErrIncomplete, path)
	}
	if len(entries) == 0 {
		_, err := git.PlainInitWithOptions(path, &git.PlainInitOptions{
			Bare:        true,
			InitOptions: git.InitOptions{DefaultBranch: ref},
		})
		if err != nil {
			return nil, nil, fmt.Errorf("create repository %s: %w", path, err)
		}
	}
	dir, err := gitDir(path)
	if errors.Is(err, git.ErrRepositoryNotExists) {
		kind := ErrInvalidOptions
		if existed || slices.ContainsFunc(entries, isPartOfRepository) {
			kind = ErrIncomplete
		}
		return nil, nil, fmt.Errorf("%w: %w", kind, err)
	}
	if err != nil {
		return nil, nil, err
	}
	for _, name := range []string{"HEAD", "config"} {
		// go-git would take the defaults for a missing config.
		if _, err := os.Stat(filepath.Join(dir, name)); errors.Is(err, fs.ErrNotExist) {
			return nil, nil, fmt.Errorf("%w: %s has no %s", ErrIncomplete, path, name)
		} else if err != nil {
			return nil, nil, err
		}
	}
	s := &store{dir: dir, ref: ref}
	s.reopen()
	// Open checks for repository extensions that go-git does not support.
	repo, err := git.Open(s.objects, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("open repository %s: %w", path, err)
	}
	cfg, err := repo.Config()
	if err != nil {
		return nil, nil, fmt.Errorf("open repository %s: %w", path, err)
	}
	s.bare = cfg.Core.IsBare
	return s, cfg, nil
}

// isPartOfRepository reports whether an entry of a folder can come from a repository of
// which the rest is missing.
func isPartOfRepository(entry fs.DirEntry) bool {
	switch entry.Name() {
	case ".git", "HEAD", "config", "description", "hooks", "info", "logs", "objects", "packed-refs", "refs":
		return true
	}
	return false
}

// gitDir finds the git directory for path, which is a bare repository, a git
// directory, or the top folder of a worktree. It does not search parent folders.
func gitDir(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(path, ".git")
	fi, err := os.Stat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		dir = path
	case err != nil:
		return "", err
	case !fi.IsDir(): // linked worktree or submodule
		data, err := os.ReadFile(dir)
		if err != nil {
			return "", err
		}
		target, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir: ")
		if !ok {
			return "", fmt.Errorf("%s: %w", path, git.ErrRepositoryNotExists)
		}
		dir = resolve(path, target)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "commondir")); err == nil {
		dir = resolve(dir, strings.TrimSpace(string(data)))
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	for _, name := range []string{"objects", "refs"} {
		if fi, err := os.Stat(filepath.Join(dir, name)); err != nil || !fi.IsDir() {
			return "", fmt.Errorf("%s: %w", path, git.ErrRepositoryNotExists)
		}
	}
	return dir, nil
}

// Folders returns the folders that belong to the repository at path: path itself,
// the git directory, and the top folders of all worktrees. If there is no
// repository, that is only path.
func Folders(path string) []string {
	out := []string{path}
	dir, err := gitDir(path)
	if err != nil {
		return out
	}
	out = append(out, dir)
	if filepath.Base(dir) == ".git" {
		out = append(out, filepath.Dir(dir))
	}
	linked, _ := filepath.Glob(filepath.Join(escapeGlob(dir), "worktrees", "*", "gitdir"))
	for _, name := range linked {
		if data, err := os.ReadFile(name); err == nil {
			out = append(out, filepath.Dir(resolve(filepath.Dir(name), strings.TrimSpace(string(data)))))
		}
	}
	return out
}

func resolve(base, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(base, path)
}

// openObjects opens the object database. Files larger than threshold are read
// from disk when needed instead of being loaded; 0 always loads them.
func openObjects(dir string, threshold int64) *filesystem.Storage {
	return filesystem.NewStorageWithOptions(osfs.New(dir),
		cache.NewObjectLRU(8*cache.MiByte),
		filesystem.Options{LargeObjectThreshold: threshold})
}

func (s *store) reopen() { s.objects = openObjects(s.dir, 0) }

// readTree reads the entries of a tree. go-git remembers which packs exist, so
// after a "git gc" the first read fails and the storage has to be opened again.
func (s *store) readTree(h plumbing.Hash) ([]object.TreeEntry, error) {
	t, err := object.GetTree(s.objects, h)
	if err != nil {
		s.reopen()
		t, err = object.GetTree(s.objects, h)
	}
	if err != nil {
		return nil, fmt.Errorf("read tree %s: %w", h, err)
	}
	return t.Entries, nil
}

func (s *store) readCommit(h plumbing.Hash) (*object.Commit, error) {
	c, err := object.GetCommit(s.objects, h)
	if err != nil {
		return nil, fmt.Errorf("read commit %s: %w", h, err)
	}
	return c, nil
}

// writeObject stores data, whose hash the caller has computed, as a loose
// object and syncs it to disk.
func (s *store) writeObject(typ plumbing.ObjectType, h plumbing.Hash, data []byte) (err error) {
	name := h.String()
	path := filepath.Join(s.dir, "objects", name[:2], name[2:])
	if fi, err := os.Stat(path); err == nil && fi.Size() > 0 {
		// A concurrent "git gc" deletes old objects that nothing refers to
		// yet, so an existing one is reused only if it can be made new.
		now := time.Now()
		if os.Chtimes(path, now, now) == nil {
			return nil
		}
	}

	// git cleans up files with this prefix if a crash leaves one behind.
	f, err := os.CreateTemp(filepath.Join(s.dir, "objects"), "tmp_obj_")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			f.Close()
			os.Remove(f.Name())
			err = fmt.Errorf("write object: %w", err)
		}
	}()
	w := objfile.NewWriter(f)
	if err := w.WriteHeader(typ, int64(len(data))); err != nil {
		return err
	}
	if _, err := w.Write(data); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	if err := f.Chmod(0o444); err != nil {
		return err
	}
	if !s.noSync {
		if err := f.Sync(); err != nil {
			return err
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// tip returns the commit the branch points at, or the zero hash if the branch
// does not exist.
func (s *store) tip() (plumbing.Hash, error) {
	r, err := s.objects.Reference(s.ref)
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return plumbing.ZeroHash, nil
	}
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("read %s: %w", s.ref, err)
	}
	if r.Type() != plumbing.HashReference {
		return plumbing.ZeroHash, fmt.Errorf("%s is a symbolic reference", s.ref)
	}
	return r.Hash(), nil
}

// checkComplete fails with ErrIncomplete if the branch cannot have its history yet. last
// is Options.Last.
func (s *store) checkComplete(tip plumbing.Hash, last string) error {
	switch {
	case !tip.IsZero() && (last == "" || tip.String() == last):
		return nil
	case !tip.IsZero():
		// Whoever moves a branch writes a file for it, and so does this package. If there is
		// only the line of an earlier "git gc" in packed-refs, that file is missing.
		if _, err := os.Stat(filepath.Join(s.dir, filepath.FromSlash(s.ref.String()))); !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return fmt.Errorf("%w: branch %s was at %s, but there is only an older entry in packed-refs", ErrIncomplete, s.ref.Short(), last)
	case last != "":
		return fmt.Errorf("%w: branch %s was at %s, but it does not exist", ErrIncomplete, s.ref.Short(), last)
	}
	// This package never packs, and git only packs what a branch or tag has.
	packs, err := filepath.Glob(filepath.Join(escapeGlob(s.dir), "objects", "pack", "*.pack"))
	if err != nil || len(packs) == 0 {
		return err
	}
	iter, err := s.objects.IterReferences()
	if err != nil {
		return err
	}
	found := false
	err = iter.ForEach(func(r *plumbing.Reference) error {
		found = found || r.Type() == plumbing.HashReference
		return nil
	})
	if err == nil && !found {
		err = fmt.Errorf("%w: it has packed objects, but no branch", ErrIncomplete)
	}
	return err
}

// checkNamespace rejects a new branch that git could not store next to the
// existing ones, such as a/b when there is a branch a.
func (s *store) checkNamespace() error {
	iter, err := s.objects.IterReferences()
	if err != nil {
		return err
	}
	name := s.ref.String()
	return iter.ForEach(func(r *plumbing.Reference) error {
		other := r.Name().String()
		if strings.HasPrefix(name, other+"/") || strings.HasPrefix(other, name+"/") {
			return fmt.Errorf("branch %s conflicts with existing %s", s.ref.Short(), other)
		}
		return nil
	})
}

// checkNotCheckedOut fails if the branch is checked out in the worktree of a
// non-bare repository or in any linked worktree.
func (s *store) checkNotCheckedOut() error {
	heads, err := filepath.Glob(filepath.Join(escapeGlob(s.dir), "worktrees", "*", "HEAD"))
	if err != nil {
		return err
	}
	if !s.bare {
		heads = append(heads, filepath.Join(s.dir, "HEAD"))
	}
	for _, head := range heads {
		data, err := os.ReadFile(head)
		if errors.Is(err, fs.ErrNotExist) {
			continue // worktree just removed
		}
		if err != nil {
			return err
		}
		target, ok := strings.CutPrefix(string(data), "ref:")
		if ok && strings.TrimSpace(target) == s.ref.String() {
			return fmt.Errorf("%w: %s (%s)", ErrBranchCheckedOut, s.ref.Short(), head)
		}
	}
	return nil
}

func escapeGlob(p string) string {
	if filepath.Separator == '\\' {
		return p // no escapes on Windows
	}
	return strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`).Replace(p)
}

// moveTip moves the branch from old to new, or returns ErrBranchMoved if it is
// not at old. It uses git's own lock file, so it is safe against git commands.
func (s *store) moveTip(old, new plumbing.Hash) (err error) {
	path := filepath.Join(s.dir, filepath.FromSlash(s.ref.String()))
	lock := path + ".lock"
	f, err := createLock(lock)
	if err != nil {
		return fmt.Errorf("lock %s: %w", s.ref, err)
	}
	defer func() {
		if err != nil {
			f.Close()
			os.Remove(lock)
		}
	}()
	cur, err := s.tip()
	if err != nil {
		return err
	}
	if cur != old {
		return movedError(s.ref, old, cur)
	}
	if _, err := f.WriteString(new.String() + "\n"); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(lock, path)
}

func movedError(ref plumbing.ReferenceName, want, got plumbing.Hash) error {
	show := func(h plumbing.Hash) string {
		if h.IsZero() {
			return "missing"
		}
		return h.String()
	}
	err := fmt.Errorf("%w: %s is %s, expected %s", ErrBranchMoved, ref.Short(), show(got), show(want))
	if got.IsZero() {
		err = fmt.Errorf("%w: %w", ErrIncomplete, err)
	}
	return err
}

func createLock(lock string) (*os.File, error) {
	deadline := time.Now().Add(lockWait)
	for {
		// git removes empty folders under refs, hence inside the loop.
		if err := os.MkdirAll(filepath.Dir(lock), 0o777); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(lock, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, fs.ErrExist) && !errors.Is(err, fs.ErrNotExist) || time.Now().After(deadline) {
			return nil, err
		}
		if fi, err := os.Stat(lock); err == nil && time.Since(fi.ModTime()) > staleLock {
			if err := os.Remove(lock); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
			continue
		}
		time.Sleep(20 * time.Millisecond)
	}
}
