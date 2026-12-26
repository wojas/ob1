package syncengine

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/wojas/ob1/internal/filelock"
	"github.com/wojas/ob1/internal/vaultcrypto"
	"github.com/wojas/ob1/internal/vaultstore"
)

// The mirror can be in a folder outside of the cache directory. The engine moves
// everything out of it that is not part of the vault, so it must never accept a
// folder that somebody uses for something else. It takes a folder only if that is
// empty, or if claimFileName says that it is the mirror already. A path is not
// enough for that: another folder can be there by now.

const claimFileName = "mirror.json"

// claim records which folder outside of the cache directory is the mirror. It is
// not part of the index, so that it survives a corrupt one.
type claim struct {
	Path    string    `json:"path"` // absolute, without symbolic links
	VaultID string    `json:"vault_id"`
	Since   time.Time `json:"since"`
	Folder  *folderID `json:"folder,omitempty"` // missing in earlier versions
}

// folderID tells a folder from another one at the same path. The device can get
// another number when it is mounted again.
type folderID struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
}

// location is the decision where the mirror is.
type location struct {
	dir     string
	visible bool // outside of the cache directory
	// claimed says that this path is known as the mirror. If not, the folder has to
	// be empty, or to be verified if moved is set.
	claimed bool
	moved   bool
	// recorded is the folder that was at a claimed path, if that is known.
	recorded *folderID
	// folder is the one that was accepted, if it is a visible one.
	folder os.FileInfo
}

// setLocation decides where the mirror is, checks that it may be there, and
// records it. It changes nothing in the folder, and nothing at all if it fails.
func (e *Engine) setLocation(index indexFile) (location, *filelock.Lock, error) {
	loc, err := e.cfg.locate()
	if err != nil {
		return location{}, nil, err
	}
	before, err := os.Lstat(loc.dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return location{}, nil, err
	}
	switch {
	case !loc.claimed:
		_, err = loc.checkContents(index)
	case loc.visible:
		loc.claimed, err = loc.checkFolder(before, index, e.cfg.MirrorMoved)
		if loc.claimed && e.cfg.MirrorMoved {
			e.logger.Warn("the mirror is where it was, so --mirror-moved is not needed; remove it, because with it, an empty folder at that place is filled again without asking", "path", loc.dir)
		}
	default:
		err = nil // nobody else puts anything in the cache directory
	}
	if err != nil {
		return location{}, nil, err
	}
	if !loc.visible {
		err := os.Remove(filepath.Join(e.cfg.Dir, claimFileName))
		if errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
		return loc, nil, err
	}

	if before == nil {
		if err := os.Mkdir(loc.dir, 0o755); err != nil {
			return location{}, nil, fmt.Errorf("create the mirror folder: %w", err)
		}
		if err := os.Chmod(loc.dir, 0o755); err != nil { // whatever the umask is
			return location{}, nil, err
		}
	}
	lock, err := filelock.Dir(loc.dir)
	if err != nil {
		return location{}, nil, fmt.Errorf("another `ob1 api` uses the mirror folder %s: %w", loc.dir, err)
	}
	loc.folder, err = os.Lstat(loc.dir)
	if err == nil && before != nil && !os.SameFile(before, loc.folder) {
		err = fmt.Errorf("something else has just replaced the mirror folder %s", loc.dir)
	}
	if err != nil {
		return location{}, nil, errors.Join(err, lock.Unlock())
	}
	if !loc.claimed {
		body, err := json.MarshalIndent(claim{Path: loc.dir, VaultID: e.cfg.Vault.VaultID, Since: time.Now().UTC(), Folder: folderIDOf(loc.folder)}, "", " ")
		if err == nil {
			err = replaceFile(filepath.Join(e.cfg.Dir, claimFileName), append(body, '\n'))
		}
		if err != nil {
			return location{}, nil, errors.Join(fmt.Errorf("record the mirror folder: %w", err), lock.Unlock())
		}
	}
	return loc, lock, nil
}

