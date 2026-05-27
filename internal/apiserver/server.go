package apiserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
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
	authFileName  = "api-auth.json"
	cacheDirName  = "api-cache"
	filesDirName  = "files"
	configDirName = ".ob1"
	dirPerm       = 0o700
	filePerm      = 0o600

	defaultPollInterval    = 5 * time.Minute
	defaultRetryMin        = 2 * time.Second
	defaultRetryMax        = 1 * time.Minute
	defaultWatchStableTime = 1 * time.Minute
)

type AuthState struct {
	Token     string    `json:"token"`
	CreatedAt time.Time `json:"created_at"`
}

type Manager struct {
	rootDir    string
	cacheDir   string
	filesDir   string
	logger     *slog.Logger
	userToken  string
	vaultState vaultstore.VaultState

	opMu sync.Mutex
	mu   sync.RWMutex

	filesRoot *os.Root
	entries   map[string]remotelist.Entry
	version   int64
	closed    bool

	pollInterval    time.Duration
	retryMin        time.Duration
	retryMax        time.Duration
	watchStableTime time.Duration
}

type Server struct {
	authToken string
	manager   *Manager
	logger    *slog.Logger
}

type EntryDTO struct {
	Path  string `json:"path"`
	Name  string `json:"name"`
	Type  string `json:"type"`
	Size  int64  `json:"size,omitempty"`
	MTime int64  `json:"mtime,omitempty"`
	ETag  string `json:"etag,omitempty"`
}

type RipgrepMatch struct {
	Path   string `json:"path"`
	Line   int    `json:"line"`
	Column int    `json:"column"`
	Text   string `json:"text"`
}

type httpError struct {
	status  int
	message string
	hint    string
}

func LoadOrCreateAuth(root string) (AuthState, error) {
	configDir := filepath.Join(root, configDirName)
	authPath := filepath.Join(configDir, authFileName)

	body, err := os.ReadFile(authPath)
	if err == nil {
		var state AuthState
		if err := json.Unmarshal(body, &state); err != nil {
			return AuthState{}, fmt.Errorf("decode %s: %w", authPath, err)
		}
		if strings.TrimSpace(state.Token) == "" {
			return AuthState{}, fmt.Errorf("%s does not contain a token", authPath)
		}
		return state, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return AuthState{}, err
	}

	if err := os.MkdirAll(configDir, dirPerm); err != nil {
		return AuthState{}, fmt.Errorf("create api auth directory: %w", err)
	}

	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return AuthState{}, fmt.Errorf("generate api token: %w", err)
	}
	state := AuthState{
		Token:     hex.EncodeToString(tokenBytes),
		CreatedAt: time.Now().UTC(),
	}
	encoded, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return AuthState{}, fmt.Errorf("encode api auth: %w", err)
	}
	encoded = append(encoded, '\n')

	tempFile, err := os.CreateTemp(configDir, authFileName+".*.tmp")
	if err != nil {
		return AuthState{}, fmt.Errorf("create api auth temp file: %w", err)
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
		return AuthState{}, fmt.Errorf("chmod api auth temp file: %w", err)
	}
	if _, err := tempFile.Write(encoded); err != nil {
		_ = tempFile.Close()
		return AuthState{}, fmt.Errorf("write api auth temp file: %w", err)
	}
	if err := tempFile.Sync(); err != nil {
		_ = tempFile.Close()
		return AuthState{}, fmt.Errorf("sync api auth temp file: %w", err)
	}
	if err := tempFile.Close(); err != nil {
		return AuthState{}, fmt.Errorf("close api auth temp file: %w", err)
	}
	if err := os.Rename(tempPath, authPath); err != nil {
		return AuthState{}, fmt.Errorf("replace api auth file: %w", err)
	}
	cleanup = false

	return state, nil
}

func NewManager(root string, logger *slog.Logger, userToken string, vaultState vaultstore.VaultState) *Manager {
	cacheDir := filepath.Join(root, configDirName, cacheDirName)
	return &Manager{
		rootDir:    root,
		cacheDir:   cacheDir,
		filesDir:   filepath.Join(cacheDir, filesDirName),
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
	if err := os.MkdirAll(m.filesDir, dirPerm); err != nil {
		return fmt.Errorf("create api cache files directory: %w", err)
	}
	root, err := os.OpenRoot(m.filesDir)
	if err != nil {
		return fmt.Errorf("open api cache root: %w", err)
	}
	m.filesRoot = root

	if err := m.Refresh(ctx); err != nil {
		_ = root.Close()
		return err
	}

	go m.watchLoop(ctx)
	go m.pollLoop(ctx)
	return nil
}

func (m *Manager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	if m.filesRoot == nil {
		return nil
	}
	return m.filesRoot.Close()
}

func (m *Manager) Refresh(ctx context.Context) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	baseline := m.snapshotForRemote()
	next, err := remotelist.SyncEntries(ctx, m.logger, m.userToken, m.vaultState, &baseline, true)
	if err != nil {
		return err
	}
	return m.applySnapshot(ctx, next, nil)
}

