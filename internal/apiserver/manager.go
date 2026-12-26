package apiserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/wojas/ob1/internal/filelock"
	"github.com/wojas/ob1/internal/syncengine"
	"github.com/wojas/ob1/internal/vaultcrypto"
	"github.com/wojas/ob1/internal/vaultstore"
)

var emptyHash = vaultcrypto.PlaintextHash(nil)

// Manager gives the HTTP handlers access to the mirrored vault. It adds the
// ETag rules of the API and the action log to a sync engine.
type Manager struct {
	logsDir string
	logger  *slog.Logger
	config  syncengine.Config // for changes before Start
	writes  WriteLimit
	engine  *syncengine.Engine
	lock    *filelock.Lock
	started time.Time

	journalStatus func() any
	searchTimeout time.Duration
	edits         *editor
	editWait      time.Duration

	logLimits LogLimits
	logMu     sync.Mutex
	actionLog *slog.Logger
	logFile   *logFile
}

// Options are settings of the operator. Zero values mean the defaults.
type Options struct {
	// StaleAfter is how long after the last sync the state becomes "stale".
	StaleAfter time.Duration
	Log        LogLimits
	// MirrorDir and MirrorMoved are explained in syncengine.Config. Without
	// MirrorDir the mirror is private to the API.
	MirrorDir   string
	MirrorMoved bool
	// Writes says which files may be changed.
	Writes WriteLimit
	// ScanInterval is how often the mirror is checked for foreign changes.
	ScanInterval time.Duration
}

// NewManager returns a manager for the vault that is set up in root.
func NewManager(root string, logger *slog.Logger, userToken string, vaultState vaultstore.VaultState, opts Options) *Manager {
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	cacheDir := filepath.Join(root, configDirName, cacheDirName)
	m := &Manager{
		logsDir: filepath.Join(cacheDir, logsDirName),
		logger:  logger,
		writes:  opts.Writes,

		logLimits:     opts.Log,
		searchTimeout: searchTimeout,
		edits:         newEditor(),
		editWait:      editWait,
	}
	m.config = syncengine.Config{
		Dir:        cacheDir,
		Token:      userToken,
		Vault:      vaultState,
		Logger:     logger,
		Action:     m.logAction,
		StaleAfter: opts.StaleAfter,
		AllowWrite: opts.Writes.Check,

		MirrorDir:    opts.MirrorDir,
		MirrorMoved:  opts.MirrorMoved,
		Protected:    []string{root, filepath.Join(root, configDirName)},
		ScanInterval: opts.ScanInterval,
	}
	return m
}

// SetObserver registers a function that is told about changes to the mirror, see
// syncengine.Config.Observer. Call it before Start.
func (m *Manager) SetObserver(observer func([]syncengine.Change)) {
	m.config.Observer = observer
}

// SetJournalStatus registers a function whose result becomes the "journal"
// section of GET /api/status. Call it before Start.
func (m *Manager) SetJournalStatus(status func() any) {
	m.journalStatus = status
}

// Lock makes sure that no other API uses the cache directory. Nothing else in it
// may be touched before. Close releases the lock.
func (m *Manager) Lock() error {
	if m.lock != nil {
		return nil
	}
	if err := os.MkdirAll(m.config.Dir, dirPerm); err != nil {
		return fmt.Errorf("create api cache directory: %w", err)
	}
	lock, err := filelock.File(filepath.Join(m.config.Dir, lockFileName))
	if errors.Is(err, filelock.ErrShared) {
		return errors.New("an ob1 command that must not run together with `ob1 api`, such as put or pull, is running in this directory; start the API again when it is done")
	}
	if errors.Is(err, filelock.ErrLocked) {
		return fmt.Errorf("another `ob1 api` runs in this directory; stop it first: %s is %w", m.config.Dir, err)
	}
	if err != nil {
		return fmt.Errorf("lock %s: %w", m.config.Dir, err)
	}
	m.lock = lock
	return nil
}