func (c *Config) locate() (location, error) {
	inside := filepath.Join(c.Dir, filesDirName)
	known, err := c.currentMirror(inside)
	if err != nil {
		return location{}, err
	}
	current := known.Path
	wanted := location{dir: inside}
	if c.MirrorDir != "" {
		wanted.visible = true
		if wanted.dir, err = c.checkMirrorDir(); err != nil {
			return location{}, err
		}
	}
	switch {
	case current == "":
		// The folder was moved out of the cache directory, or this is a first run.
		wanted.moved = c.MirrorMoved
	case sameFile(current, wanted.dir):
		wanted.claimed, wanted.recorded = true, known.Folder
	case c.MirrorMoved:
		wanted.moved = true
	default:
		flag := ""
		if wanted.visible {
			flag = "--mirror " + wanted.dir + " "
		}
		return location{}, fmt.Errorf("the mirror of this vault is in %s, not in %s. "+
			"To keep it where it is, start with the same --mirror as before (none if it is in .ob1). "+
			"To move it, move that folder to the new place (after `chmod u+w` on it, because it is read-only) and start with %s--mirror-moved. "+
			"To download everything again instead, start with the same flags while there is nothing at the new place",
			current, wanted.dir, flag)
	}
	return wanted, nil
}

// currentMirror returns where an earlier run had the mirror. The path is empty if
// there is none.
func (c *Config) currentMirror(inside string) (claim, error) {
	body, err := os.ReadFile(filepath.Join(c.Dir, claimFileName))
	if errors.Is(err, fs.ErrNotExist) {
		if entries, err := os.ReadDir(inside); err == nil && len(entries) != 0 {
			return claim{Path: inside}, nil
		}
		return claim{}, nil
	}
	if err != nil {
		return claim{}, err
	}
	var recorded claim
	if err := json.Unmarshal(body, &recorded); err != nil || !filepath.IsAbs(recorded.Path) {
		return claim{}, fmt.Errorf("%s in %s does not say where the mirror is; restore it, or move the directory away to start again", claimFileName, c.Dir)
	}
	if recorded.VaultID != c.Vault.VaultID {
		return claim{}, fmt.Errorf("%s is the mirror of another vault, and %s has its state; move both away to start again with this vault", recorded.Path, c.Dir)
	}
	return recorded, nil
}

// checkMirrorDir returns the absolute path of MirrorDir without symbolic links,
// unless the folder may not be used whatever is in it.
func (c *Config) checkMirrorDir() (string, error) {
	refuse := func(format string, args ...any) (string, error) {
		return "", fmt.Errorf("--mirror %s: %s", c.MirrorDir, fmt.Sprintf(format, args...))
	}
	dir, err := filepath.Abs(c.MirrorDir)
	if err != nil {
		return refuse("%v", err)
	}
	info, err := os.Lstat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return refuse("%v", err)
	case info.Mode()&os.ModeSymlink != 0:
		return refuse("is a symbolic link; give the folder itself")
	case !info.IsDir():
		return refuse("is not a folder")
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(dir))
	if errors.Is(err, fs.ErrNotExist) {
		return refuse("the folder around it does not exist; create %s first", filepath.Dir(dir))
	}
	if err != nil {
		return refuse("%v", err)
	}
	dir = filepath.Join(parent, filepath.Base(dir))
	if vaultstore.IsStatePath(dir) {
		return refuse("is in a .ob1 folder, which agents must not read")
	}
	for _, protected := range slices.Concat(c.Protected, []string{c.Dir}) {
		if resolved, err := filepath.EvalSymlinks(protected); err == nil {
			protected = resolved
		}
		if within(dir, protected) {
			return refuse("is the same as %s, or inside it; choose a folder outside of the vault directory", protected)
		}
		if within(protected, dir) {
			return refuse("contains %s; choose a folder outside of the vault directory", protected)
		}
	}
	return dir, nil
}

// within reports whether name is dir or below it. It compares the folders
// themselves, because one folder can have several names.
func within(name string, dir string) bool {
	for {
		if sameFile(name, dir) {
			return true
		}
		parent := filepath.Dir(name)
		if parent == name {
			return false
		}
		name = parent
	}
}

// Within is for others who have to keep folders apart. Give it absolute paths
// without symbolic links.
func Within(name string, dir string) bool { return within(name, dir) }

func sameFile(a string, b string) bool {
	if a == b {
		return true
	}
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}

