package syncengine

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/wojas/ob1/internal/filelock"
)

const (
	filesDirName    = "files"
	sideDirName     = "collisions"
	rejectedDirName = "rejected"
	dirPerm         = 0o700
	filePerm        = 0o600

	// folderWrite is the permission that the folders of a mirror only have while the
	// engine changes something in them.
	folderWrite = 0o200

	// locksFolders is false on Windows, where the mode of a folder has no effect.
	locksFolders = runtime.GOOS != "windows"
)

// mirror is the local copy of the file bodies. Bodies are not flushed to disk:
// the engine checks them against their hashes at startup.
//
// Its methods delete nothing that the engine did not write, except where they
// say so. What may be foreign goes through setAside.
//
// The folders below dir, and dir itself, are read-only, so that an agent that edits a
// file there gets an error at once: that needs a new file in the folder, or a rename.
// Every method that changes something makes the folders that it needs writable, and
// read-only again before it returns. After a crash in between, lockFolder does that at
// the next start and in every scan. A mode that cannot be set is not an error: the
// folder can belong to somebody else, and the change itself shows if it is possible.
type mirror struct {
	dir      string                  // of the files under their own names
	files    atomic.Pointer[os.Root] // the same; see check
	side     *os.Root                // files whose name is taken by another one, named by hash
	rejected string                  // where foreign files go
	rules    NameRules
	visible  bool // outside of the cache directory
	lock     *filelock.Lock

	// For tests.
	writeError func(size int64) error // for creating a file of a size
	rename     func(from, to string) error
}

// openMirror opens the mirror at the place that setLocation returned.
func openMirror(cacheDir string, place location, probe func(*os.Root) (NameRules, error)) (*mirror, error) {
	dir, visible := place.dir, place.visible
	m := &mirror{dir: dir, rejected: filepath.Join(cacheDir, rejectedDirName), visible: visible, rename: os.Rename}
	side := filepath.Join(cacheDir, sideDirName)
	err := os.MkdirAll(side, dirPerm)
	if err == nil && !visible {
		err = os.MkdirAll(dir, dirPerm)
	}
	var files *os.Root
	if err == nil {
		files, err = os.OpenRoot(dir)
	}
	if err != nil {
		return nil, fmt.Errorf("open mirror directory: %w", err)
	}
	m.files.Store(files)
	if visible {
		if open, err := files.Stat("."); err != nil || !os.SameFile(open, place.folder) {
			_ = files.Close()
			return nil, errors.Join(fmt.Errorf("something else has just replaced the mirror folder %s", dir), err)
		}
	}
	if m.side, err = os.OpenRoot(side); err != nil {
		_ = files.Close()
		return nil, fmt.Errorf("open mirror directory: %w", err)
	}
	lock := m.unlock(".")
	m.rules, err = probe(files)
	lock()
	if err != nil {
		_ = m.close()
		return nil, fmt.Errorf("mirror folder %s: %w", dir, err)
	}
	return m, nil
}

func (m *mirror) close() error {
	return errors.Join(m.files.Load().Close(), m.side.Close(), m.lock.Unlock())
}

// MirrorGoneError means that the folder that the engine has checked and opened is not
// at its path any more.
type MirrorGoneError struct {
	Dir    string
	Reason string
	err    error
}

func (e *MirrorGoneError) Unwrap() error { return e.err }

func (e *MirrorGoneError) Error() string {
	return fmt.Sprintf("the mirror folder %s %s; nothing is changed there. If the mirror is put back, that ends by itself, unless its disk was removed: then restart ob1", e.Dir, e.Reason)
}

// check makes sure that the folder at the path of the mirror is the one that was
// opened. Call it before anything is changed: if not, somebody else decides what
// happens to both folders. All changes are made below the opened folder, so another
// one that takes its place at any moment is never touched.
//
// Only in the cache directory, a folder that is missing is created again.
func (m *mirror) check() error {
	err := m.inPlace()
	if !m.visible && errors.Is(err, fs.ErrNotExist) {
		return m.createAgain()
	}
	return err
}

// inPlace is check without creating anything.
func (m *mirror) inPlace() error {
	root := m.files.Load()
	gone := func(format string, args ...any) error {
		return &MirrorGoneError{Dir: m.dir, Reason: fmt.Sprintf(format, args...)}
	}
	there, err := os.Lstat(m.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return &MirrorGoneError{Dir: m.dir, Reason: "does not exist any more", err: err}
	}
	if err != nil {
		return gone("cannot be found: %v", err)
	}
	open, err := root.Stat(".")
	if err != nil {
		return gone("cannot be used any more: %v", err)
	}
	if !os.SameFile(open, there) {
		return gone("was replaced by something else")
	}
	return nil
}

