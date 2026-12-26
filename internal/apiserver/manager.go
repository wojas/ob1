package apiserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wojas/ob1/internal/remotelist"
	"github.com/wojas/ob1/internal/vaultstore"
)

const (
	defaultPollInterval    = 5 * time.Minute
	defaultRetryMin        = 2 * time.Second
	defaultRetryMax        = 1 * time.Minute
	defaultWatchStableTime = 5 * time.Minute
)

type Manager struct {
	rootDir    string
	cacheDir   string
	filesDir   string
	logsDir    string
	logger     *slog.Logger
	actionLog  *slog.Logger
	logFile    *os.File
	userToken  string
	vaultState vaultstore.VaultState

	opMu  sync.Mutex
	mu    sync.RWMutex
	logMu sync.Mutex
	wg    sync.WaitGroup

	filesRoot *os.Root
	entries   map[string]remotelist.Entry
	version   int64
	closed    bool
	cancel    context.CancelFunc

	pollInterval    time.Duration
	retryMin        time.Duration
	retryMax        time.Duration
	watchStableTime time.Duration
}

type snapshotSummary struct {
	filesWritten int
	filesRemoved int
}

func NewManager(root string, logger *slog.Logger, userToken string, vaultState vaultstore.VaultState) *Manager {
	cacheDir := filepath.Join(root, configDirName, cacheDirName)
	return &Manager{
		rootDir:    root,
		cacheDir:   cacheDir,
		filesDir:   filepath.Join(cacheDir, filesDirName),
		logsDir:    filepath.Join(cacheDir, logsDirName),
		logger:     logger,
		userToken:  userToken,
		vaultState: vaultState,
		entries:    make(map[string]remotelist.Entry),

		pollInterval:    defaultPollInterval,
		retryMin:        defaultRetryMin,
		retryMax:        defaultRetryMax,
		watchStableTime: defaultWatchStableTime,
	}
}

func (m *Manager) Start(ctx context.Context) error {
	runCtx, cancel := context.WithCancel(ctx)
	m.mu.Lock()
	m.cancel = cancel
	m.mu.Unlock()

	if err := m.openActionLog(); err != nil {
		cancel()
		return err
	}
	m.logAction("manager_start", "cache_dir", m.cacheDir)

	if err := os.MkdirAll(m.filesDir, dirPerm); err != nil {
		m.logAction("manager_start_error", "step", "create_files_dir", "error", err.Error())
		cancel()
		_ = m.closeActionLog()
		return fmt.Errorf("create api cache files directory: %w", err)
	}
	root, err := os.OpenRoot(m.filesDir)
	if err != nil {
		m.logAction("manager_start_error", "step", "open_files_root", "error", err.Error())
		cancel()
		_ = m.closeActionLog()
		return fmt.Errorf("open api cache root: %w", err)
	}
	m.filesRoot = root

	if err := m.loadIndex(); err != nil {
		m.logAction("manager_start_error", "step", "load_index", "error", err.Error())
		cancel()
		_ = root.Close()
		_ = m.closeActionLog()
		return err
	}
	if err := m.pruneUntrackedCacheFiles(); err != nil {
		m.logAction("manager_start_error", "step", "prune_untracked_cache_files", "error", err.Error())
		cancel()
		_ = root.Close()
		_ = m.closeActionLog()
		return err
	}
	if err := m.RefreshFull(runCtx); err != nil {
		m.logAction("manager_start_error", "step", "initial_refresh", "error", err.Error())
		cancel()
		_ = root.Close()
		_ = m.closeActionLog()
		return err
	}

	m.logAction("manager_ready")
	m.wg.Add(2)
	go func() {
		defer m.wg.Done()
		m.watchLoop(runCtx)
	}()
	go func() {
		defer m.wg.Done()
		m.pollLoop(runCtx)
	}()
	return nil
}

func (m *Manager) Close() error {
	m.mu.Lock()
	m.closed = true
	cancel := m.cancel
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	m.wg.Wait()
	m.logAction("manager_close")

	m.mu.Lock()
	root := m.filesRoot
	m.filesRoot = nil
	m.mu.Unlock()

	var err error
	if root != nil {
		err = root.Close()
	}
	if closeErr := m.closeActionLog(); err == nil {
		err = closeErr
	}
	return err
}