func (m *Manager) ReadFile(vaultPath string) ([]byte, string, remotelist.Entry, error) {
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
	return body, quoteETag(plaintextHash(body)), entry, nil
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

func (m *Manager) ConditionalPut(ctx context.Context, vaultPath string, body []byte, ifMatch string) (string, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	baseline, err := m.freshSnapshot(ctx)
	if err != nil {
		return "", err
	}
	entriesByPath := entriesByPath(baseline.Entries)
	existing, exists := entriesByPath[vaultPath]
	if exists && existing.Folder {
		return "", errHTTP(http.StatusConflict, "path is a folder", "Choose a file path, or list the folder with GET before deciding where to write.")
	}
	if parent, conflict := parentFileConflict(entriesByPath, vaultPath); conflict {
		return "", errHTTP(http.StatusConflict, fmt.Sprintf("parent path %q is a file", parent), "Choose a different path; files cannot contain child paths.")
	}
	if exists {
		if strings.TrimSpace(ifMatch) == "" {
			return "", errHTTP(http.StatusPreconditionRequired, "If-Match is required for existing files", "GET the file first, then retry the PUT with the returned ETag or X-Ob1-ETag in If-Match.")
		}
		if !ifMatchContains(ifMatch, quoteETag(existing.Hash)) {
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
		return "", err
	}

	etag := quoteETag(plaintextHash(body))
	if err := m.applySnapshot(ctx, next, map[string][]byte{vaultPath: body}); err != nil {
		return "", err
	}
	return etag, nil
}

func (m *Manager) ConditionalDelete(ctx context.Context, vaultPath string, ifMatch string) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	if strings.TrimSpace(ifMatch) == "" {
		return errHTTP(http.StatusPreconditionRequired, "If-Match is required for DELETE", "GET the file first, then retry the DELETE with the returned ETag or X-Ob1-ETag in If-Match.")
	}

	baseline, err := m.freshSnapshot(ctx)
	if err != nil {
		return err
	}
	entriesByPath := entriesByPath(baseline.Entries)
	existing, exists := entriesByPath[vaultPath]
	if !exists {
		return os.ErrNotExist
	}
	if existing.Folder {
		return errHTTP(http.StatusConflict, "folder deletes are not supported", "Delete individual files instead; this API intentionally does not support folder deletion.")
	}
	if !ifMatchContains(ifMatch, quoteETag(existing.Hash)) {
		return errHTTP(http.StatusPreconditionFailed, "If-Match does not match current ETag", "Refetch the file and only retry the DELETE if you still intend to delete the current version.")
	}

	next, err := remotelist.RemoveFiles(ctx, m.logger, m.userToken, m.vaultState, []string{vaultPath}, baseline)
	if err != nil {
		return err
	}
	return m.applySnapshot(ctx, next, nil)
}

func (m *Manager) CacheFilesDir() string {
	return m.filesDir
}

func NewServer(authToken string, manager *Manager, logger *slog.Logger) *Server {
	return &Server{
		authToken: authToken,
		manager:   manager,
		logger:    logger,
	}
}

func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") {
			s.withAuth(s.handleAPI)(w, r)
			return
		}
		writeError(w, http.StatusNotFound, "not found", "")
	})
}

func (s *Server) withAuth(next func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got := strings.TrimSpace(r.Header.Get("Authorization"))
		const prefix = "Bearer "
		if !strings.HasPrefix(got, prefix) {
			writeError(w, http.StatusUnauthorized, "missing bearer token", "")
			return
		}
		token := strings.TrimSpace(strings.TrimPrefix(got, prefix))
		if subtle.ConstantTimeCompare([]byte(token), []byte(s.authToken)) != 1 {
			writeError(w, http.StatusUnauthorized, "invalid bearer token", "")
			return
		}
		next(w, r)
	}
}

