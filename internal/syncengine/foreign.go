package syncengine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"time"
)

// The mirror belongs to the engine, but other programs can change it. Whatever
// the engine finds there and did not write itself is moved to the directory for
// rejected files. It is never uploaded and never deleted.

const (
	// maxForeign limits the changes that Status lists, not those that are counted.
	maxForeign = 20
	// foreignWindow is how long RecentForeign counts a change, and maxRecentForeign
	// how many it can count.
	foreignWindow    = 24 * time.Hour
	maxRecentForeign = 1000
)

// ForeignKind says what somebody else did to the mirror.
type ForeignKind string

const (
	ForeignChanged ForeignKind = "changed" // the file was moved aside and restored
	ForeignAdded   ForeignKind = "added"   // the file or folder was moved aside
	ForeignRemoved ForeignKind = "removed" // the file was restored
)

// ForeignChange is a change of the mirror that the engine did not make.
type ForeignChange struct {
	Path   string      `json:"path"`
	Kind   ForeignKind `json:"kind"`
	At     time.Time   `json:"at"`                // when it was found
	Size   int64       `json:"size"`              // of the file that was moved aside; 0 for anything else
	KeptAs string      `json:"kept_as,omitempty"` // where the file is now
}

// reject moves something foreign aside. The caller holds mirrorMu.
func (e *Engine) reject(name string, kind ForeignKind, at time.Time) error {
	kept, err := e.mirror.setAside(name, at)
	if err != nil {
		e.logger.Warn("cannot move aside what something else put in the mirror", "path", name, "error", err)
		e.action("reject_error", "path", name, "kind", string(kind), "error", err.Error())
		return fmt.Errorf("move aside a foreign file: %w", err)
	}
	e.logger.Warn("something else changed the mirror; moved it aside", "path", name, "kind", string(kind), "kept_as", kept)
	change := ForeignChange{Path: name, Kind: kind, At: at.UTC(), KeptAs: kept}
	if info, err := os.Lstat(kept); err == nil && info.Mode().IsRegular() {
		change.Size = info.Size()
	}
	e.noteForeign(change)
	return nil
}

func (e *Engine) noteForeign(change ForeignChange) {
	e.action("foreign_change", "path", change.Path, "kind", string(change.Kind), "kept_as", change.KeptAs)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.foreignCount++
	e.foreign = append(e.foreign, change)
	drop := max(len(e.foreign)-maxRecentForeign, 0)
	for len(e.foreign)-drop > maxForeign && time.Since(e.foreign[drop].At) >= foreignWindow {
		drop++
	}
	e.foreign = slices.Clone(e.foreign[drop:])
	e.dirty = true
}

// RecentForeign returns the number of foreign changes in the last 24 hours, at most
// maxRecentForeign.
func (e *Engine) RecentForeign() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.recentForeignLocked()
}

func (e *Engine) recentForeignLocked() int {
	n := 0
	for _, change := range e.foreign {
		if time.Since(change.At) < foreignWindow {
			n++
		}
	}
	return n
}

// makeWay moves everything foreign away from the name of ent, so that the name
// can be written to or removed. A file with the given hash is about to replace
// it; empty means that none is. The caller holds mirrorMu, and has dealt with the
// copies of other entries.
func (e *Engine) makeWay(ent *entry, hash string) error {
	root := e.mirror.files.Load()
	for _, name := range append(parents(ent.path), ent.path) {
		info, err := root.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if name != ent.path {
			if info.IsDir() {
				continue
			}
			return e.reject(name, ForeignAdded, time.Now())
		}
		if info.IsDir() {
			if e.mirror.removeEmpty(name) {
				return nil
			}
			return e.reject(name, ForeignAdded, time.Now())
		}
		_, has := e.look(ent)
		mirrored := has.hash != "" && !has.side
		// Without looking at times, because this decides what gets lost.
		if got, err := e.mirror.hash(name, false, info); err == nil && (mirrored && got == has.hash || hash != "" && got == hash) {
			return nil
		}
		kind := ForeignAdded
		if mirrored {
			kind = ForeignChanged
		}
		return e.reject(name, kind, time.Now())
	}
	return nil
}

// removeCopy removes the copy of ent from one of its two places. The caller
// holds mirrorMu.
func (e *Engine) removeCopy(ent *entry, side bool) error {
	if !side {
		if err := e.mirror.check(); err != nil {
			return err
		}
		if e.mirror.isFolder(ent.path) {
			return nil // not the copy; the next scan looks at it
		}
		if err := e.makeWay(ent, ""); err != nil {
			return err
		}
	}
	return e.mirror.remove(ent.path, side)
}

// forget drops the record of a copy that is gone, so that it is downloaded again.
func (e *Engine) forget(ent *entry) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.state.setCopy(ent, localCopy{})
	if ent.remote.isFile() {
		e.filled = false
	}
	e.settleLocked(ent.path)
	e.dirty = true
}