func (m *Manager) Refresh(ctx context.Context) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	baseline := m.snapshotForRemote()
	m.logger.Info("api sync starting", "mode", "incremental", "from_version", baseline.Version, "known_entries", len(baseline.Entries))
	m.logAction("refresh_start", "mode", "incremental", "baseline_version", baseline.Version, "baseline_entries", len(baseline.Entries))
	next, err := remotelist.SyncEntries(ctx, m.logger, m.userToken, m.vaultState, &baseline, true)
	if err != nil {
		m.logger.Warn("api sync failed", "mode", "incremental", "from_version", baseline.Version, "error", err)
		m.logAction("refresh_error", "error", err.Error())
		return err
	}
	m.logAction("refresh_snapshot", "version", next.Version, "entries", len(next.Entries))
	summary, err := m.applySnapshot(ctx, next, nil)
	if err != nil {
		m.logger.Warn("api sync apply failed", "mode", "incremental", "from_version", baseline.Version, "to_version", next.Version, "error", err)
		m.logAction("refresh_apply_error", "version", next.Version, "error", err.Error())
		return err
	}
	m.logger.Info("api sync completed", "mode", "incremental", "from_version", baseline.Version, "to_version", next.Version, "entries", len(next.Entries), "files_changed", summary.filesWritten, "files_removed", summary.filesRemoved)
	m.logAction("refresh_complete", "version", next.Version, "entries", len(next.Entries))
	return nil
}

func (m *Manager) RefreshFull(ctx context.Context) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	baseline := m.snapshotForRemote()
	m.logger.Info("api sync starting", "mode", "full", "from_version", baseline.Version, "known_entries", len(baseline.Entries))
	m.logAction("refresh_start", "mode", "full", "baseline_version", baseline.Version, "baseline_entries", len(baseline.Entries))
	next, err := remotelist.SyncEntries(ctx, m.logger, m.userToken, m.vaultState, nil, false)
	if err != nil {
		m.logger.Warn("api sync failed", "mode", "full", "from_version", baseline.Version, "error", err)
		m.logAction("refresh_error", "mode", "full", "error", err.Error())
		return err
	}
	m.logAction("refresh_snapshot", "mode", "full", "version", next.Version, "entries", len(next.Entries))
	summary, err := m.applySnapshot(ctx, next, nil)
	if err != nil {
		m.logger.Warn("api sync apply failed", "mode", "full", "from_version", baseline.Version, "to_version", next.Version, "error", err)
		m.logAction("refresh_apply_error", "mode", "full", "version", next.Version, "error", err.Error())
		return err
	}
	m.logger.Info("api sync completed", "mode", "full", "from_version", baseline.Version, "to_version", next.Version, "entries", len(next.Entries), "files_changed", summary.filesWritten, "files_removed", summary.filesRemoved)
	m.logAction("refresh_complete", "mode", "full", "version", next.Version, "entries", len(next.Entries))
	return nil
}

// ReadFile returns a mirrored file and its ETag. The body always matches the
// hash in the index, so its ETag is the one the listing shows.
func (m *Manager) ReadFile(vaultPath string) ([]byte, string, remotelist.Entry, error) {
	for attempt := 0; ; attempt++ {
		body, etag, entry, err := m.readFileOnce(vaultPath)
		if !errors.Is(err, errMirrorMismatch) || attempt == 2 {
			return body, etag, entry, err
		}
		// The file may just have been replaced, with its entry about to follow.
		time.Sleep(20 * time.Millisecond)
	}
}

func (m *Manager) readFileOnce(vaultPath string) ([]byte, string, remotelist.Entry, error) {
	m.mu.RLock()
	entry, ok := m.entries[vaultPath]
	root := m.filesRoot
	m.mu.RUnlock()
	if !ok {
		return nil, "", remotelist.Entry{}, os.ErrNotExist
	}
	if entry.Folder {
		return nil, "", entry, os.ErrNotExist
	}

	body, err := root.ReadFile(vaultPath)
	if err != nil {
		return nil, "", remotelist.Entry{}, err
	}
	hash := plaintextHash(body)
	if entry.Hash != "" && entry.Hash != hash {
		m.logAction("read_file_mismatch", "path", vaultPath, "index_hash", entry.Hash, "file_hash", hash)
		return nil, "", remotelist.Entry{}, errMirrorMismatch
	}
	return body, quoteETag(hash), entry, nil
}