// createAgain replaces a missing folder in the cache directory.
func (m *mirror) createAgain() error {
	if err := os.Mkdir(m.dir, m.dirPerm()); err != nil {
		return fmt.Errorf("mirror directory: %w", err)
	}
	next, err := os.OpenRoot(m.dir)
	if err != nil {
		return fmt.Errorf("open mirror directory: %w", err)
	}
	_ = m.files.Swap(next).Close()
	return nil
}

// dirPerm returns the permissions of folders, which are set regardless of the umask.
// Others may read a mirror outside of the cache directory, as far as its own folder lets
// them in, see setFolderPerm.
func (m *mirror) dirPerm() os.FileMode {
	perm := os.FileMode(0o500)
	if m.visible {
		perm = 0o555
	}
	if !locksFolders {
		perm |= folderWrite
	}
	return perm
}

func (m *mirror) filePerm() os.FileMode {
	switch {
	case m.visible:
		return 0o444
	case runtime.GOOS == "windows":
		return filePerm // a read-only file cannot be replaced there
	}
	return 0o400
}

// setFolderPerm sets the permissions of a folder, and does nothing for anything else.
// extra is added to the usual ones.
func (m *mirror) setFolderPerm(name string, extra os.FileMode) {
	root := m.files.Load()
	info, err := root.Lstat(name)
	if err != nil || !info.IsDir() {
		return
	}
	perm := m.dirPerm()
	if name == "." && m.visible {
		// The operator can keep other users out here, for all notes.
		perm = info.Mode().Perm()&^0o222 | 0o500
	}
	if perm |= extra; info.Mode().Perm() != perm {
		_ = root.Chmod(name, perm)
	}
}

// lockFolder makes a folder read-only.
func (m *mirror) lockFolder(name string) {
	if locksFolders {
		m.setFolderPerm(name, 0)
	}
}

// unlock makes folders writable. The caller calls the result after its change.
func (m *mirror) unlock(folders ...string) (lock func()) {
	if !locksFolders {
		return func() {}
	}
	for _, folder := range folders {
		m.setFolderPerm(folder, folderWrite)
	}
	return func() {
		for _, folder := range folders {
			m.lockFolder(folder)
		}
	}
}

// makeFolders creates a folder and those around it, and unlocks it. lock is never nil.
func (m *mirror) makeFolders(dir string) (lock func(), err error) {
	root := m.files.Load()
	above, locks := ".", []func(){}
	lock = func() {
		for _, lock := range slices.Backward(locks) {
			lock()
		}
	}
	if dir != "." {
		for _, folder := range append(parents(dir), dir) {
			info, err := root.Lstat(folder)
			switch {
			case errors.Is(err, fs.ErrNotExist):
				locks = append(locks, m.unlock(above))
				if err := root.Mkdir(folder, m.dirPerm()|folderWrite); err != nil {
					return lock, err
				}
				locks = append(locks, func() { m.lockFolder(folder) })
			case err != nil:
				return lock, err
			case !info.IsDir():
				return lock, fmt.Errorf("%s is not a folder", folder)
			default:
				m.lockFolder(folder) // it could also have lost the permission to be read
			}
			above = folder
		}
	}
	locks = append(locks, m.unlock(dir))
	return lock, nil
}

// locate returns where the copy of a vault path is stored.
func (m *mirror) locate(vaultPath string, side bool) (*os.Root, string) {
	if side {
		sum := sha256.Sum256([]byte(vaultPath))
		return m.side, hex.EncodeToString(sum[:])
	}
	return m.files.Load(), vaultPath
}

func (m *mirror) read(vaultPath string, side bool) ([]byte, error) {
	root, name := m.locate(vaultPath, side)
	return root.ReadFile(name)
}

// readUpTo is read for a file that should have size bytes. Of a larger one, which
// something else has put there, it returns only one byte more than that.
func (m *mirror) readUpTo(vaultPath string, side bool, size int64) ([]byte, error) {
	root, name := m.locate(vaultPath, side)
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var body bytes.Buffer
	body.Grow(int(size) + bytes.MinRead) // so that it is not copied while it grows
	_, err = io.Copy(&body, io.LimitReader(file, size+1))
	return body.Bytes(), err
}

// stat is Lstat for a path without symbolic links in it. If a parent is not a
// folder, there is no such file.
func (m *mirror) stat(vaultPath string, side bool) (os.FileInfo, error) {
	root, name := m.locate(vaultPath, side)
	for _, parent := range parents(name) {
		info, err := root.Lstat(parent)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("%s is not a folder: %w", parent, fs.ErrNotExist)
		}
	}
	return root.Lstat(name)
}

