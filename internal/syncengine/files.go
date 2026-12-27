package syncengine

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"time"

	"github.com/wojas/ob1/internal/vaultcrypto"
)

// Entry describes a file or folder of the vault. For a file it describes the
// version that Read returns. Hash is empty while there is none, because the file
// was not downloaded yet.
type Entry struct {
	Path   string
	Folder bool
	Size   int64
	MTime  int64
	Hash   string
}

// File is a version of a file.
type File struct {
	Path string
	Hash string // SHA-256 of Body
	Size int64
	Body []byte // see ReadIf
}

// Version is what a write would replace, as known after everything that the
// server had sent.
type Version struct {
	Path string
	Hash string // empty if the server did not tell, and it was not downloaded yet
	// Mirrored says that Read returns this version already.
	Mirrored bool
	Snapshot Snapshot
}

// Check decides whether a write may go ahead. current is nil if the file does
// not exist. It is called with a lock held, possibly more than once, and must
// not call the engine. Its error is returned from the write.
type Check func(current *Version) error

// PutResult describes a version that the server has stored.
type PutResult struct {
	Path string
	Hash string
	Size int64
	// MirrorPending says that Read does not return it yet, because writing the
	// local copy failed. The engine repairs that by itself.
	MirrorPending bool
	// Overwrote is a version of another device that this one replaced without the caller
	// knowing it. Nil in almost all cases.
	Overwrote *Overwritten
}

var (
	ErrIsFolder = errors.New("path is a folder")
	// ErrDamaged is returned by Read for a copy that something else changed. It
	// is downloaded again.
	ErrDamaged = errors.New("local copy does not match the synchronized version")
)

// ParentIsFileError is returned by Put for a path below a file.
type ParentIsFileError struct {
	Parent string
}

func (e *ParentIsFileError) Error() string {
	return fmt.Sprintf("parent path %q is a file", e.Parent)
}

// OtherNameError is returned by writes for a path that does not exist, while the
// vault has the same name in other letter case or another Unicode form. Taking
// that one could change a note that the caller has never read.
type OtherNameError struct {
	Path     string
	Existing string // the exact path in the vault
}

func (e *OtherNameError) Error() string {
	return fmt.Sprintf("%q does not exist, but %q does, which differs only in letter case or Unicode form", e.Path, e.Existing)
}

// ErrNotText is returned by Append for a file that is not valid UTF-8.
var ErrNotText = errors.New("file is not UTF-8 text")

// ContendedError means that other devices kept changing the file, so that nothing
// was written.
type ContendedError struct {
	Path string
}

func (e *ContendedError) Error() string {
	return fmt.Sprintf("other devices keep changing %q", e.Path)
}

// TooLargeError is returned by Put. Both sizes count encrypted bytes.
type TooLargeError struct {
	Size  int64
	Limit int64
}

func (e *TooLargeError) Error() string {
	return fmt.Sprintf("file has %d bytes after encryption, the server accepts %d", e.Size, e.Limit)
}

// NotReadyError means that a write was not attempted.
type NotReadyError struct {
	Reason     string
	RetryAfter time.Duration
	// AuthRejected says that this lasts until the program gets another token.
	AuthRejected bool
}

func (e *NotReadyError) Error() string {
	return "not connected to the sync server: " + e.Reason
}

// InitialSyncError means that the mirror cannot answer, because it has not had
// the contents of the vault yet.
type InitialSyncError struct {
	NotReadyError
}

func (e *InitialSyncError) Error() string {
	return "initial sync in progress: " + e.Reason
}

// CreatedFoldersError is an error of a write that has created parent folders before it
// failed. They stay.
type CreatedFoldersError struct {
	Folders []string // in the order of their creation
	Err     error
}

func (e *CreatedFoldersError) Error() string { return e.Err.Error() }

func (e *CreatedFoldersError) Unwrap() error { return e.Err }

// UnknownOutcomeError means that the connection broke during a write. The server
// may or may not have stored it. The mirror shows which after the reconnect.
type UnknownOutcomeError struct {
	Err     error
	Timeout bool
}

func (e *UnknownOutcomeError) Error() string {
	return "connection lost during the write, which may or may not be stored: " + e.Err.Error()
}

func (e *UnknownOutcomeError) Unwrap() error { return e.Err }

// NotMirroredError is returned by Read for a file that was not downloaded yet.
type NotMirroredError struct {
	Path    string
	Problem string    // why the last attempt failed; empty if there was none
	RetryAt time.Time // when the next one is
}

func (e *NotMirroredError) Error() string {
	if e.Problem != "" {
		return "file cannot be downloaded: " + e.Problem
	}
	return "file is not downloaded yet"
}