func (m *Manager) List(prefix string, recursive bool, pattern *regexp.Regexp) ([]EntryDTO, error) {
	m.mu.RLock()
	entries := make([]remotelist.Entry, 0, len(m.entries))
	for _, entry := range m.entries {
		entries = append(entries, entry)
	}
	m.mu.RUnlock()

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

	children := make(map[string]remotelist.Entry)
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
func (m *Manager) ConditionalPut(ctx context.Context, vaultPath string, body []byte, ifMatch string, createOnly bool) (string, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.logAction("put_start", "path", vaultPath, "bytes", len(body), "has_if_match", strings.TrimSpace(ifMatch) != "")
	m.logger.Info("api upstream write starting", "path", vaultPath, "bytes", len(body), "has_if_match", strings.TrimSpace(ifMatch) != "")
	baseline, err := m.freshSnapshot(ctx)
	if err != nil {
		m.logger.Warn("api upstream write failed", "path", vaultPath, "step", "fresh_snapshot", "error", err)
		m.logAction("put_error", "path", vaultPath, "step", "fresh_snapshot", "error", err.Error())
		return "", err
	}
	entriesByPath := entriesByPath(baseline.Entries)
	existing, exists := entriesByPath[vaultPath]
	if exists && existing.Folder {
		m.logAction("put_rejected", "path", vaultPath, "reason", "path_is_folder")
		return "", errHTTP(http.StatusConflict, "path is a folder", "Choose a file path, or list the folder with GET before deciding where to write.")
	}
	if parent, conflict := parentFileConflict(entriesByPath, vaultPath); conflict {
		m.logAction("put_rejected", "path", vaultPath, "reason", "parent_is_file", "parent", parent)
		return "", errHTTP(http.StatusConflict, fmt.Sprintf("parent path %q is a file", parent), "Choose a different path; files cannot contain child paths.")
	}
	if !exists && strings.TrimSpace(ifMatch) != "" {
		m.logAction("put_rejected", "path", vaultPath, "reason", "if_match_on_missing_file")
		return "", errHTTP(http.StatusPreconditionFailed, "If-Match was sent but the file does not exist", "The note was deleted or renamed since you read it. Call GET /api/list to look for its new path and repeat your change there. Only if you mean to create a new note at this path, retry the PUT without If-Match.")
	}
	if exists && createOnly {
		m.logAction("put_rejected", "path", vaultPath, "reason", "create_only_file_exists")
		return "", errHTTP(http.StatusPreconditionFailed, "If-None-Match: * was sent but the file exists", "Choose another path, or GET the file and retry the PUT with its ETag in If-Match instead of If-None-Match.")
	}
	if exists {
		if strings.TrimSpace(ifMatch) == "" {
			m.logAction("put_rejected", "path", vaultPath, "reason", "missing_if_match")
			return "", errHTTP(http.StatusPreconditionRequired, "If-Match is required for existing files", "GET the file first, then retry the PUT with the returned ETag or X-Ob1-ETag in If-Match.")
		}
		if !ifMatchContains(ifMatch, quoteETag(existing.Hash)) {
			m.logAction("put_rejected", "path", vaultPath, "reason", "etag_mismatch")
			return "", errHTTP(http.StatusPreconditionFailed, "If-Match does not match current ETag", "Refetch the file, merge your intended change with the latest body, then retry with the new ETag.")
		}
	}

	now := time.Now().UTC().UnixMilli()
	next, err := remotelist.PutFiles(ctx, m.logger, m.userToken, m.vaultState, []remotelist.Upload{{
		Path:  vaultPath,
		Body:  body,
		MTime: now,
	}}, &baseline, true)
	if err != nil {
		m.logger.Warn("api upstream write failed", "path", vaultPath, "step", "remote_put", "error", err)
		m.logAction("put_error", "path", vaultPath, "step", "remote_put", "error", err.Error())
		return "", err
	}

	etag := quoteETag(plaintextHash(body))
	summary, err := m.applySnapshot(ctx, next, map[string][]byte{vaultPath: body})
	if err != nil {
		m.logger.Warn("api upstream write failed", "path", vaultPath, "step", "apply_snapshot", "error", err)
		m.logAction("put_error", "path", vaultPath, "step", "apply_snapshot", "error", err.Error())
		return "", err
	}
	m.logger.Info("api upstream write completed", "path", vaultPath, "etag", unquoteETag(etag), "version", next.Version, "files_changed", summary.filesWritten, "files_removed", summary.filesRemoved)
	m.logAction("put_complete", "path", vaultPath, "etag", unquoteETag(etag), "bytes", len(body))
	return etag, nil
}

func (m *Manager) ConditionalDelete(ctx context.Context, vaultPath string, ifMatch string) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	if strings.TrimSpace(ifMatch) == "" {
		m.logAction("delete_rejected", "path", vaultPath, "reason", "missing_if_match")
		return errHTTP(http.StatusPreconditionRequired, "If-Match is required for DELETE", "GET the file first, then retry the DELETE with the returned ETag or X-Ob1-ETag in If-Match.")
	}

	m.logAction("delete_start", "path", vaultPath)
	m.logger.Info("api upstream delete starting", "path", vaultPath)
	baseline, err := m.freshSnapshot(ctx)
	if err != nil {
		m.logger.Warn("api upstream delete failed", "path", vaultPath, "step", "fresh_snapshot", "error", err)
		m.logAction("delete_error", "path", vaultPath, "step", "fresh_snapshot", "error", err.Error())
		return err
	}
	entriesByPath := entriesByPath(baseline.Entries)
	existing, exists := entriesByPath[vaultPath]
	if !exists {
		m.logAction("delete_rejected", "path", vaultPath, "reason", "not_found")
		return os.ErrNotExist
	}
	if existing.Folder {
		m.logAction("delete_rejected", "path", vaultPath, "reason", "path_is_folder")
		return errHTTP(http.StatusConflict, "folder deletes are not supported", "Delete individual files instead; this API intentionally does not support folder deletion.")
	}
	if !ifMatchContains(ifMatch, quoteETag(existing.Hash)) {
		m.logAction("delete_rejected", "path", vaultPath, "reason", "etag_mismatch")
		return errHTTP(http.StatusPreconditionFailed, "If-Match does not match current ETag", "Refetch the file and only retry the DELETE if you still intend to delete the current version.")
	}

	next, err := remotelist.RemoveFiles(ctx, m.logger, m.userToken, m.vaultState, []string{vaultPath}, baseline)
	if err != nil {
		m.logger.Warn("api upstream delete failed", "path", vaultPath, "step", "remote_delete", "error", err)
		m.logAction("delete_error", "path", vaultPath, "step", "remote_delete", "error", err.Error())
		return err
	}
	summary, err := m.applySnapshot(ctx, next, nil)
	if err != nil {
		m.logger.Warn("api upstream delete failed", "path", vaultPath, "step", "apply_snapshot", "error", err)
		m.logAction("delete_error", "path", vaultPath, "step", "apply_snapshot", "error", err.Error())
		return err
	}
	m.logger.Info("api upstream delete completed", "path", vaultPath, "version", next.Version, "files_changed", summary.filesWritten, "files_removed", summary.filesRemoved)
	m.logAction("delete_complete", "path", vaultPath)
	return nil
}