// KeepOut keeps an API from starting in the directory that has its .ob1 in root, until the
// returned lock is released. Others can do the same meanwhile. It does not wait: the error
// is filelock.ErrLocked if an API runs there. With readOnly, it creates nothing, so it only
// keeps the API out if one has run there before. Without .ob1, there is nothing to do. On
// systems that lock_other.go in filelock is for, it only looks whether an API runs.
func KeepOut(root string, readOnly bool) (*filelock.Lock, error) {
	config := filepath.Join(root, configDirName)
	if _, err := os.Stat(config); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	dir := filepath.Join(config, cacheDirName)
	if !readOnly {
		if err := os.MkdirAll(dir, dirPerm); err != nil {
			return nil, fmt.Errorf("create api cache directory: %w", err)
		}
	}
	return filelock.Shared(filepath.Join(dir, lockFileName), !readOnly)
}

// Start opens the mirror and synchronizes it in the background. It does not wait
// for the network: when it returns, everything that is in the mirror from an
// earlier run can be read. Close ends it; the end of ctx does not.
func (m *Manager) Start(ctx context.Context) error {
	if err := m.Lock(); err != nil {
		return err
	}
	m.started = time.Now()
	if err := m.openActionLog(); err != nil {
		return errors.Join(err, m.Close())
	}
	m.logAction("manager_start", "cache_dir", m.config.Dir)
	if _, err := findRipgrep(); err != nil {
		m.logger.Warn("searching is not possible until ripgrep is in the PATH", "error", err)
	}

	m.engine = syncengine.New(m.config)
	if err := m.engine.Start(context.WithoutCancel(ctx)); err != nil {
		m.logAction("manager_start_error", "error", err.Error())
		return errors.Join(err, m.Close())
	}
	m.logAction("manager_ready")
	return nil
}

// Close stops synchronizing, within bounded time, and gives up the lock. If that
// time was not enough, the lock stays until the process ends, because something
// can still write to the cache directory.
func (m *Manager) Close() error {
	var err error
	if m.engine != nil {
		err = m.engine.Close()
	}
	m.logAction("manager_close")
	err = errors.Join(err, m.closeActionLog())
	if errors.Is(err, syncengine.ErrStillRunning) {
		return err
	}
	return errors.Join(err, m.lock.Unlock())
}

// Status describes the synchronization. Call it after Start.
func (m *Manager) Status() syncengine.Status {
	return m.engine.Status()
}

// WriteLimit says which files the API may change.
func (m *Manager) WriteLimit() WriteLimit {
	return m.writes
}

// State returns the state of the mirror and the time of the last sync.
func (m *Manager) State() (syncengine.State, time.Time) {
	return m.engine.State()
}

// Searchable returns an error as long as a search would miss files because of
// the initial sync.
func (m *Manager) Searchable() error {
	return m.engine.Available(true)
}

// ReadFile returns a mirrored file. Its hash is the ETag that the listing shows.
// Its path can be another Unicode form of vaultPath.
func (m *Manager) ReadFile(vaultPath string) (syncengine.File, error) {
	return m.engine.Read(vaultPath)
}

// Resolve returns the exact path in the vault for a path in any Unicode form.
func (m *Manager) Resolve(vaultPath string) string {
	return m.engine.Resolve(vaultPath)
}

// isFolder reports whether the vault has a folder at a path, as far as known.
func (m *Manager) isFolder(vaultPath string) bool {
	vaultPath = m.engine.Resolve(vaultPath)
	return slices.ContainsFunc(m.engine.Entries(), func(entry syncengine.Entry) bool {
		return entry.Folder && entry.Path == vaultPath
	})
}