// verify checks that the copy is a regular file with the given hash. The result
// has its size and modification time for localCopy.
func (m *mirror) verify(vaultPath string, side bool, hash string) (os.FileInfo, error) {
	info, err := m.stat(vaultPath, side)
	if err != nil {
		return nil, err
	}
	got, err := m.hash(vaultPath, side, info)
	if err != nil {
		return nil, err
	}
	if got != hash {
		return nil, fmt.Errorf("file has hash %s, index says %q", got, hash)
	}
	return info, nil
}

func (m *mirror) hash(vaultPath string, side bool, info os.FileInfo) (string, error) {
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("not a regular file: %s", info.Mode())
	}
	root, name := m.locate(vaultPath, side)
	file, err := root.Open(name)
	if err != nil {
		return "", err
	}
	defer file.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// write stores a copy atomically, in place of the file with that name. The result
// is its modification time for localCopy.
func (m *mirror) write(vaultPath string, side bool, body []byte) (modified int64, err error) {
	root, name := m.locate(vaultPath, side)
	if !side {
		lock, err := m.makeFolders(path.Dir(name))
		defer lock()
		if err != nil {
			return 0, err
		}
	}

	// In the same folder, so that no other one has to be writable.
	temp := path.Join(path.Dir(name), tempName("tmp"))
	perm := m.filePerm()
	file, err := m.create(root, temp, perm, int64(len(body)))
	if err != nil {
		return 0, err
	}
	_, err = file.Write(body)
	if err == nil && m.visible { // whatever the umask is
		err = file.Chmod(perm)
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	var info os.FileInfo
	if err == nil {
		info, err = root.Lstat(temp)
	}
	if err == nil {
		err = root.Rename(temp, name)
	}
	if err != nil {
		_ = root.Remove(temp)
		return 0, err
	}
	return info.ModTime().UnixNano(), nil
}

func (m *mirror) create(root *os.Root, name string, perm os.FileMode, size int64) (*os.File, error) {
	if m.writeError != nil {
		if err := m.writeError(size); err != nil {
			return nil, err
		}
	}
	return root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
}

// probe does everything that write needs to be able to do for a path, with a
// temporary file of the given size. It creates no folders.
func (m *mirror) probe(vaultPath string, side bool, size int64) (err error) {
	if !side {
		if err := m.check(); err != nil {
			return err
		}
	}
	root, name := m.locate(vaultPath, side)
	dir, inside := ".", true // the deepest folder that exists
	if name != "" {
		for _, part := range strings.Split(name, "/") {
			here := path.Join(dir, part)
			info, err := root.Lstat(here) // also fails for a name that is too long
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			if inside = inside && err == nil && info.IsDir(); !inside {
				continue
			}
			dir = here
			if !side {
				m.lockFolder(dir)
			}
		}
	}
	if !side {
		defer m.unlock(dir)()
	}

	temp, target := path.Join(dir, tempName("probe")), path.Join(dir, tempName("probe"))
	file, err := m.create(root, temp, filePerm, size)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = root.Remove(temp)
			_ = root.Remove(target)
		}
	}()
	block := bytes.Repeat([]byte{'.'}, 64<<10)
	for left := size; left > 0 && err == nil; left -= int64(len(block)) {
		_, err = file.Write(block[:min(left, int64(len(block)))])
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = root.Rename(temp, target)
	}
	if err == nil {
		err = root.Remove(target)
	}
	return err
}

// probeAll finds out if both directories take files at all.
func (m *mirror) probeAll() error {
	const size = 64 << 10
	if err := m.probe("", false, size); err != nil {
		return err
	}
	return m.probe("", true, size)
}

// lockFile makes a file read-only, which only matters where others can read it.
func (m *mirror) lockFile(name string) error {
	if err := m.setPerm(name, m.filePerm()); m.visible {
		return err
	}
	return nil
}

func (m *mirror) setPerm(name string, perm os.FileMode) error {
	root := m.files.Load()
	info, err := root.Lstat(name)
	if err != nil || info.Mode().Perm() == perm {
		return err
	}
	return root.Chmod(name, perm)
}

// remove deletes a file, which the caller knows to be a copy, and the folders
// that are empty after that.
func (m *mirror) remove(vaultPath string, side bool) error {
	info, err := m.stat(vaultPath, side)
	if errors.Is(err, fs.ErrNotExist) || err == nil && info.IsDir() {
		return nil
	}
	if err != nil {
		return err
	}
	root, name := m.locate(vaultPath, side)
	if side {
		err = root.Remove(name)
	} else {
		err = m.removeEntry(name)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
		if m.hasEntries(dir) || m.removeEntry(dir) != nil {
			break
		}
	}
	return nil
}