func (m *Manager) CacheFilesDir() string {
	return m.filesDir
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

func (m *Manager) loadIndex() error {
	indexPath := filepath.Join(m.cacheDir, "index.json")
	body, err := os.ReadFile(indexPath)
	if errors.Is(err, os.ErrNotExist) {
		m.logAction("load_index_skipped", "reason", "not_found")
		return nil
	}
	if err != nil {
		return fmt.Errorf("read api cache index: %w", err)
	}

	var state remotelist.CacheState
	if err := json.Unmarshal(body, &state); err != nil {
		// The index only repeats what the server knows. Keep it for diagnosis
		// and start from an empty mirror.
		asidePath := indexPath + ".corrupt-" + time.Now().UTC().Format("20060102T150405.000000000Z")
		if renameErr := os.Rename(indexPath, asidePath); renameErr != nil {
			return fmt.Errorf("set aside corrupt api cache index (%w): %w", err, renameErr)
		}
		m.logger.Warn("api cache index is corrupt; downloading the vault again", "kept_as", asidePath, "error", err)
		m.logAction("load_index_corrupt", "kept_as", asidePath, "error", err.Error())
		return nil
	}

	safe := m.safeEntries(state.Entries)
	loaded := make(map[string]remotelist.Entry, len(safe))
	missingFiles := 0
	invalidFiles := 0
	for _, entry := range safe {
		if entry.Folder {
			loaded[entry.Path] = entry
			continue
		}
		// A dropped entry makes the full sync that follows download the file.
		err := m.verifyCacheFile(entry)
		switch {
		case errors.Is(err, os.ErrNotExist):
			missingFiles++
			m.logAction("load_index_missing_file", "path", entry.Path)
		case err != nil:
			invalidFiles++
			m.logger.Warn("mirrored file does not match the index; downloading it again", "path", entry.Path, "error", err)
			m.logAction("load_index_invalid_file", "path", entry.Path, "error", err.Error())
		default:
			loaded[entry.Path] = entry
		}
	}

	m.mu.Lock()
	m.entries = loaded
	m.version = state.Version
	m.mu.Unlock()

	m.logAction("load_index_complete", "version", state.Version, "entries", len(loaded), "missing_files", missingFiles, "invalid_files", invalidFiles)
	return nil
}

// verifyCacheFile checks that the mirrored file is the version in entry.
func (m *Manager) verifyCacheFile(entry remotelist.Entry) error {
	info, err := m.filesRoot.Lstat(entry.Path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("not a regular file: %s", info.Mode())
	}
	file, err := m.filesRoot.Open(entry.Path)
	if err != nil {
		return err
	}
	defer file.Close()

	sum := sha256.New()
	if _, err := io.Copy(sum, file); err != nil {
		return err
	}
	if hash := hex.EncodeToString(sum.Sum(nil)); hash != entry.Hash {
		return fmt.Errorf("file has hash %s, index says %q", hash, entry.Hash)
	}
	return nil
}

func (m *Manager) pruneUntrackedCacheFiles() error {
	m.mu.RLock()
	valid := make(map[string]struct{}, len(m.entries))
	for path, entry := range m.entries {
		if !entry.Folder {
			valid[path] = struct{}{}
		}
	}
	m.mu.RUnlock()

	removed := 0
	if err := filepath.WalkDir(m.filesDir, func(filePath string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(m.filesDir, filePath)
		if err != nil {
			return err
		}
		vaultPath := filepath.ToSlash(rel)
		if _, ok := valid[vaultPath]; ok {
			return nil
		}
		if err := os.Remove(filePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove untracked cache file %s: %w", vaultPath, err)
		}
		removed++
		m.logAction("prune_untracked_cache_file", "path", vaultPath)
		return nil
	}); err != nil {
		return err
	}

	m.logAction("prune_untracked_cache_files_complete", "valid_files", len(valid), "removed", removed)
	return nil
}

func (m *Manager) pollLoop(ctx context.Context) {
	interval := durationOrDefault(m.pollInterval, defaultPollInterval)
	attempt := 0
	m.logAction("poll_loop_start", "interval", interval.String())
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			m.logAction("poll_loop_stop", "reason", "context_done")
			return
		case <-timer.C:
			nextDelay := interval
			if err := m.Refresh(ctx); err != nil {
				if ctx.Err() != nil {
					m.logAction("poll_loop_stop", "reason", "context_done_after_refresh_error")
					return
				}
				attempt++
				m.logger.Warn("api cache refresh failed", "error", err)
				nextDelay = retryDelay(attempt, m.retryMin, m.retryMax)
				m.logAction("poll_refresh_error", "attempt", attempt, "retry_in", nextDelay.String(), "error", err.Error())
			} else {
				if attempt != 0 {
					m.logAction("poll_refresh_recovered", "previous_attempts", attempt)
				}
				attempt = 0
			}
			resetTimer(timer, nextDelay)
		}
	}
}