func (s *Server) handleAPI(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/api":
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed", "")
			return
		}
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		_, _ = io.WriteString(w, agentInstructions)
	case r.URL.Path == "/api/notes" || strings.HasPrefix(r.URL.Path, "/api/notes/"):
		s.handleNotes(w, r)
	case r.URL.Path == "/api/list":
		s.handleList(w, r)
	case r.URL.Path == "/api/ripgrep":
		s.handleRipgrep(w, r)
	default:
		writeError(w, http.StatusNotFound, "not found", "")
	}
}

func (s *Server) handleNotes(w http.ResponseWriter, r *http.Request) {
	vaultPath, err := apiPath(r, "/api/notes", r.Method == http.MethodGet)
	if err != nil {
		writeHTTPError(w, err)
		return
	}

	switch r.Method {
	case http.MethodGet:
		body, etag, _, err := s.manager.ReadFile(vaultPath)
		if err == nil {
			w.Header().Set("ETag", etag)
			w.Header().Set("X-Ob1-ETag", unquoteETag(etag))
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(body)
			return
		}
		if !errors.Is(err, os.ErrNotExist) {
			writeHTTPError(w, err)
			return
		}
		entries, err := s.manager.List(vaultPath, false, nil)
		if err != nil {
			writeHTTPError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
	case http.MethodPut:
		if vaultPath == "" {
			writeError(w, http.StatusBadRequest, "file path is required", "Use /api/notes/<vault-relative-file-path> for PUT.")
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64*1024*1024))
		if err != nil {
			writeError(w, http.StatusBadRequest, "read request body", "Send the raw file bytes as the request body; the maximum accepted size is 64 MiB.")
			return
		}
		etag, err := s.manager.ConditionalPut(r.Context(), vaultPath, body, r.Header.Get("If-Match"))
		if err != nil {
			writeHTTPError(w, err)
			return
		}
		w.Header().Set("ETag", etag)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":   true,
			"path": vaultPath,
			"etag": unquoteETag(etag),
		})
	case http.MethodDelete:
		if vaultPath == "" {
			writeError(w, http.StatusBadRequest, "file path is required", "Use /api/notes/<vault-relative-file-path> for DELETE.")
			return
		}
		if err := s.manager.ConditionalDelete(r.Context(), vaultPath, r.Header.Get("If-Match")); err != nil {
			writeHTTPError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "")
	}
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "")
		return
	}

	var pattern *regexp.Regexp
	rawPattern := strings.TrimSpace(r.URL.Query().Get("regexp"))
	if rawPattern != "" {
		compiled, err := regexp.Compile(rawPattern)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid regexp", "Use Go regexp syntax, or omit the regexp parameter and filter the JSON response locally.")
			return
		}
		pattern = compiled
	}

	entries, err := s.manager.List("", true, pattern)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

func (s *Server) handleRipgrep(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "")
		return
	}

	query := r.URL.Query()
	q := query.Get("q")
	if q == "" {
		writeError(w, http.StatusBadRequest, "q is required", "Pass the search text in q. Do not pass ripgrep flags there; use the documented query parameters instead.")
		return
	}

	args := []string{"--json", "--glob", "*.md"}
	if boolParam(query, "ignore_case") {
		args = append(args, "--ignore-case")
	}
	if boolParam(query, "fixed") {
		args = append(args, "--fixed-strings")
	}
	if boolParam(query, "word") {
		args = append(args, "--word-regexp")
	}
	if value := strings.TrimSpace(query.Get("context")); value != "" {
		n, ok := boundedInt(value, 0, 5)
		if !ok {
			writeError(w, http.StatusBadRequest, "context must be between 0 and 5", "Retry with context set to an integer from 0 through 5.")
			return
		}
		args = append(args, "--context", strconv.Itoa(n))
	}
	if value := strings.TrimSpace(query.Get("max_count")); value != "" {
		n, ok := boundedInt(value, 1, 1000)
		if !ok {
			writeError(w, http.StatusBadRequest, "max_count must be between 1 and 1000", "Retry with max_count set to an integer from 1 through 1000.")
			return
		}
		args = append(args, "--max-count", strconv.Itoa(n))
	}
	args = append(args, "--", q, ".")

	cmd := exec.CommandContext(r.Context(), "rg", args...)
	cmd.Dir = s.manager.CacheFilesDir()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			writeJSON(w, http.StatusOK, map[string]any{"matches": []RipgrepMatch{}})
			return
		}
		message := strings.TrimSpace(stderr.String())
		if message == "" {
			message = err.Error()
		}
		writeError(w, http.StatusInternalServerError, message, "The synchronized Markdown search failed. Retry after the API has had time to resync; if it repeats, inspect the server logs.")
		return
	}

	matches, err := parseRipgrepJSON(out)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "parse ripgrep output", "Retry the search. If it repeats, fall back to GET /api/list plus GET /api/notes for the relevant Markdown files.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"matches": matches})
}