// Available returns an InitialSyncError as long as the files of the vault are not
// known. With bodies set, it also does so until all of them have been downloaded
// once, or were found to be unavailable.
func (e *Engine) Available(bodies bool) error {
	e.mu.Lock()
	missing := !e.listed || bodies && !e.complete
	downloading := e.session != nil
	broken := e.mirrorErr
	e.mu.Unlock()
	if !missing {
		return nil
	}
	if downloading && broken != nil {
		return &InitialSyncError{NotReadyError{Reason: "the mirror cannot be written: " + broken.Error(), RetryAfter: time.Minute}}
	}
	if downloading {
		return &InitialSyncError{NotReadyError{Reason: "downloading files", RetryAfter: 5 * time.Second}}
	}
	return &InitialSyncError{*e.notReady("")}
}

// Entries returns all files and folders by path.
func (e *Engine) Entries() []Entry {
	e.mu.Lock()
	out := make([]Entry, 0, len(e.state.entries))
	for _, ent := range e.state.entries {
		switch {
		case ent.remote.deleted:
		case ent.remote.folder:
			out = append(out, Entry{Path: ent.path, Folder: true, MTime: ent.remote.mtime})
		case ent.copy.hash == "":
			out = append(out, Entry{Path: ent.path, Size: ent.remote.size, MTime: ent.remote.mtime})
		default:
			out = append(out, Entry{Path: ent.path, Size: ent.copy.size, MTime: ent.copy.mtime, Hash: ent.copy.hash})
		}
	}
	e.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// Resolve returns the existing path that path refers to, which can be the same
// name in another Unicode form, or path itself.
func (e *Engine) Resolve(path string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if ent := e.state.find(path); ent != nil {
		return ent.path
	}
	return path
}

// Read returns a mirrored file. While a newer version is being downloaded it
// returns the one before. It fails with os.ErrNotExist, InitialSyncError,
// NotMirroredError, ErrDamaged or MirrorGoneError.
func (e *Engine) Read(path string) (File, error) {
	return e.ReadIf(path, func(string, int64) bool { return true })
}

// ReadIf is Read, but leaves out the body, and does not touch the mirrored file, if want
// reports false for its exact path and its size. It can be called more than once, because
// the file can change.
func (e *Engine) ReadIf(path string, want func(path string, size int64) bool) (File, error) {
	var file File
	err := e.withCopy(path, func(ent *entry, has localCopy) error {
		file = File{Path: ent.path, Hash: has.hash, Size: has.size}
		if !want(ent.path, has.size) {
			return nil
		}
		body, err := e.mirror.readUpTo(ent.path, has.side, has.size)
		if err == nil && vaultcrypto.PlaintextHash(body) != has.hash {
			err = ErrDamaged
		}
		file.Body = body
		return err
	})
	if err != nil {
		return File{}, err
	}
	return file, nil
}

// withCopy calls use for the copy of a file in the mirror. An error of use means that the
// copy is not what it should be: that is tried again, and then repaired. The errors are
// those of Read.
func (e *Engine) withCopy(path string, use func(ent *entry, has localCopy) error) error {
	for attempt := 1; ; attempt++ {
		e.mu.Lock()
		ent := e.state.find(path)
		if ent == nil || !ent.remote.isFile() {
			e.mu.Unlock()
			if err := e.Available(false); err != nil {
				return err
			}
			return os.ErrNotExist
		}
		has := ent.copy
		missing := &NotMirroredError{Path: ent.path, Problem: ent.problem, RetryAt: ent.retryAt}
		e.mu.Unlock()
		if has.hash == "" {
			return missing
		}

		if use(ent, has) == nil {
			return nil
		}
		if attempt == 3 {
			if err := e.repair(ent); err != nil {
				return err
			}
			attempt = 1
		}
		// The file may just have been replaced, with its entry about to follow.
		time.Sleep(20 * time.Millisecond)
	}
}

// repair forgets a copy that is not what it should be, so that it is downloaded
// again, and returns ErrDamaged. It returns nil if the copy turns out to be fine.
func (e *Engine) repair(ent *entry) error {
	e.mirrorMu.Lock()
	defer e.mirrorMu.Unlock()
	_, has := e.look(ent)
	if has.hash == "" {
		return ErrDamaged
	}
	info, err := e.mirror.verify(ent.path, has.side, has.hash)
	if err == nil {
		e.mu.Lock()
		if ent.copy.hash == has.hash {
			ent.copy.size = info.Size() // or ReadIf would never take it
		}
		e.mu.Unlock()
		return nil
	}
	if !has.side {
		if err := e.mirror.check(); err != nil {
			return err
		}
	}
	e.logger.Warn("mirrored file was changed or removed by something else; downloading it again", "path", ent.path, "error", err)
	e.action("read_file_mismatch", "path", ent.path, "error", err.Error())
	if !has.side {
		// If this fails, it is tried again before the file is written.
		_ = e.makeWay(ent, "")
	}
	e.forget(ent)
	return ErrDamaged
}