func (m *Manager) watchLoop(ctx context.Context) {
	attempt := 0
	m.logAction("watch_loop_start")
	for ctx.Err() == nil {
		baseline := m.snapshotForRemote()
		m.logAction("watch_connect", "baseline_version", baseline.Version, "baseline_entries", len(baseline.Entries), "attempt", attempt+1)
		started := time.Now()
		err := remotelist.WatchEntries(ctx, m.logger, m.userToken, m.vaultState, &baseline, func(next remotelist.CacheState) error {
			m.opMu.Lock()
			defer m.opMu.Unlock()
			previous := m.snapshotForRemote()
			versionStatus := "advanced"
			if next.Version == previous.Version {
				versionStatus = "unchanged"
			}
			m.logAction("watch_snapshot", "from_version", previous.Version, "to_version", next.Version, "version_status", versionStatus, "entries", len(next.Entries))
			summary, err := m.applySnapshot(ctx, next, nil)
			if err != nil {
				return err
			}
			if next.Version != previous.Version || summary.filesWritten != 0 || summary.filesRemoved != 0 || len(next.Entries) != len(previous.Entries) {
				m.logger.Info("api sync updated from watcher", "from_version", previous.Version, "to_version", next.Version, "version_status", versionStatus, "entries", len(next.Entries), "files_changed", summary.filesWritten, "files_removed", summary.filesRemoved)
			} else {
				m.logger.Debug("api watcher snapshot unchanged", "version", next.Version, "entries", len(next.Entries))
			}
			return nil
		})
		if ctx.Err() != nil {
			m.logAction("watch_loop_stop", "reason", "context_done")
			return
		}
		watchDuration := time.Since(started)
		if watchDuration >= durationOrDefault(m.watchStableTime, defaultWatchStableTime) {
			attempt = 0
		}
		attempt++
		delay := retryDelay(attempt, m.retryMin, m.retryMax)
		if isQuietWatcherStop(err, watchDuration, m.watchStableTime) {
			m.logger.Debug("api websocket watcher reconnecting", "error", err, "retry_in", delay, "watch_duration", watchDuration)
		} else {
			m.logger.Warn("api websocket watcher stopped", "error", err, "retry_in", delay, "watch_duration", watchDuration)
		}
		m.logAction("watch_stopped", "attempt", attempt, "retry_in", delay.String(), "error", errString(err))
		select {
		case <-ctx.Done():
			m.logAction("watch_loop_stop", "reason", "context_done_during_retry")
			return
		case <-time.After(delay):
		}
	}
}