// adopt takes over a file that is in the mirror already and has the wanted
// contents. After a crash, that saves downloads that the index does not know of.
func (e *Engine) adopt(path string) bool {
	e.mirrorMu.Lock()
	defer e.mirrorMu.Unlock()
	return e.takeOver(path)
}

// takeOver is adopt for a caller that holds mirrorMu.
func (e *Engine) takeOver(path string) bool {
	e.mu.Lock()
	ent := e.state.entries[path]
	if ent == nil {
		e.mu.Unlock()
		return false
	}
	remote := ent.remote
	possible := ent.outdated() && remote.hash != "" && ent.copy.hash == "" && !e.state.collides(ent) && e.state.slots[ent.key] == ""
	e.mu.Unlock()
	if !possible || e.mirror.check() != nil {
		return false
	}
	info, err := e.mirror.verify(ent.path, false, remote.hash)
	if err != nil || e.mirror.lockFile(ent.path) != nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if ent.remote.hash != remote.hash {
		return false
	}
	e.state.setCopy(ent, localCopy{hash: remote.hash, size: info.Size(), mtime: ent.remote.mtime, modified: info.ModTime().UnixNano()})
	ent.clearProblem()
	e.dirty = true
	e.reportLocked(Change{Path: ent.path, Source: ent.source})
	e.action("adopt_cache_file", "path", ent.path)
	return true
}

// takeOverKey is takeOver for the file that belongs under a local name.
func (e *Engine) takeOverKey(key string) bool {
	e.mu.Lock()
	owner := ""
	if owners := e.state.files[key]; len(owners) != 0 {
		owner = owners[0]
	}
	e.mu.Unlock()
	return owner != "" && e.takeOver(owner)
}

func (e *Engine) scanLoop(ctx context.Context) {
	if e.unclean {
		if !e.waitIdle(ctx) {
			return
		}
		e.scan()
		e.unclean = false
	}
	for {
		timer := time.NewTimer(e.cfg.ScanInterval)
		select {
		case <-timer.C:
		case <-e.scanNow:
		case <-ctx.Done():
			timer.Stop()
			return
		}
		timer.Stop()
		e.scan()
	}
}

// waitIdle waits until everything that the server has is in the mirror.
func (e *Engine) waitIdle(ctx context.Context) bool {
	for {
		e.mu.Lock()
		done, changed := e.session != nil && e.idleLocked(), e.changed
		e.mu.Unlock()
		if done {
			return true
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return false
		}
	}
}

// foldersLocked returns the keys of all folders that belong in the mirror.
func (e *Engine) foldersLocked() map[string]bool {
	folders := make(map[string]bool)
	for key := range e.state.slots {
		for _, folder := range parents(key) {
			folders[folder] = true
		}
	}
	for folder := range e.state.below {
		folders[folder] = true
	}
	return folders
}

// lockFolders makes all folders of the mirror read-only. A scan does that too, but after
// a crash the first one can be a long time away. Foreign folders are left alone.
func (e *Engine) lockFolders() {
	folders := e.foldersLocked()
	_ = fs.WalkDir(e.mirror.files.Load().FS(), ".", func(name string, item fs.DirEntry, err error) error {
		switch {
		case item == nil || !item.IsDir():
		case name != "." && !folders[e.mirror.rules.key(name)]:
			return fs.SkipDir
		case err == nil:
			e.mirror.lockFolder(name)
		}
		return nil
	})
}

// scan finds what something else did to the mirror, and undoes it. It reports whether there
// was anything.
func (e *Engine) scan() bool {
	started := time.Now()
	counts, err := e.scanMirror(started)
	e.mu.Lock()
	e.lastScan, e.scanErr = started, ""
	if err != nil {
		e.scanErr = err.Error()
	}
	e.mu.Unlock()
	if err != nil {
		e.logger.Warn("cannot check the mirror completely; trying again later", "error", err)
		e.action("scan_error", "error", err.Error())
	}
	if len(counts) != 0 {
		e.logger.Warn("something else changed the mirror; restoring it", "changed", counts[ForeignChanged], "added", counts[ForeignAdded], "removed", counts[ForeignRemoved])
	}
	return len(counts) != 0
}