// removeEntry removes a file or an empty folder from its folder.
func (m *mirror) removeEntry(name string) error {
	defer m.unlock(path.Dir(name))()
	return m.files.Load().Remove(name)
}

// hasEntries reports whether a folder is not empty, or cannot be read.
func (m *mirror) hasEntries(dir string) bool {
	folder, err := m.files.Load().Open(dir)
	if err != nil {
		return true
	}
	defer folder.Close()
	_, err = folder.Readdirnames(1)
	return !errors.Is(err, io.EOF)
}

func (m *mirror) isFolder(vaultPath string) bool {
	info, err := m.files.Load().Lstat(vaultPath)
	return err == nil && info.IsDir()
}

// pruneSide removes the files in the side directory that keep does not want.
// Only the engine knows their names, so there is nothing foreign.
func (m *mirror) pruneSide(keep func(name string) bool) error {
	entries, err := os.ReadDir(m.side.Name())
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if keep(entry.Name()) {
			continue
		}
		if err := m.side.RemoveAll(entry.Name()); err != nil {
			return fmt.Errorf("remove untracked mirror file: %w", err)
		}
	}
	return nil
}

var ownTempFile = regexp.MustCompile(`^\.ob1-(tmp|probe)-[0-9a-f]{16}`)

// finderFile is what the macOS Finder leaves in every folder that somebody
// looks at.
const finderFile = ".DS_Store"

// isLitter reports whether an untracked file has nothing in it that anybody could
// miss.
func isLitter(name string) bool {
	name = path.Base(name)
	return name == finderFile || ownTempFile.MatchString(name)
}

// removeEmpty removes a folder if it holds nothing but folders and litter, and
// reports whether it did.
func (m *mirror) removeEmpty(folder string) bool {
	root := m.files.Load()
	var files, folders []string
	err := fs.WalkDir(root.FS(), folder, func(name string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case entry.IsDir():
			folders = append(folders, name)
		case isLitter(name):
			files = append(files, name)
		default:
			return errors.New("not empty")
		}
		return nil
	})
	if err != nil {
		return false
	}
	defer m.unlock(slices.Concat(folders, []string{path.Dir(folder)})...)()
	slices.Reverse(folders) // subfolders first
	for _, name := range append(files, folders...) {
		// Not RemoveAll: something could have been added by now.
		if root.Remove(name) != nil {
			return false
		}
	}
	return true
}

// setAside moves a file or folder that is not a copy to the directory for
// rejected files, and returns where it is now.
func (m *mirror) setAside(name string, at time.Time) (kept string, err error) {
	root := m.files.Load()
	info, err := root.Lstat(name)
	if err != nil {
		return "", err
	}
	defer m.unlock(".", path.Dir(name))()
	if info.IsDir() && info.Mode().Perm()&0o700 != 0o700 {
		if err := root.Chmod(name, info.Mode().Perm()|0o700); err != nil {
			return "", err
		}
		defer func() {
			if err != nil {
				_ = root.Chmod(name, info.Mode())
			}
		}()
	}

	target := ""
	for attempt := range 10 {
		stamp := at.Add(time.Duration(attempt)).UTC().Format("20060102T150405.000000000Z")
		target = filepath.Join(m.rejected, stamp, filepath.FromSlash(name))
		if _, err = os.Lstat(target); errors.Is(err, fs.ErrNotExist) {
			break
		}
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("no free name for %s", target)
	}
	if err := os.MkdirAll(filepath.Dir(target), dirPerm); err != nil {
		return "", err
	}

	// The first step stays below the root, so that a parent that is replaced by a
	// symbolic link at this moment cannot make it move something else.
	temp := tempName("aside")
	if err := root.Rename(name, temp); err != nil {
		return "", err
	}
	source := filepath.Join(m.dir, temp)
	err = m.rename(source, target)
	if errors.Is(err, syscall.EXDEV) {
		if err = copyAll(source, target); err == nil {
			_ = os.RemoveAll(source) // the next scan finds what remains
			return target, nil
		}
		removeTree(target)
	}
	if err != nil {
		for dir := filepath.Dir(target); dir != m.rejected && os.Remove(dir) == nil; dir = filepath.Dir(dir) {
		}
		return "", errors.Join(err, root.Rename(temp, name))
	}
	return target, nil
}