func (m *Manager) freshSnapshot(ctx context.Context) (remotelist.CacheState, error) {
	baseline := m.snapshotForRemote()
	m.logAction("fresh_snapshot_start", "baseline_version", baseline.Version, "baseline_entries", len(baseline.Entries))
	next, err := remotelist.SyncEntries(ctx, m.logger, m.userToken, m.vaultState, &baseline, true)
	if err != nil {
		m.logAction("fresh_snapshot_error", "error", err.Error())
		return remotelist.CacheState{}, err
	}
	summary, err := m.applySnapshot(ctx, next, nil)
	if err != nil {
		m.logAction("fresh_snapshot_apply_error", "version", next.Version, "entries", len(next.Entries), "error", err.Error())
		return remotelist.CacheState{}, err
	}
	m.logger.Info("api sync refreshed before mutation", "from_version", baseline.Version, "to_version", next.Version, "entries", len(next.Entries), "files_changed", summary.filesWritten, "files_removed", summary.filesRemoved)
	m.logAction("fresh_snapshot_complete", "version", next.Version, "entries", len(next.Entries))
	return next, nil
}

func (m *Manager) snapshotForRemote() remotelist.CacheState {
	m.mu.RLock()
	defer m.mu.RUnlock()
	entries := make([]remotelist.Entry, 0, len(m.entries))
	for _, entry := range m.entries {
		entries = append(entries, entry)
	}
	return remotelist.CacheState{
		Version: m.version,
		Entries: entries,
		SavedAt: time.Now().UTC(),
	}
}

