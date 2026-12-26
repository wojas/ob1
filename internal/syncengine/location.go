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
// empty, or if claimFileName says that it is the mirror already.

const claimFileName = "mirror.json"

// claim records which folder outside of the cache directory is the mirror. It is
// not part of the index, so that it survives a corrupt one.
type claim struct {
	Path    string    `json:"path"` // absolute, without symbolic links
	VaultID string    `json:"vault_id"`
	Since   time.Time `json:"since"`
}

// location is the decision where the mirror is.
type location struct {
	dir     string
	visible bool // outside of the cache directory
	// claimed says that the folder is known as the mirror. If not, it has to be
	// empty, or to be verified if moved is set.
	claimed bool
	moved   bool
}

// setLocation decides where the mirror is, checks that it may be there, and
// records it. It changes nothing in the folder.
func (e *Engine) setLocation(index indexFile) (location, *filelock.Lock, error) {
	loc, err := e.cfg.locate()
	if err != nil {
		return location{}, nil, err
	}
	if !loc.claimed {
		if err := loc.checkContents(index); err != nil {
			return location{}, nil, err
		}
	}
	if !loc.visible {
		err := os.Remove(filepath.Join(e.cfg.Dir, claimFileName))
		if errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
		return loc, nil, err
	}

	if err := os.Mkdir(loc.dir, visibleDirPerm); err == nil {
		err = os.Chmod(loc.dir, visibleDirPerm)
		if err != nil {
			return location{}, nil, err
		}
	} else if !errors.Is(err, fs.ErrExist) {
		return location{}, nil, fmt.Errorf("create the mirror folder: %w", err)
	}
	lock, err := filelock.Dir(loc.dir)
	if err != nil {
		return location{}, nil, fmt.Errorf("another `ob1 api` uses the mirror folder %s: %w", loc.dir, err)
	}
	if !loc.claimed {
		body, err := json.MarshalIndent(claim{Path: loc.dir, VaultID: e.cfg.Vault.VaultID, Since: time.Now().UTC()}, "", " ")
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
	current, err := c.currentMirror(inside)
	if err != nil {
		return location{}, err
	}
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
		wanted.claimed = true
	case c.MirrorMoved:
		wanted.moved = true
	default:
		flag := ""
		if wanted.visible {
			flag = "--mirror " + wanted.dir + " "
		}
		return location{}, fmt.Errorf("the mirror of this vault is in %s, not in %s. "+
			"To keep it where it is, start with the same --mirror as before (none if it is in .ob1). "+
			"To move it, move that folder to the new place and start with %s--mirror-moved. "+
			"To download everything again instead, start with the same flags while there is nothing at the new place",
			current, wanted.dir, flag)
	}
	return wanted, nil
}

// currentMirror returns where an earlier run had the mirror, or nothing if there
// is none.
func (c *Config) currentMirror(inside string) (string, error) {
	body, err := os.ReadFile(filepath.Join(c.Dir, claimFileName))
	if errors.Is(err, fs.ErrNotExist) {
		if entries, err := os.ReadDir(inside); err == nil && len(entries) != 0 {
			return inside, nil
		}
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var recorded claim
	if err := json.Unmarshal(body, &recorded); err != nil || !filepath.IsAbs(recorded.Path) {
		return "", fmt.Errorf("%s in %s does not say where the mirror is; restore it, or move the directory away to start again", claimFileName, c.Dir)
	}
	if recorded.VaultID != c.Vault.VaultID {
		return "", fmt.Errorf("%s is the mirror of another vault, and %s has its state; move both away to start again with this vault", recorded.Path, c.Dir)
	}
	return recorded.Path, nil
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

func sameFile(a string, b string) bool {
	if a == b {
		return true
	}
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}

// checkContents makes sure that a folder that is not known as the mirror holds
// nothing that could belong to somebody else. After a move, that means nothing
// that is not in the index with the same contents.
func (loc location) checkContents(index indexFile) error {
	known := make(map[string][]string)
	rules := NameRules{FoldsCase: true, FoldsUnicode: true}
	if loc.moved {
		for _, entry := range index.Entries {
			if entry.Mirror != nil && !entry.Mirror.Side {
				key := rules.key(entry.Path)
				known[key] = append(known[key], entry.Mirror.Hash)
			}
		}
	}
	err := filepath.WalkDir(loc.dir, func(name string, item fs.DirEntry, err error) error {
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
		hashes := known[rules.key(filepath.ToSlash(rel))]
		if item.IsDir() || len(hashes) == 0 && item.Type().IsRegular() && isLitter(filepath.ToSlash(rel)) {
			return nil
		}
		if item.Type().IsRegular() && len(hashes) != 0 {
			body, err := os.ReadFile(name)
			if err != nil {
				return err
			}
			if slices.Contains(hashes, vaultcrypto.PlaintextHash(body)) {
				return nil
			}
		}
		return fmt.Errorf("%s is not the mirror of this vault as `ob1 api` left it: %q was added or changed. "+
			"Move everything out of there that does not belong to the mirror, or start with an empty folder", loc.dir, rel)
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