func (m *Manager) pollLoop(ctx context.Context) {
	interval := durationOrDefault(m.pollInterval, defaultPollInterval)
	attempt := 0
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			nextDelay := interval
			if err := m.Refresh(ctx); err != nil {
				if ctx.Err() != nil {
					return
				}
				attempt++
				m.logger.Warn("api cache refresh failed", "error", err)
				nextDelay = retryDelay(attempt, m.retryMin, m.retryMax)
			} else {
				attempt = 0
			}
			resetTimer(timer, nextDelay)
		}
	}
}

func (m *Manager) watchLoop(ctx context.Context) {
	attempt := 0
	for ctx.Err() == nil {
		baseline := m.snapshotForRemote()
		started := time.Now()
		err := remotelist.WatchEntries(ctx, m.logger, m.userToken, m.vaultState, &baseline, func(next remotelist.CacheState) error {
			m.opMu.Lock()
			defer m.opMu.Unlock()
			return m.applySnapshot(ctx, next, nil)
		})
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) >= durationOrDefault(m.watchStableTime, defaultWatchStableTime) {
			attempt = 0
		}
		attempt++
		delay := retryDelay(attempt, m.retryMin, m.retryMax)
		m.logger.Warn("api websocket watcher stopped", "error", err, "retry_in", delay)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

func (m *Manager) freshSnapshot(ctx context.Context) (remotelist.CacheState, error) {
	baseline := m.snapshotForRemote()
	next, err := remotelist.SyncEntries(ctx, m.logger, m.userToken, m.vaultState, &baseline, true)
	if err != nil {
		return remotelist.CacheState{}, err
	}
	if err := m.applySnapshot(ctx, next, nil); err != nil {
		return remotelist.CacheState{}, err
	}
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

func (m *Manager) applySnapshot(ctx context.Context, next remotelist.CacheState, preloaded map[string][]byte) error {
	m.mu.RLock()
	previous := make(map[string]remotelist.Entry, len(m.entries))
	for path, entry := range m.entries {
		previous[path] = entry
	}
	m.mu.RUnlock()

	next.Entries = m.safeEntries(next.Entries)
	nextByPath := entriesByPath(next.Entries)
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

	if len(pathsToFetch) != 0 {
		files, _, err := remotelist.ReadFiles(ctx, m.logger, m.userToken, m.vaultState, pathsToFetch, &next, true)
		if err != nil {
			return err
		}
		if preloaded == nil {
			preloaded = make(map[string][]byte, len(files))
		}
		for _, file := range files {
			preloaded[file.Entry.Path] = file.Body
		}
	}

	for path, body := range preloaded {
		if err := m.writeCacheFile(path, body); err != nil {
			return err
		}
	}
	for path, old := range previous {
		nextEntry, exists := nextByPath[path]
		if !old.Folder && (!exists || nextEntry.Folder) {
			if err := m.removeCacheFile(path); err != nil {
				return err
			}
		}
	}

	m.mu.Lock()
	m.entries = nextByPath
	m.version = next.Version
	m.mu.Unlock()

	return m.writeIndex(next)
}

func (m *Manager) safeEntries(entries []remotelist.Entry) []remotelist.Entry {
	safe := make([]remotelist.Entry, 0, len(entries))
	for _, entry := range entries {
		clean, err := validateVaultPath(entry.Path, false)
		if err != nil || clean != entry.Path {
			m.logger.Warn("skipping unsafe remote path", "path", entry.Path)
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
	return nil
}

func (m *Manager) removeCacheFile(vaultPath string) error {
	err := m.filesRoot.Remove(vaultPath)
	if err == nil || errors.Is(err, os.ErrNotExist) {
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

func apiPath(r *http.Request, prefix string, allowRoot bool) (string, error) {
	escaped := r.URL.EscapedPath()
	if escaped == prefix {
		if allowRoot {
			return "", nil
		}
		return "", errHTTP(http.StatusBadRequest, "path is required", "Use /api/notes/<vault-relative-file-path> for file operations.")
	}
	if !strings.HasPrefix(escaped, prefix+"/") {
		return "", errHTTP(http.StatusNotFound, "not found", "")
	}
	raw, err := url.PathUnescape(strings.TrimPrefix(escaped, prefix+"/"))
	if err != nil {
		return "", errHTTP(http.StatusBadRequest, "invalid path encoding", "URL-encode only the path bytes that require escaping, and keep the vault path slash-separated.")
	}
	return validateVaultPath(raw, allowRoot)
}

func validateVaultPath(raw string, allowRoot bool) (string, error) {
	value := strings.Trim(raw, "/")
	if value == "" {
		if allowRoot {
			return "", nil
		}
		return "", errHTTP(http.StatusBadRequest, "path is required", "Use a vault-relative file path after /api/notes/.")
	}
	if strings.Contains(value, "\\") || strings.ContainsRune(value, 0) || path.IsAbs(value) {
		return "", errHTTP(http.StatusBadRequest, "invalid path", "Use a slash-separated vault-relative path; absolute paths, backslashes, and NUL bytes are not allowed.")
	}
	parts := strings.Split(value, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", errHTTP(http.StatusBadRequest, "invalid path", "Remove empty, '.', and '..' path segments and retry with a normal vault-relative path.")
		}
	}
	return strings.Join(parts, "/"), nil
}

func directChild(prefix string, entry remotelist.Entry) (remotelist.Entry, bool) {
	if prefix == "" {
		if strings.Contains(entry.Path, "/") {
			childName := strings.Split(entry.Path, "/")[0]
			return remotelist.Entry{Path: childName, Folder: true}, true
		}
		return entry, true
	}
	if !strings.HasPrefix(entry.Path, prefix+"/") {
		return remotelist.Entry{}, false
	}
	rest := strings.TrimPrefix(entry.Path, prefix+"/")
	if rest == "" {
		return remotelist.Entry{}, false
	}
	if strings.Contains(rest, "/") {
		childName := strings.Split(rest, "/")[0]
		return remotelist.Entry{Path: prefix + "/" + childName, Folder: true}, true
	}
	return entry, true
}

func dtoFromEntry(entry remotelist.Entry) EntryDTO {
	dto := EntryDTO{
		Path:  entry.Path,
		Name:  path.Base(entry.Path),
		MTime: entry.MTime,
	}
	if entry.Folder {
		dto.Type = "folder"
		return dto
	}
	dto.Type = "file"
	dto.Size = entry.Size
	if strings.TrimSpace(entry.Hash) != "" {
		dto.ETag = strings.TrimSpace(entry.Hash)
	}
	return dto
}

func sortDTOs(entries []EntryDTO) {
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Type != entries[j].Type {
			return entries[i].Type == "folder"
		}
		return entries[i].Path < entries[j].Path
	})
}

func plaintextHash(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func quoteETag(hash string) string {
	return `"` + strings.TrimSpace(hash) + `"`
}

func unquoteETag(etag string) string {
	return strings.Trim(strings.TrimSpace(etag), `"`)
}

func ifMatchContains(header string, etag string) bool {
	bare := unquoteETag(etag)
	for _, part := range strings.Split(header, ",") {
		candidate := strings.TrimSpace(part)
		if candidate == etag || candidate == bare {
			return true
		}
	}
	return false
}

func boolParam(values url.Values, key string) bool {
	value := strings.ToLower(strings.TrimSpace(values.Get(key)))
	return value == "1" || value == "true" || value == "yes"
}

func boundedInt(value string, min int, max int) (int, bool) {
	n64, err := strconv.ParseInt(value, 10, 32)
	if err != nil || n64 < int64(min) || n64 > int64(max) {
		return 0, false
	}
	return int(n64), true
}

func parseRipgrepJSON(body []byte) ([]RipgrepMatch, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	matches := []RipgrepMatch{}
	for {
		var event struct {
			Type string `json:"type"`
			Data struct {
				Path struct {
					Text string `json:"text"`
				} `json:"path"`
				Lines struct {
					Text string `json:"text"`
				} `json:"lines"`
				LineNumber int `json:"line_number"`
				Submatches []struct {
					Start int `json:"start"`
				} `json:"submatches"`
			} `json:"data"`
		}
		err := dec.Decode(&event)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if event.Type != "match" {
			continue
		}
		column := 1
		if len(event.Data.Submatches) != 0 {
			column = int(math.Max(1, float64(event.Data.Submatches[0].Start+1)))
		}
		matches = append(matches, RipgrepMatch{
			Path:   filepath.ToSlash(event.Data.Path.Text),
			Line:   event.Data.LineNumber,
			Column: column,
			Text:   strings.TrimRight(event.Data.Lines.Text, "\n"),
		})
	}
	return matches, nil
}

func errHTTP(status int, message string, hint ...string) error {
	httpErr := httpError{status: status, message: message}
	if len(hint) != 0 {
		httpErr.hint = strings.TrimSpace(hint[0])
	}
	return httpErr
}

func (e httpError) Error() string {
	return e.message
}

func writeHTTPError(w http.ResponseWriter, err error) {
	var httpErr httpError
	if errors.As(err, &httpErr) {
		writeError(w, httpErr.status, httpErr.message, httpErr.hint)
		return
	}
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "not found", "Call GET /api/list to verify the path, or create the file with PUT if that was your intent.")
		return
	}
	writeError(w, http.StatusInternalServerError, err.Error(), "The API could not complete the remote sync operation. Wait briefly and retry; if it repeats, refetch the file before changing it.")
}

func writeError(w http.ResponseWriter, status int, message string, hint string) {
	payload := map[string]any{
		"error": strings.TrimSpace(message),
	}
	if strings.TrimSpace(hint) != "" {
		payload["hint"] = strings.TrimSpace(hint)
	} else if defaultHint := defaultErrorHint(status); defaultHint != "" {
		payload["hint"] = defaultHint
	}
	writeJSON(w, status, payload)
}

func defaultErrorHint(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return "Get the bearer token from the API operator or configured environment and send Authorization: Bearer <token> on every /api request. Never read or modify .ob1/ state directly."
	case http.StatusMethodNotAllowed:
		return "Use GET for /api, /api/notes, /api/list, and /api/ripgrep; use PUT or DELETE only with /api/notes/<path>."
	case http.StatusNotFound:
		return "Call GET /api/list to discover valid vault paths."
	default:
		return ""
	}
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

func writeJSON(w http.ResponseWriter, status int, payload any) {
	body, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		http.Error(w, "encode response", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(append(body, '\n'))
}

const agentInstructions = `# ob1 Safe Notes API

Use this API instead of shelling out for note access.

Authentication:

- Send ` + "`Authorization: Bearer <token>`" + ` on every request.
- Get the token from the user, process supervisor, or configured environment.
- Never read, write, delete, rename, or otherwise inspect files under ` + "`.ob1/`" + `; that directory is private ob1 state.

Read:

- ` + "`GET /api/notes/path/to/file.md`" + ` returns raw bytes and an ` + "`ETag`" + ` header.
- ` + "`GET /api/notes/path/to/folder`" + ` lists direct children.
- ` + "`GET /api/list`" + ` lists the full vault tree.
- ` + "`GET /api/list?regexp=project`" + ` filters full vault paths with Go regexp syntax.

Write:

- New files: ` + "`PUT /api/notes/path.md`" + ` with the raw body.
- Existing files: first ` + "`GET`" + ` the file, then ` + "`PUT`" + ` with ` + "`If-Match: <etag-from-get>`" + `.
- If ` + "`PUT`" + ` returns ` + "`412`" + `, refetch the file and merge manually before trying again.
- Successful ` + "`PUT`" + ` returns the new ` + "`ETag`" + `.

Delete:

- First ` + "`GET`" + ` the file, then ` + "`DELETE /api/notes/path.md`" + ` with ` + "`If-Match: <etag-from-get>`" + `.
- Folder deletes and renames are not supported.

Search:

- ` + "`GET /api/ripgrep?q=text`" + ` searches the synchronized Markdown mirror.
- Safe options: ` + "`ignore_case=true`" + `, ` + "`fixed=true`" + `, ` + "`word=true`" + `, ` + "`context=N`" + `, ` + "`max_count=N`" + `.
- Do not pass command-line flags in ` + "`q`" + `; it is treated as search data.
- The Markdown mirror is intended to be complete and up to date while the API server is healthy; if sync is temporarily unavailable, wait briefly and retry.

Path constraints:

- Use slash-separated vault-relative paths.
- Do not use absolute paths, ` + "`.`" + `, ` + "`..`" + `, backslashes, empty path segments, or NUL bytes.
`