// checkFolder makes sure that the folder at the path of the mirror is the mirror.
// there is nil if there is none. It reports false if the folder was accepted, but is
// not the recorded one.
func (loc location) checkFolder(there os.FileInfo, index indexFile, confirmed bool) (same bool, err error) {
	var id *folderID
	if there != nil {
		id = folderIDOf(there)
	}
	if id != nil && loc.recorded != nil && *id == *loc.recorded {
		return true, nil
	}
	files := 0
	for _, entry := range index.Entries {
		if entry.Mirror != nil && !entry.Mirror.Side {
			files++
		}
	}
	loc.moved = true
	found, err := loc.checkContents(index)
	switch {
	case err != nil:
		return false, fmt.Errorf("the folder at the place of the mirror may be another one than before. Nothing was changed in it. "+
			"If the mirror is somewhere else, for example on a disk that is not mounted, put it back and start again. "+
			"To use this folder, solve the following and start once with --mirror-moved: %w", err)
	case confirmed:
		return false, nil
	case found == 0 && files != 0:
		what := "is empty"
		if there == nil {
			what = "does not exist"
		}
		return false, fmt.Errorf("the mirror of this vault, with %d files, is not at %s any more: that folder %s. Nothing was changed. "+
			"If its disk is not mounted, mount it and start again. "+
			"To download the whole vault again into that folder, start once with --mirror-moved", files, loc.dir, what)
	case loc.recorded == nil || id == nil:
		return false, nil // of an earlier version, or not known on this system
	case id.Inode == loc.recorded.Inode:
		// Devices get new numbers, for some disks at every start of the system. With
		// nothing in the folder but the files of the mirror, there is nothing to lose.
		return false, nil
	}
	return false, fmt.Errorf("%s is another folder than the mirror that was there, but it has the same files. Nothing was changed in it. "+
		"If you restored or copied the mirror, start once with --mirror-moved to use this folder. "+
		"If not, put the mirror back and start again", loc.dir)
}

// checkContents makes sure that a folder that is not known as the mirror holds
// nothing that could belong to somebody else. After a move, that means nothing
// that is not in the index with the same contents. The result is the number of
// files that are.
func (loc location) checkContents(index indexFile) (found int, err error) {
	known := make(map[string][]string)
	folders := make(map[string]bool)
	rules := NameRules{FoldsCase: true, FoldsUnicode: true}
	if loc.moved {
		for _, entry := range index.Entries {
			if entry.Mirror != nil && !entry.Mirror.Side {
				key := rules.key(entry.Path)
				known[key] = append(known[key], entry.Mirror.Hash)
				for _, folder := range parents(key) {
					folders[folder] = true
				}
			}
		}
	}
	err = filepath.WalkDir(loc.dir, func(name string, item fs.DirEntry, err error) error {
		if err != nil || name == loc.dir {
			return err
		}
		if !loc.moved {
			return fmt.Errorf("--mirror %s: is not empty (it has %q), and nothing says that it is the mirror of this vault. "+
				"Everything that is not part of the vault is moved out of a mirror, so give a folder that is empty or does not exist. "+
				"If you moved the mirror of this vault there, add --mirror-moved", loc.dir, item.Name())
		}
		rel, err := filepath.Rel(loc.dir, name)
		if err != nil {
			return err
		}
		key := rules.key(filepath.ToSlash(rel))
		hashes := known[key]
		// A folder that the vault does not have would be removed, even if it is empty.
		if item.IsDir() && folders[key] || len(hashes) == 0 && item.Type().IsRegular() && isLitter(filepath.ToSlash(rel)) {
			return nil
		}
		if item.Type().IsRegular() && len(hashes) != 0 {
			body, err := os.ReadFile(name)
			if err != nil {
				return err
			}
			if slices.Contains(hashes, vaultcrypto.PlaintextHash(body)) {
				found++
				return nil
			}
		}
		return fmt.Errorf("%s is not the mirror of this vault as `ob1 api` left it: %q was added or changed. "+
			"Move everything out of there that does not belong to the mirror, or start with an empty folder", loc.dir, rel)
	})
	if errors.Is(err, fs.ErrNotExist) {
		return found, nil
	}
	return found, err
}