func (e *Engine) scanMirror(now time.Time) (map[ForeignKind]int, error) {
	e.mirrorMu.Lock()
	defer e.mirrorMu.Unlock()
	err := e.mirror.check()
	e.mirrorSeen(err)
	if err != nil {
		return nil, err
	}
	root := e.mirror.files.Load()

	// The slots only change with mirrorMu held. What does change is taken here.
	copies := make(map[string]localCopy)
	files := make(map[string]string) // the exact name of the file that belongs there
	names := make(spellings)
	e.mu.Lock()
	folders := e.foldersLocked()
	for key, owner := range e.state.slots {
		copies[key] = e.state.entries[owner].copy
		names.add(key, owner)
	}
	for key, owners := range e.state.files {
		files[key] = path.Base(owners[0])
	}
	e.mu.Unlock()

	type finding struct {
		path string
		key  string
		kind ForeignKind
	}
	var found []finding
	var misspelled []string
	var problems []error
	complete := true
	present := make(map[string]bool)
	err = fs.WalkDir(root.FS(), ".", func(name string, item fs.DirEntry, err error) error {
		if err != nil {
			complete = false
			problems = append(problems, err)
			if item != nil && item.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if name == "." {
			e.mirror.lockFolder(name)
			return nil
		}
		key := e.mirror.rules.key(name)
		has, tracked := copies[key]
		kind := ForeignAdded
		if tracked || files[key] != "" {
			kind = ForeignChanged
		}
		if item.IsDir() {
			if folders[key] {
				e.mirror.lockFolder(name)
				if names.wanted(e.mirror.rules, key, name) != "" {
					misspelled = append(misspelled, name)
				}
				return nil
			}
			if !e.mirror.removeEmpty(name) {
				present[key] = tracked
				found = append(found, finding{name, key, kind})
			}
			return fs.SkipDir
		}
		if !tracked && isLitter(name) {
			if path.Base(name) != finderFile {
				_ = e.mirror.removeEntry(name)
			}
			return nil
		}
		info, err := item.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			complete = false
			problems = append(problems, err)
			return nil
		}
		present[key] = tracked
		if tracked && info.Mode().IsRegular() {
			same := info.Size() == has.size && info.ModTime().UnixNano() == has.modified
			if !same {
				got, err := e.mirror.hash(name, false, info)
				if same = err == nil && got == has.hash; same {
					e.touched(key, info)
				}
			}
			if same {
				if err := e.mirror.lockFile(name); err != nil {
					problems = append(problems, err)
				}
				if names.wanted(e.mirror.rules, key, name) != "" {
					misspelled = append(misspelled, name)
				}
				return nil
			}
		}
		if !tracked && files[key] == path.Base(name) && info.Mode().IsRegular() && e.takeOverKey(key) {
			return nil
		}
		found = append(found, finding{name, key, kind})
		return nil
	})
	if err != nil {
		return nil, err
	}

	counts := make(map[ForeignKind]int)
	owner := func(key string) *entry {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.state.entries[e.state.slots[key]]
	}
	for _, f := range found {
		if err := e.reject(f.path, f.kind, now); err != nil {
			problems = append(problems, err)
			continue
		}
		counts[f.kind]++
		if ent := owner(f.key); ent != nil {
			e.forget(ent)
		}
	}
	for key := range copies {
		if present[key] || !complete {
			continue
		}
		ent := owner(key)
		if _, err := e.mirror.stat(ent.path, false); !errors.Is(err, fs.ErrNotExist) {
			continue // it is under another spelling of its name
		}
		counts[ForeignRemoved]++
		e.noteForeign(ForeignChange{Path: ent.path, Kind: ForeignRemoved, At: now.UTC()})
		e.forget(ent)
	}
	for _, name := range slices.Backward(misspelled) { // what is in a folder first
		wanted := names.wanted(e.mirror.rules, e.mirror.rules.key(name), name)
		if err := e.mirror.respell(name, wanted); errors.Is(err, fs.ErrNotExist) {
			continue // the next scan looks again
		} else if err != nil {
			problems = append(problems, fmt.Errorf("correct a name in the mirror: %w", err))
			continue
		}
		e.logger.Info("corrected the letter case or Unicode form of a name in the mirror", "was", name, "name", wanted)
		e.action("correct_name", "path", name, "name", wanted)
	}
	return counts, errors.Join(problems...)
}

// spellings has the names that files and folders may have on disk, by key. A file has one.
// A folder has several if the vault has it in more than one spelling.
type spellings map[string][]string

// add takes the names in the path of a file.
func (s spellings) add(key string, vaultPath string) {
	keys, paths := append(parents(key), key), append(parents(vaultPath), vaultPath)
	for i := range min(len(keys), len(paths)) {
		if name := path.Base(paths[i]); !slices.Contains(s[keys[i]], name) {
			s[keys[i]] = append(s[keys[i]], name)
		}
	}
}

// wanted returns the name that something on disk must get, or nothing if it has a right one.
func (s spellings) wanted(rules NameRules, key string, onDisk string) string {
	names := s[key]
	if len(names) == 0 || slices.ContainsFunc(names, func(name string) bool { return rules.sameName(path.Base(onDisk), name) }) {
		return ""
	}
	return slices.Min(names)
}

// touched records what a copy with unchanged contents looks like now.
func (e *Engine) touched(key string, info os.FileInfo) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if ent := e.state.entries[e.state.slots[key]]; ent != nil {
		ent.copy.size, ent.copy.modified = info.Size(), info.ModTime().UnixNano()
	}
}
