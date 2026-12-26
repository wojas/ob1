package syncengine

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

const (
	filesDirName = "files"
	sideDirName  = "collisions"
	dirPerm      = 0o700
	filePerm     = 0o600
)

// mirror is the local copy of the file bodies. Bodies are not flushed to disk:
// the engine checks them against their hashes at startup.
type mirror struct {
	files *os.Root // files under their own names
	side  *os.Root // files whose name is taken by another one, named by hash
	rules NameRules

	writeError func() error // makes write fail in tests
}

func openMirror(dir string, probe func(*os.Root) (NameRules, error)) (*mirror, error) {
	var roots [2]*os.Root
	for i, name := range []string{filesDirName, sideDirName} {
		full := filepath.Join(dir, name)
		err := os.MkdirAll(full, dirPerm)
		if err == nil {
			roots[i], err = os.OpenRoot(full)
		}
		if err != nil {
			if i == 1 {
				_ = roots[0].Close()
			}
			return nil, fmt.Errorf("open mirror directory: %w", err)
		}
	}
	m := &mirror{files: roots[0], side: roots[1]}
	rules, err := probe(m.files)
	if err != nil {
		_ = m.close()
		return nil, err
	}
	m.rules = rules
	return m, nil
}

func (m *mirror) close() error {
	return errors.Join(m.files.Close(), m.side.Close())
}

// locate returns where the copy of a vault path is stored.
func (m *mirror) locate(vaultPath string, side bool) (*os.Root, string) {
	if side {
		sum := sha256.Sum256([]byte(vaultPath))
		return m.side, hex.EncodeToString(sum[:])
	}
	return m.files, vaultPath
}

func (m *mirror) read(vaultPath string, side bool) ([]byte, error) {
	root, name := m.locate(vaultPath, side)
	return root.ReadFile(name)
}

// verify checks that the copy is a regular file with the given hash.
func (m *mirror) verify(vaultPath string, side bool, hash string) error {
	root, name := m.locate(vaultPath, side)
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("not a regular file: %s", info.Mode())
	}
	file, err := root.Open(name)
	if err != nil {
		return err
	}
	defer file.Close()

	sum := sha256.New()
	if _, err := io.Copy(sum, file); err != nil {
		return err
	}
	if got := hex.EncodeToString(sum.Sum(nil)); got != hash {
		return fmt.Errorf("file has hash %s, index says %q", got, hash)
	}
	return nil
}

// write stores a copy atomically. Whatever is in the way of a real name is
// removed: a folder with that name, or a file where a parent folder must be.
func (m *mirror) write(vaultPath string, side bool, body []byte) error {
	if m.writeError != nil {
		if err := m.writeError(); err != nil {
			return err
		}
	}
	root, name := m.locate(vaultPath, side)
	if dir := path.Dir(name); dir != "." {
		for _, parent := range parents(name) {
			info, err := root.Lstat(parent)
			if errors.Is(err, fs.ErrNotExist) {
				break
			}
			if err != nil {
				return err
			}
			if !info.IsDir() {
				if err := root.Remove(parent); err != nil {
					return err
				}
				break
			}
		}
		if err := root.MkdirAll(dir, dirPerm); err != nil {
			return err
		}
	}
	if info, err := root.Lstat(name); err == nil && info.IsDir() {
		if err := root.RemoveAll(name); err != nil {
			return err
		}
	}

	temp := tempName("tmp")
	file, err := root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, filePerm)
	if err != nil {
		return err
	}
	_, err = file.Write(body)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = root.Rename(temp, name)
	}
	if err != nil {
		_ = root.Remove(temp)
	}
	return err
}

// remove deletes a copy, and the folders that are empty after that.
func (m *mirror) remove(vaultPath string, side bool) error {
	root, name := m.locate(vaultPath, side)
	if info, err := root.Lstat(name); err == nil && info.IsDir() {
		return nil // not the copy; it is replaced or pruned with the folder
	}
	err := root.Remove(name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		return err
	}
	for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
		if root.Remove(dir) != nil {
			break
		}
	}
	return nil
}

func (m *mirror) isFolder(vaultPath string) bool {
	info, err := m.files.Lstat(vaultPath)
	return err == nil && info.IsDir()
}

// prune removes everything that keep does not want, and empty folders. keep
// gets the key of a real name, or the name of a file in the side directory.
func (m *mirror) prune(keep func(name string, side bool) bool) (removed []string, err error) {
	for _, root := range []*os.Root{m.files, m.side} {
		var folders []string
		err := filepath.WalkDir(root.Name(), func(full string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root.Name(), full)
			if err != nil {
				return err
			}
			name := filepath.ToSlash(rel)
			if entry.IsDir() {
				if name != "." {
					folders = append(folders, name)
				}
				return nil
			}
			key := name
			if root == m.files {
				key = m.rules.key(name)
			}
			if keep(key, root == m.side) {
				return nil
			}
			if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("remove untracked mirror file %s: %w", name, err)
			}
			removed = append(removed, name)
			return nil
		})
		if err != nil {
			return removed, err
		}
		// Subfolders first.
		sort.Slice(folders, func(i, j int) bool {
			return strings.Count(folders[i], "/") > strings.Count(folders[j], "/")
		})
		for _, folder := range folders {
			_ = root.Remove(folder) // fails if it is not empty
		}
	}
	return removed, nil
}
