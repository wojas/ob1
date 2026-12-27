package syncengine

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// MirrorPath returns the vault path of the file that is under a name in FilesDir.
// The two differ if the filesystem ignores the letter case or Unicode form of
// names. It reports false for everything that is not the copy of a vault file.
func (e *Engine) MirrorPath(name string) (path string, ok bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	owner := e.state.slots[e.state.rules.key(name)]
	return owner, owner != ""
}

// Unsearched returns the files that are not in FilesDir under their own name.
func (e *Engine) Unsearched() (collisions []string, missing []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, ent := range e.state.entries {
		switch {
		case !ent.remote.isFile():
		case ent.copy.hash == "":
			missing = append(missing, ent.path)
		case ent.copy.side:
			collisions = append(collisions, ent.path)
		}
	}
	return collisions, missing
}

// Absent returns the files that FilesDir should have, but which something else has
// removed, as far as wanted reports true for them. They are looked for one by one,
// because until the next scan, nothing else shows that they are not there. If there
// are any, that scan begins now. It fails with MirrorGoneError.
func (e *Engine) Absent(wanted func(path string) bool) ([]string, error) {
	if err := e.mirror.inPlace(); err != nil && e.mirror.visible {
		return nil, err
	}
	var paths []string
	e.mu.Lock()
	for _, owner := range e.state.slots {
		paths = append(paths, owner)
	}
	e.mu.Unlock()
	absent := slices.DeleteFunc(paths, func(path string) bool {
		if !wanted(path) {
			return true
		}
		info, err := os.Lstat(filepath.Join(e.files, filepath.FromSlash(path)))
		return err == nil && info.Mode().IsRegular()
	})
	if len(absent) == 0 {
		return nil, nil
	}

	// The engine itself can have removed or moved some in the meantime.
	e.mirrorMu.Lock()
	defer e.mirrorMu.Unlock()
	absent = slices.DeleteFunc(absent, func(path string) bool {
		e.mu.Lock()
		owner := e.state.slots[e.state.rules.key(path)]
		e.mu.Unlock()
		info, err := e.mirror.stat(path, false)
		return owner != path || err == nil && info.Mode().IsRegular()
	})
	if len(absent) != 0 {
		select {
		case e.scanNow <- struct{}{}:
		default:
		}
	}
	return absent, nil
}

// Find returns the exact path of an existing file or folder, for any Unicode form
// of it, and whether FilesDir has it. A folder without files is not there. It
// fails with os.ErrNotExist or InitialSyncError.
func (e *Engine) Find(path string) (exact string, mirrored bool, err error) {
	if err := e.Available(false); err != nil {
		return "", false, err
	}
	e.mu.Lock()
	if ent := e.state.find(path); ent != nil {
		exact = ent.path
	} else {
		// A folder that the server has not told of by itself.
		for _, ent := range e.state.entries {
			if !ent.remote.deleted && strings.HasPrefix(ent.path, path+"/") {
				exact = path
				break
			}
		}
	}
	e.mu.Unlock()
	if exact == "" {
		return "", false, os.ErrNotExist
	}
	// Without following symbolic links, which are never the engine's.
	info, err := e.mirror.stat(exact, false)
	if errors.Is(err, fs.ErrNotExist) {
		return exact, false, nil
	}
	if err != nil {
		return "", false, err
	}
	return exact, info.IsDir() || info.Mode().IsRegular(), nil
}