func (m *Manager) applySnapshot(ctx context.Context, next remotelist.CacheState, preloaded map[string][]byte) (snapshotSummary, error) {
	m.mu.RLock()
	previous := make(map[string]remotelist.Entry, len(m.entries))
	for path, entry := range m.entries {
		previous[path] = entry
	}
	m.mu.RUnlock()

	next.Entries = m.safeEntries(next.Entries)
	nextByPath := entriesByPath(next.Entries)
	m.logAction("apply_snapshot_start", "version", next.Version, "previous_entries", len(previous), "next_entries", len(nextByPath), "preloaded", len(preloaded))
	pathsToFetch := make([]string, 0)
	for path, entry := range nextByPath {
		if entry.Folder {
			continue
		}
		if _, ok := preloaded[path]; ok {
			continue
		}
		old, existed := previous[path]
		if !existed || old.Hash != entry.Hash {
			pathsToFetch = append(pathsToFetch, path)
		}
	}
	sort.Strings(pathsToFetch)

	fetchedFiles := 0
	if len(pathsToFetch) != 0 {
		m.logAction("fetch_changed_files_start", "count", len(pathsToFetch))
		_, err := remotelist.ReadFilesStreaming(ctx, m.logger, m.userToken, m.vaultState, pathsToFetch, &next, true, func(file remotelist.File, pulled int, total int) error {
			if err := m.writeCacheFile(file.Entry.Path, file.Body); err != nil {
				m.logAction("write_cache_file_error", "path", file.Entry.Path, "bytes", len(file.Body), "error", err.Error())
				return err
			}
			// The entry follows its file at once: an entry left behind by a
			// later failure would name another version than the file holds.
			m.setEntry(file.Entry)
			nextByPath[file.Entry.Path] = file.Entry
			fetchedFiles = pulled
			if pulled == 1 || pulled == total || pulled%100 == 0 {
				m.logger.Info("api sync fetch progress", "pulled", pulled, "total", total, "path", file.Entry.Path)
			}
			if pulled == 1 || pulled == total || pulled%100 == 0 {
				m.logAction("fetch_changed_files_progress", "pulled", pulled, "total", total, "path", file.Entry.Path, "bytes", len(file.Body))
			}
			return nil
		})
		if err != nil {
			m.logAction("fetch_changed_files_error", "pulled", fetchedFiles, "total", len(pathsToFetch), "error", err.Error())
			return snapshotSummary{}, err
		}
		m.logAction("fetch_changed_files_complete", "count", fetchedFiles)
		for i, entry := range next.Entries {
			next.Entries[i] = nextByPath[entry.Path]
		}
	} else {
		m.logAction("fetch_changed_files_skipped", "reason", "no_changed_files")
	}

	for path, body := range preloaded {
		if err := m.writeCacheFile(path, body); err != nil {
			m.logAction("write_cache_file_error", "path", path, "bytes", len(body), "error", err.Error())
			return snapshotSummary{}, err
		}
		m.setEntry(nextByPath[path])
	}
	removedFiles := 0
	for path, old := range previous {
		nextEntry, exists := nextByPath[path]
		if !old.Folder && (!exists || nextEntry.Folder) {
			if err := m.removeCacheFile(path); err != nil {
				m.logAction("remove_cache_file_error", "path", path, "error", err.Error())
				return snapshotSummary{}, err
			}
			removedFiles++
		}
	}

	m.mu.Lock()
	m.entries = nextByPath
	m.version = next.Version
	m.mu.Unlock()

	if err := m.writeIndex(next); err != nil {
		m.logAction("write_index_error", "version", next.Version, "entries", len(next.Entries), "error", err.Error())
		return snapshotSummary{}, err
	}
	m.logAction("apply_snapshot_complete", "version", next.Version, "entries", len(next.Entries), "files_written", fetchedFiles+len(preloaded))
	return snapshotSummary{
		filesWritten: fetchedFiles + len(preloaded),
		filesRemoved: removedFiles,
	}, nil
}

func (m *Manager) setEntry(entry remotelist.Entry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries[entry.Path] = entry
}

func (m *Manager) safeEntries(entries []remotelist.Entry) []remotelist.Entry {
	safe := make([]remotelist.Entry, 0, len(entries))
	for _, entry := range entries {
		clean, err := validateVaultPath(entry.Path, false)
		if err != nil || clean != entry.Path {
			m.logger.Warn("skipping unsafe remote path", "path", entry.Path)
			m.logAction("skip_unsafe_remote_path", "path", entry.Path, "error", errString(err))
			continue
		}
		safe = append(safe, entry)
	}
	return safe
}

