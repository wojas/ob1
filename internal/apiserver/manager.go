package apiserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/wojas/ob1/internal/syncengine"
	"github.com/wojas/ob1/internal/vaultstore"
)

// Manager gives the HTTP handlers access to the mirrored vault. It adds the
// ETag rules of the API and the action log to a sync engine.
type Manager struct {
	logsDir string
	logger  *slog.Logger
	config  syncengine.Config // for changes before Start
	engine  *syncengine.Engine

	logMu     sync.Mutex
	actionLog *slog.Logger
	logFile   *os.File
}

func NewManager(root string, logger *slog.Logger, userToken string, vaultState vaultstore.VaultState) *Manager {
	cacheDir := filepath.Join(root, configDirName, cacheDirName)
	m := &Manager{
		logsDir: filepath.Join(cacheDir, logsDirName),
		logger:  logger,
	}
	m.config = syncengine.Config{
		Dir:    cacheDir,
		Token:  userToken,
		Vault:  vaultState,
		Logger: logger,
		Action: m.logAction,
	}
	return m
}

// SetObserver registers a function that is told about changes to the mirror, see
// syncengine.Config.Observer. Call it before Start.
func (m *Manager) SetObserver(observer func([]syncengine.Change)) {
	m.config.Observer = observer
}

// Start opens the mirror and waits until it is up to date, except for files that
// cannot be downloaded. It fails if the first connection to the server fails.
// ctx only ends the wait; after a successful Start, Close ends everything.
func (m *Manager) Start(ctx context.Context) error {
	if err := m.openActionLog(); err != nil {
		return err
	}
	m.logAction("manager_start", "cache_dir", m.config.Dir)

	m.engine = syncengine.New(m.config)
	err := m.engine.Start(context.WithoutCancel(ctx))
	if err == nil {
		err = m.engine.WaitSynced(ctx)
	}
	if err != nil {
		m.logAction("manager_start_error", "error", err.Error())
		return errors.Join(err, m.Close())
	}
	m.logAction("manager_ready")
	return nil
}

// Close stops synchronizing, within bounded time.
func (m *Manager) Close() error {
	var err error
	if m.engine != nil {
		err = m.engine.Close()
	}
	m.logAction("manager_close")
	return errors.Join(err, m.closeActionLog())
}

// Status describes the synchronization. Call it after Start.
func (m *Manager) Status() syncengine.Status {
	return m.engine.Status()
}

// ReadFile returns a mirrored file and its ETag, which is the one the listing
// shows.
func (m *Manager) ReadFile(vaultPath string) ([]byte, string, error) {
	file, err := m.engine.Read(vaultPath)
	if err != nil {
		return nil, "", err
	}
	return file.Body, quoteETag(file.Hash), nil
}