// Find returns everything in a folder, or in the vault if folder is empty, whose path
// matches a regular expression. An empty one matches all.
func (m *Manager) Find(folder string, pattern string, ignoreCase bool) ([]EntryDTO, error) {
	if folder != "" {
		var err error
		if folder, err = validateVaultPath(folder, false); err != nil {
			return nil, err
		}
	}
	if pattern == "" {
		return m.List(folder, true, nil)
	}
	if ignoreCase {
		pattern = "(?i)" + pattern
	}
	compiled, err := regexp.Compile(pattern)
	if err != nil {
		return nil, errHTTP(http.StatusBadRequest, "invalid regexp: "+err.Error(), `Use Go regexp syntax, and put a backslash before characters that you mean literally, such as \. and \(.`)
	}
	return m.List(folder, true, compiled)
}

// changePath checks the path of a file or folder that is to be changed. Whether that is
// allowed comes before everything else that can be wrong with a request.
func (m *Manager) changePath(raw string) (string, error) {
	vaultPath, err := validateVaultPath(raw, false)
	if err != nil {
		return "", err
	}
	return vaultPath, m.writes.Check(vaultPath)
}

// List returns the direct children of a folder, or with recursive everything below
// it whose path matches pattern. An empty prefix is the root of the vault.
func (m *Manager) List(prefix string, recursive bool, pattern *regexp.Regexp) ([]EntryDTO, error) {
	if err := m.engine.Available(false); err != nil {
		return nil, err
	}
	entries := m.engine.Entries()
	prefix = m.engine.Resolve(prefix)
	if recursive {
		out := make([]EntryDTO, 0, len(entries))
		found := prefix == ""
		for _, entry := range entries {
			if prefix != "" {
				if entry.Path == prefix {
					if !entry.Folder {
						return nil, errHTTP(http.StatusBadRequest, "path is a file", "Send the path of a folder, or GET /api/notes/"+escapePath(prefix)+" to read the file.").
							tools("", "Give the path of a folder, or use read_note to read this file.")
					}
					found = true
				}
				if !strings.HasPrefix(entry.Path, prefix+"/") {
					continue
				}
				found = true
			}
			if pattern != nil && !pattern.MatchString(entry.Path) {
				continue
			}
			out = append(out, dtoFromEntry(entry))
		}
		if !found {
			return nil, errHTTP(http.StatusNotFound, "folder does not exist", "Letter case matters in path. Leave path out and send ignore_case=true with regexp to look for the folder.").
				tools("", "Letter case matters. Leave folder out to look for it by a part of its name.")
		}
		sortDTOs(out)
		return out, nil
	}

	children := make(map[string]syncengine.Entry)
	foundFolder := prefix == ""
	for _, entry := range entries {
		if prefix != "" && entry.Path == prefix && entry.Folder {
			foundFolder = true
			continue
		}
		child, ok := directChild(prefix, entry)
		if ok {
			children[child.Path] = child
			foundFolder = true
		}
	}
	if !foundFolder {
		return nil, os.ErrNotExist
	}

	out := make([]EntryDTO, 0, len(children))
	for _, child := range children {
		out = append(out, dtoFromEntry(child))
	}
	sortDTOs(out)
	return out, nil
}

