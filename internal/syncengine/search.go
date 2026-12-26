package syncengine

import (
	"errors"
	"io/fs"
	"os"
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