// respell gives a file or folder that is on disk under another spelling of its name the
// wanted one, in the same folder. It never replaces anything: if something else has the
// wanted name, it fails.
func (m *mirror) respell(name string, base string) error {
	root := m.files.Load()
	wanted := path.Join(path.Dir(name), base)
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if other, err := root.Lstat(wanted); err == nil && !os.SameFile(info, other) {
		return fmt.Errorf("rename %q to %q: %w", name, wanted, fs.ErrExist)
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	defer m.unlock(path.Dir(name))()
	if info.IsDir() && locksFolders {
		// macOS refuses to rename a read-only folder like this.
		m.setFolderPerm(name, folderWrite)
		defer func() {
			m.lockFolder(name)
			m.lockFolder(wanted)
		}()
	}
	if err := root.Rename(name, wanted); err != nil {
		return err
	}
	if done, err := m.rules.onDisk(root, wanted); done || err != nil {
		return err
	}
	// The filesystem took both names for the same file, and did nothing.
	return m.respellInSteps(name, wanted)
}

// respellInSteps is respell through a temporary name. If the second step does not happen,
// the next scan moves the temporary name aside, like everything that it does not know.
func (m *mirror) respellInSteps(name string, wanted string) error {
	root := m.files.Load()
	temp := path.Join(path.Dir(name), tempName("aside"))
	if err := root.Rename(name, temp); err != nil {
		return err
	}
	if _, err := root.Lstat(wanted); !errors.Is(err, fs.ErrNotExist) {
		return errors.Join(fmt.Errorf("rename %q to %q: %w", name, wanted, fs.ErrExist), err)
	}
	if err := root.Rename(temp, wanted); err != nil {
		return err
	}
	done, err := m.rules.onDisk(root, wanted)
	if err == nil && !done {
		err = fmt.Errorf("the filesystem does not keep the name %q", wanted)
	}
	return err
}

// removeTree removes what copyAll has made, in which folders can be read-only.
func removeTree(target string) {
	_ = filepath.WalkDir(target, func(name string, entry fs.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			_ = os.Chmod(name, dirPerm)
		}
		return nil
	})
	_ = os.RemoveAll(target)
}

// copyAll copies a file or a folder with everything in it to another filesystem,
// with modes and modification times. It fails if there is something that is not a
// file, folder or symbolic link, because that cannot be copied. After an error the
// source is as it was.
func copyAll(source string, target string) error {
	// Before copying anything, because a scan tries it again every time.
	err := filepath.WalkDir(source, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil // see below
		}
		if kind := entry.Type(); !kind.IsDir() && !kind.IsRegular() && kind != fs.ModeSymlink {
			return notCopied(source, name, kind)
		}
		return nil
	})
	if err != nil {
		return err
	}

	type folder struct {
		from, to string
		info     os.FileInfo
	}
	var folders []folder
	err = filepath.WalkDir(source, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		to := target + strings.TrimPrefix(name, source)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		switch {
		case entry.IsDir():
			folders = append(folders, folder{name, to, info})
			// To be able to read it now and to delete its contents after that.
			if err := os.Chmod(name, info.Mode()|0o700); err != nil {
				return err
			}
			return os.Mkdir(to, dirPerm)
		case info.Mode()&os.ModeSymlink != 0:
			link, err := os.Readlink(name)
			if err != nil {
				return err
			}
			return os.Symlink(link, to)
		case info.Mode().IsRegular():
			return copyFile(name, to, info)
		}
		return notCopied(source, name, info.Mode())
	})
	// Now, because a mode can prevent changes in a folder, and a change sets its time.
	for _, f := range slices.Backward(folders) {
		if err == nil {
			err = os.Chtimes(f.to, time.Time{}, f.info.ModTime())
		}
		if err == nil {
			err = os.Chmod(f.to, f.info.Mode())
		}
	}
	if err != nil {
		for _, f := range slices.Backward(folders) {
			_ = os.Chmod(f.from, f.info.Mode())
		}
	}
	return err
}

func notCopied(source string, name string, mode fs.FileMode) error {
	what := "it is a special file"
	if rel, err := filepath.Rel(source, name); err == nil && rel != "." {
		what = fmt.Sprintf("%q in it is a special file", filepath.ToSlash(rel))
	}
	return fmt.Errorf("%s (%s), which cannot be copied to another filesystem; it stays where it is", what, mode.Type())
}

func copyFile(source string, target string, info os.FileInfo) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, filePerm)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Chmod(info.Mode())
	}
	if err == nil {
		err = out.Sync()
	}
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Chtimes(target, time.Time{}, info.ModTime())
}