func (m *Manager) writeCacheFile(vaultPath string, body []byte) error {
	dir := path.Dir(vaultPath)
	if dir != "." && dir != "/" {
		if err := m.filesRoot.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create cache directory for %s: %w", vaultPath, err)
		}
	}

	tempName := "." + path.Base(vaultPath) + "." + strconv.FormatInt(time.Now().UnixNano(), 10) + ".tmp"
	tempPath := path.Join(dir, tempName)
	file, err := m.filesRoot.OpenFile(tempPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, filePerm)
	if err != nil {
		return fmt.Errorf("create cache temp file for %s: %w", vaultPath, err)
	}
	if _, err := file.Write(body); err != nil {
		_ = file.Close()
		_ = m.filesRoot.Remove(tempPath)
		return fmt.Errorf("write cache temp file for %s: %w", vaultPath, err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		_ = m.filesRoot.Remove(tempPath)
		return fmt.Errorf("sync cache temp file for %s: %w", vaultPath, err)
	}
	if err := file.Close(); err != nil {
		_ = m.filesRoot.Remove(tempPath)
		return fmt.Errorf("close cache temp file for %s: %w", vaultPath, err)
	}
	if err := m.filesRoot.Rename(tempPath, vaultPath); err != nil {
		_ = m.filesRoot.Remove(tempPath)
		return fmt.Errorf("replace cache file for %s: %w", vaultPath, err)
	}
	m.logAction("write_cache_file", "path", vaultPath, "bytes", len(body))
	return nil
}

func (m *Manager) removeCacheFile(vaultPath string) error {
	err := m.filesRoot.Remove(vaultPath)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		m.logAction("remove_cache_file", "path", vaultPath, "existed", err == nil)
		return nil
	}
	return fmt.Errorf("remove cache file %s: %w", vaultPath, err)
}

func (m *Manager) writeIndex(next remotelist.CacheState) error {
	body, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return fmt.Errorf("encode api cache index: %w", err)
	}
	body = append(body, '\n')

	tempFile, err := os.CreateTemp(m.cacheDir, "index.json.*.tmp")
	if err != nil {
		return fmt.Errorf("create api cache index temp file: %w", err)
	}
	tempPath := tempFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tempPath)
		}
	}()
	if err := tempFile.Chmod(filePerm); err != nil {
		_ = tempFile.Close()
		return fmt.Errorf("chmod api cache index temp file: %w", err)
	}
	if _, err := tempFile.Write(body); err != nil {
		_ = tempFile.Close()
		return fmt.Errorf("write api cache index temp file: %w", err)
	}
	if err := tempFile.Sync(); err != nil {
		_ = tempFile.Close()
		return fmt.Errorf("sync api cache index temp file: %w", err)
	}
	if err := tempFile.Close(); err != nil {
		return fmt.Errorf("close api cache index temp file: %w", err)
	}
	if err := os.Rename(tempPath, filepath.Join(m.cacheDir, "index.json")); err != nil {
		return fmt.Errorf("replace api cache index: %w", err)
	}
	cleanup = false
	m.logAction("write_index", "version", next.Version, "entries", len(next.Entries))
	return nil
}

func entriesByPath(entries []remotelist.Entry) map[string]remotelist.Entry {
	out := make(map[string]remotelist.Entry, len(entries))
	for _, entry := range entries {
		out[entry.Path] = entry
	}
	return out
}

func parentFileConflict(entries map[string]remotelist.Entry, vaultPath string) (string, bool) {
	for dir := path.Dir(vaultPath); dir != "." && dir != "/"; dir = path.Dir(dir) {
		entry, exists := entries[dir]
		if exists && !entry.Folder {
			return dir, true
		}
	}
	return "", false
}

func durationOrDefault(value time.Duration, fallback time.Duration) time.Duration {
	if value > 0 {
		return value
	}
	return fallback
}

func retryDelay(attempt int, minDelay time.Duration, maxDelay time.Duration) time.Duration {
	minDelay = durationOrDefault(minDelay, defaultRetryMin)
	maxDelay = durationOrDefault(maxDelay, defaultRetryMax)
	if maxDelay < minDelay {
		maxDelay = minDelay
	}
	if attempt <= 1 {
		return minDelay
	}

	delay := minDelay
	for i := 1; i < attempt; i++ {
		if delay >= maxDelay/2 {
			return maxDelay
		}
		delay *= 2
	}
	if delay > maxDelay {
		return maxDelay
	}
	return delay
}

func resetTimer(timer *time.Timer, delay time.Duration) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(delay)
}

func isQuietWatcherStop(err error, watchDuration time.Duration, stableTime time.Duration) bool {
	if err == nil || watchDuration < durationOrDefault(stableTime, defaultWatchStableTime) {
		return false
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "unexpected eof") ||
		strings.Contains(text, "operation timed out") ||
		strings.Contains(text, "close 1006")
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