// ConditionalPut creates or updates a file. A non-empty ifMatch requires the
// file to exist in that version; createOnly requires that it does not exist.
// An empty body replaces a file that is not empty only with allowEmpty.
func (m *Manager) ConditionalPut(ctx context.Context, vaultPath string, body []byte, ifMatch string, createOnly bool, allowEmpty bool) (syncengine.PutResult, error) {
	vaultPath, err := m.changePath(vaultPath)
	if err != nil {
		return syncengine.PutResult{}, err
	}
	hasIfMatch := strings.TrimSpace(ifMatch) != ""
	m.logAction("put_start", "path", vaultPath, "bytes", len(body), "has_if_match", hasIfMatch)
	result, err := m.engine.Put(ctx, vaultPath, body, func(current *syncengine.Version) error {
		switch {
		case current == nil && hasIfMatch:
			return errHTTP(http.StatusPreconditionFailed, "If-Match was sent but the file does not exist", "The note was deleted or renamed since you read it. Call GET /api/list to look for its new path and repeat your change there. Only if you mean to create a new note at this path, retry the PUT without If-Match.").
				tools("version was given, but the note does not exist", "The note was deleted or renamed since you read it. Look for it with find_notes and repeat your change there. Use create_note only if you mean to create a new note at this path.")
		case current == nil:
			return nil
		case createOnly:
			return errHTTP(http.StatusPreconditionFailed, "If-None-Match: * was sent but the file exists", "Choose another path, or GET the file and retry the PUT with its ETag in If-Match instead of If-None-Match.").
				tools("the note exists", "Nothing was changed. Choose another path, or read_note and then use edit_note or append_to_note on the existing note.")
		case !hasIfMatch:
			return errVersionRequired()
		case !ifMatchContains(ifMatch, quoteETag(current.Hash)):
			return errStale(current, "Refetch the file, merge your intended change with the latest body, then retry with the new ETag.", "Nothing was changed. Use read_note again, make your change to the text that is there now, and give its new version. edit_note does not need a version.")
		case len(body) == 0 && !allowEmpty && current.Hash != emptyHash:
			return errHTTP(http.StatusBadRequest, "the request body is empty, but the file is not", "Nothing was changed. Most likely the command that should have made the new text failed: send the complete text as the request body. Only if you mean to empty the file, repeat the request with ?empty=true. To delete the file, use DELETE.").
				tools("text is empty, but the note is not", "Nothing was changed. Give the complete new text. To delete the note, use delete_note. These tools do not empty a note.")
		}
		return nil
	})
	cause := err
	if errors.Is(err, syncengine.ErrIsFolder) {
		err = errHTTP(http.StatusConflict, "path is a folder", "Choose a file path, or list the folder with GET before deciding where to write.").
			tools("", "Nothing was changed. Give the path of a file. find_notes with folder shows what is in the folder.")
	}
	err = keepFolders(err, cause)
	if err != nil {
		m.logger.Warn("api write failed", "path", vaultPath, "error", err)
		m.logAction("put_error", "path", vaultPath, "error", err.Error())
		return syncengine.PutResult{}, err
	}
	m.logger.Info("api write completed", "path", result.Path, "etag", result.Hash, "mirror_pending", result.MirrorPending)
	m.logAction("put_complete", "path", result.Path, "etag", result.Hash, "bytes", len(body), "mirror_pending", result.MirrorPending)
	return result, nil
}

// ConditionalDelete deletes a file, or an empty folder. The result is a version of
// another device that was deleted unseen, or nil.
func (m *Manager) ConditionalDelete(ctx context.Context, vaultPath string, ifMatch string) (*syncengine.Overwritten, error) {
	vaultPath, err := m.changePath(vaultPath)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(ifMatch) == "" {
		if m.isFolder(vaultPath) { // which has no ETag
			if err := m.deleteFolder(ctx, vaultPath); !errors.Is(err, syncengine.ErrIsFile) {
				return nil, err
			}
		}
		m.logAction("delete_rejected", "path", vaultPath, "reason", "missing_if_match")
		return nil, errHTTP(http.StatusPreconditionRequired, "If-Match is required for DELETE", "GET the file first and look at it, then retry the DELETE with the returned ETag or X-Ob1-ETag in If-Match.").
			tools("version is required to delete a file", "Nothing was deleted. Use read_note first and look at the text, then give the version that it returns.")
	}

	m.logAction("delete_start", "path", vaultPath)
	over, err := m.engine.Delete(ctx, vaultPath, func(current *syncengine.Version) error {
		if !ifMatchContains(ifMatch, quoteETag(current.Hash)) {
			return errStale(current, "Refetch the file and only retry the DELETE if you still intend to delete the current version.", "Nothing was deleted. Use read_note again, and delete the note only if that is still right for the text that is there now.")
		}
		return nil
	})
	if errors.Is(err, syncengine.ErrIsFolder) {
		err = errHTTP(http.StatusConflict, "path is a folder", "Nothing was changed. A folder has no ETag. If you mean to delete the folder, which is only possible if it is empty, send the DELETE without If-Match.").
			tools("", "Nothing was changed. A folder has no version. If you mean to delete the folder, which is only possible if it is empty, leave version out.")
	}
	if err != nil {
		m.logger.Warn("api delete failed", "path", vaultPath, "error", err)
		m.logAction("delete_error", "path", vaultPath, "error", err.Error())
		return nil, err
	}
	m.logger.Info("api delete completed", "path", vaultPath)
	m.logAction("delete_complete", "path", vaultPath)
	return over, nil
}