func (m *Manager) List(prefix string, recursive bool, pattern *regexp.Regexp) ([]EntryDTO, error) {
	entries := m.engine.Entries()
	if recursive {
		out := make([]EntryDTO, 0, len(entries))
		for _, entry := range entries {
			if pattern != nil && !pattern.MatchString(entry.Path) {
				continue
			}
			out = append(out, dtoFromEntry(entry))
		}
		sortDTOs(out)
		return out, nil
	}

	prefix = m.engine.Resolve(prefix)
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
func (m *Manager) ConditionalPut(ctx context.Context, vaultPath string, body []byte, ifMatch string, createOnly bool) (syncengine.PutResult, error) {
	hasIfMatch := strings.TrimSpace(ifMatch) != ""
	m.logAction("put_start", "path", vaultPath, "bytes", len(body), "has_if_match", hasIfMatch)
	result, err := m.engine.Put(ctx, vaultPath, body, func(current *syncengine.Version) error {
		switch {
		case current == nil && hasIfMatch:
			return errHTTP(http.StatusPreconditionFailed, "If-Match was sent but the file does not exist", "The note was deleted or renamed since you read it. Call GET /api/list to look for its new path and repeat your change there. Only if you mean to create a new note at this path, retry the PUT without If-Match.")
		case current == nil:
			return nil
		case createOnly:
			return errHTTP(http.StatusPreconditionFailed, "If-None-Match: * was sent but the file exists", "Choose another path, or GET the file and retry the PUT with its ETag in If-Match instead of If-None-Match.")
		case !hasIfMatch:
			return errHTTP(http.StatusPreconditionRequired, "If-Match is required for existing files", "GET the file first, then retry the PUT with the returned ETag or X-Ob1-ETag in If-Match.")
		case !ifMatchContains(ifMatch, quoteETag(current.Hash)):
			return errStale(current, "Refetch the file, merge your intended change with the latest body, then retry with the new ETag.")
		}
		return nil
	})
	if errors.Is(err, syncengine.ErrIsFolder) {
		err = errHTTP(http.StatusConflict, "path is a folder", "Choose a file path, or list the folder with GET before deciding where to write.")
	}
	if err != nil {
		m.logger.Warn("api write failed", "path", vaultPath, "error", err)
		m.logAction("put_error", "path", vaultPath, "error", err.Error())
		return syncengine.PutResult{}, err
	}
	m.logger.Info("api write completed", "path", result.Path, "etag", result.Hash, "mirror_pending", result.MirrorPending)
	m.logAction("put_complete", "path", result.Path, "etag", result.Hash, "bytes", len(body), "mirror_pending", result.MirrorPending)
	return result, nil
}

func (m *Manager) ConditionalDelete(ctx context.Context, vaultPath string, ifMatch string) error {
	if strings.TrimSpace(ifMatch) == "" {
		m.logAction("delete_rejected", "path", vaultPath, "reason", "missing_if_match")
		return errHTTP(http.StatusPreconditionRequired, "If-Match is required for DELETE", "GET the file first, then retry the DELETE with the returned ETag or X-Ob1-ETag in If-Match.")
	}

	m.logAction("delete_start", "path", vaultPath)
	err := m.engine.Delete(ctx, vaultPath, func(current *syncengine.Version) error {
		if !ifMatchContains(ifMatch, quoteETag(current.Hash)) {
			return errStale(current, "Refetch the file and only retry the DELETE if you still intend to delete the current version.")
		}
		return nil
	})
	if errors.Is(err, syncengine.ErrIsFolder) {
		err = errHTTP(http.StatusConflict, "folder deletes are not supported", "Delete individual files instead; this API intentionally does not support folder deletion.")
	}
	if err != nil {
		m.logger.Warn("api delete failed", "path", vaultPath, "error", err)
		m.logAction("delete_error", "path", vaultPath, "error", err.Error())
		return err
	}
	m.logger.Info("api delete completed", "path", vaultPath)
	m.logAction("delete_complete", "path", vaultPath)
	return nil
}

func errStale(current *syncengine.Version, hint string) error {
	if !current.Mirrored {
		hint += " The latest version is still being downloaded: while GET returns the ETag that was refused now, wait a few seconds and try the GET again."
	}
	return errHTTP(http.StatusPreconditionFailed, "If-Match does not match current ETag", hint)
}

func (m *Manager) CacheFilesDir() string {
	return m.engine.FilesDir()
}

func (m *Manager) openActionLog() error {
	if err := os.MkdirAll(m.logsDir, dirPerm); err != nil {
		return fmt.Errorf("create api cache logs directory: %w", err)
	}

	logName := "actions-" + time.Now().UTC().Format("20060102T150405.000000000Z") + ".jsonl"
	logPath := filepath.Join(m.logsDir, logName)
	file, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, filePerm)
	if err != nil {
		return fmt.Errorf("create api action log: %w", err)
	}
	if err := file.Chmod(filePerm); err != nil {
		_ = file.Close()
		return fmt.Errorf("chmod api action log: %w", err)
	}

	m.logMu.Lock()
	m.logFile = file
	m.actionLog = slog.New(slog.NewJSONHandler(file, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	m.logMu.Unlock()

	m.logger.Info("api action log opened", "path", logPath)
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