// deleteFolder deletes an empty folder, see syncengine.Engine.DeleteFolder.
func (m *Manager) deleteFolder(ctx context.Context, vaultPath string) error {
	m.logAction("delete_folder_start", "path", vaultPath)
	err := m.engine.DeleteFolder(ctx, vaultPath)
	var full *syncengine.FolderNotEmptyError
	if errors.As(err, &full) {
		err = httpError{
			status:  http.StatusConflict,
			message: full.Error(),
			hint:    "Nothing was changed. Only an empty folder can be deleted, and there is no recursive delete. GET /api/list?path=" + url.QueryEscape(vaultPath) + " lists what is in it. Do not delete notes just to get rid of the folder.",
			extra:   map[string]any{"entries": full.Entries},

			toolHint: "Nothing was changed. Only an empty folder can be deleted. find_notes with folder lists what is in it. Do not delete notes just to get rid of the folder.",
		}
	}
	if err != nil {
		m.logger.Warn("api folder delete failed", "path", vaultPath, "error", err)
		m.logAction("delete_folder_error", "path", vaultPath, "error", err.Error())
		return err
	}
	m.logger.Info("api folder delete completed", "path", vaultPath)
	m.logAction("delete_folder_complete", "path", vaultPath)
	return nil
}

func errVersionRequired() error {
	return errHTTP(http.StatusPreconditionRequired, "If-Match is required for existing files", "GET the file first, then retry the PUT with the returned ETag or X-Ob1-ETag in If-Match.").
		tools("version is required", "Nothing was changed. Use read_note first, and give the version that it returns.")
}

func errStale(current *syncengine.Version, hint string, toolHint string) error {
	if !current.Mirrored {
		hint += " The latest version is still being downloaded: while GET returns the ETag that was refused now, wait a few seconds and try the GET again."
		toolHint += " The latest text is still being downloaded: while read_note returns the version that was refused now, wait a few seconds and read again."
	}
	return errHTTP(http.StatusPreconditionFailed, "If-Match does not match current ETag", hint).
		tools("the note is not the version that you read", toolHint)
}

func (m *Manager) CacheFilesDir() string {
	return m.engine.FilesDir()
}

func (m *Manager) openActionLog() error {
	file, err := openLogFile(m.logsDir, m.logLimits)
	if err != nil {
		return err
	}

	m.logMu.Lock()
	m.logFile = file
	m.actionLog = slog.New(slog.NewJSONHandler(file, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	m.logMu.Unlock()

	m.logger.Info("api action log opened", "path", file.Name())
	return nil
}

func (m *Manager) closeActionLog() error {
	m.logMu.Lock()
	defer m.logMu.Unlock()
	if m.logFile == nil {
		return nil
	}
	err := m.logFile.Close()
	m.logFile = nil
	m.actionLog = nil
	return err
}

func (m *Manager) logAction(action string, args ...any) {
	m.logMu.Lock()
	defer m.logMu.Unlock()
	if m.actionLog == nil {
		return
	}
	fields := append([]any{"action", action}, args...)
	m.actionLog.Info("api_action", fields...)
}
