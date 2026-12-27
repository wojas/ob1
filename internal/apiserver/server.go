package apiserver

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/wojas/ob1/internal/syncengine"
)

const (
	authFileName  = "api-auth.json"
	cacheDirName  = "api-cache"
	logsDirName   = "logs"
	configDirName = ".ob1"
	lockFileName  = "lock"
	dirPerm       = 0o700
	filePerm      = 0o600
)

type Server struct {
	authToken string
	manager   *Manager
	logger    *slog.Logger
	mcp       http.Handler
	transfers *transfers
}

type EntryDTO struct {
	Path  string `json:"path"`
	Name  string `json:"name"`
	Type  string `json:"type"`
	Size  int64  `json:"size,omitempty"`
	MTime int64  `json:"mtime,omitempty"`
	ETag  string `json:"etag,omitempty"`
}

type httpError struct {
	status     int
	message    string
	hint       string
	retryAfter time.Duration
	extra      map[string]any // more fields for the reply

	// What the tools of the MCP server say in place of message and hint, where those
	// name parts of an HTTP request. Empty if the same words fit.
	toolMessage, toolHint string
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (r *statusRecorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
	r.ResponseWriter.WriteHeader(status)
}

// Unwrap is for http.ResponseController.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (r *statusRecorder) Write(body []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(body)
	r.bytes += n
	return n, err
}

func NewServer(authToken string, manager *Manager, logger *slog.Logger) *Server {
	s := &Server{
		authToken: authToken,
		manager:   manager,
		logger:    logger,
		transfers: newTransfers(),
	}
	s.mcp = s.newMCPHandler()
	return s
}

func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		recorder := &statusRecorder{ResponseWriter: w}
		defer func() {
			status := recorder.status
			if status == 0 {
				status = http.StatusOK
			}
			s.logger.Info("api request completed", "method", r.Method, "path", loggedPath(r.URL.Path), "status", status, "bytes", recorder.bytes, "duration", time.Since(started))
		}()
		for _, front := range fronts {
			if !front.matches(r.URL.Path) {
				continue
			}
			if front.programs && !localOrigin(r) {
				writeError(recorder, http.StatusForbidden, "requests from this origin are not allowed", "Only programs, and web pages of this machine, may use the MCP server.")
				return
			}
			handle := func(w http.ResponseWriter, r *http.Request) { front.handle(s, w, r) }
			if !front.ownToken {
				handle = s.withAuth(handle)
			}
			handle(recorder, r)
			return
		}
		writeError(recorder, http.StatusNotFound, "not found", "")
	})
}

// front is a part of the server. Every request needs the bearer token, except with ownToken.
type front struct {
	path     string
	exact    bool // also without anything after path
	below    bool // for path followed by a slash and more
	programs bool // not for web pages of other machines
	ownToken bool // handle checks a token that is in the URL
	handle   func(*Server, http.ResponseWriter, *http.Request)
}

var fronts = []front{
	{path: mcpPath, exact: true, programs: true, handle: func(s *Server, w http.ResponseWriter, r *http.Request) { s.mcp.ServeHTTP(w, r) }},
	{path: "/api", exact: true, below: true, handle: (*Server).handleAPI},
	{path: transferPath, below: true, ownToken: true, handle: (*Server).handleTransfer},
}

func (f front) matches(path string) bool {
	return f.exact && path == f.path || f.below && strings.HasPrefix(path, f.path+"/")
}

// loggedPath is what the log shows for the path of a request. One that is not known could
// be the URL of a transfer with a mistake in it.
func loggedPath(path string) string {
	for _, front := range fronts {
		if front.matches(path) {
			if front.ownToken {
				return front.path
			}
			return path
		}
	}
	return "(unknown)"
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
	// Taken before the reply is made, so it never claims more than was true.
	state, lastSync := s.manager.State()
	w.Header().Set("X-Ob1-Sync-State", string(state))
	if !lastSync.IsZero() {
		w.Header().Set("X-Ob1-Last-Sync", lastSync.UTC().Format(time.RFC3339))
	}

	setRejected(w.Header(), s.manager.engine.RecentForeign())
	if r.Method != http.MethodGet {
		w = &writeReply{ResponseWriter: w, rejected: s.manager.engine.RecentForeign}
	}

	for _, route := range routes {
		if !route.matches(r.URL.Path) {
			continue
		}
		if !slices.Contains(route.methods, r.Method) {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed", "")
			return
		}
		if err := s.checkWrite(route, r); err != nil {
			writeHTTPError(w, err)
			return
		}
		route.handle(s, w, r)
		return
	}
	writeError(w, http.StatusNotFound, "not found", "")
}

// route is an endpoint. Every method but GET changes the vault.
type route struct {
	path    string
	below   bool // also for path followed by a slash and a vault path
	methods []string
	handle  func(*Server, http.ResponseWriter, *http.Request)
}

var routes = []route{
	{"/api", false, []string{http.MethodGet}, (*Server).handleInstructions},
	{"/api/notes", true, []string{http.MethodGet, http.MethodPut, http.MethodDelete}, (*Server).handleNotes},
	{"/api/status", false, []string{http.MethodGet}, (*Server).handleStatus},
	{"/api/list", false, []string{http.MethodGet}, (*Server).handleList},
	{"/api/ripgrep", false, []string{http.MethodGet}, (*Server).handleRipgrep},
	{"/api/properties", false, []string{http.MethodGet, http.MethodPost}, (*Server).handleProperties},
	{"/api/append", true, []string{http.MethodPost}, (*Server).handleAppend},
	{"/api/edit", true, []string{http.MethodPost}, (*Server).handleEdit},
	{"/api/rename", false, []string{http.MethodPost}, (*Server).handleRename},
}

func (route route) matches(path string) bool {
	return path == route.path || route.below && strings.HasPrefix(path, route.path+"/")
}

// checkWrite refuses changes that the operator does not allow, before anything else is
// looked at. The engine asks for every change again, see syncengine.Config.AllowWrite,
// which also covers paths that are not in the URL.
func (s *Server) checkWrite(route route, r *http.Request) error {
	if r.Method == http.MethodGet {
		return nil
	}
	if route.below {
		if vaultPath, err := apiPath(r, route.path, false); err == nil {
			return s.manager.writes.Check(vaultPath)
		}
	}
	return s.manager.writes.Check()
}

func (s *Server) handleInstructions(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	_, _ = io.WriteString(w, instructions(s.manager.WriteLimit()))
}

func (s *Server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.manager.Report())
}

func (s *Server) handleNotes(w http.ResponseWriter, r *http.Request) {
	vaultPath, err := apiPath(r, "/api/notes", r.Method == http.MethodGet)
	if err != nil {
		writeHTTPError(w, err)
		return
	}

	switch r.Method {
	case http.MethodGet:
		file, err := s.manager.ReadFile(vaultPath)
		if err == nil {
			w.Header().Set("ETag", quoteETag(file.Hash))
			w.Header().Set("X-Ob1-ETag", file.Hash)
			w.Header().Set("X-Ob1-Path", escapePath(file.Path))
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(file.Body)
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
		w.Header().Set("X-Ob1-Path", escapePath(s.manager.Resolve(vaultPath)))
		writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
	case http.MethodPut:
		if vaultPath == "" {
			writeError(w, http.StatusBadRequest, "file path is required", "Use /api/notes/<vault-relative-file-path> for PUT.")
			return
		}
		ifMatch := r.Header.Get("If-Match")
		ifNoneMatch := strings.TrimSpace(strings.Join(r.Header.Values("If-None-Match"), ","))
		if ifNoneMatch != "" && (ifNoneMatch != "*" || strings.TrimSpace(ifMatch) != "") {
			writeError(w, http.StatusBadRequest, "unsupported If-None-Match", "Send If-None-Match: * without If-Match to create a file only if it does not exist, or If-Match with an ETag to update an existing file.")
			return
		}
		params := newParams(r, "empty")
		need := needOf(params)
		if params.err != nil {
			writeHTTPError(w, params.err)
			return
		}
		body, err := readBody(w, r)
		if err != nil {
			writeHTTPError(w, err)
			return
		}
		result, err := s.manager.ConditionalPut(r.Context(), vaultPath, body, ifMatch, ifNoneMatch == "*", need)
		if err != nil {
			writeHTTPError(w, err)
			return
		}
		writeStored(w, result, map[string]any{"path": result.Path})
	case http.MethodDelete:
		if vaultPath == "" {
			writeError(w, http.StatusBadRequest, "file path is required", "Use /api/notes/<vault-relative-path> for DELETE.")
			return
		}
		if params := newParams(r); params.err != nil {
			writeHTTPError(w, params.err)
			return
		}
		over, err := s.manager.ConditionalDelete(r.Context(), vaultPath, r.Header.Get("If-Match"))
		if err != nil {
			writeHTTPError(w, err)
			return
		}
		if over != nil {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": over.Path, "overwrote": overwroteReply(over, deletedUnreadHint)})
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

	params := newParams(r, "regexp", "ignore_case", "path")
	folder, pattern, ignoreCase := params.one("path"), strings.TrimSpace(params.one("regexp")), params.bool("ignore_case")
	if pattern == "" && ignoreCase {
		params.fail("ignore_case needs regexp", "Send the part of the path to look for in regexp, or leave ignore_case out.")
	}
	if params.err != nil {
		writeHTTPError(w, params.err)
		return
	}

	entries, err := s.manager.Find(folder, pattern, ignoreCase)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

func apiPath(r *http.Request, prefix string, allowRoot bool) (string, error) {
	escaped := r.URL.EscapedPath()
	if escaped == prefix {
		if allowRoot {
			return "", nil
		}
		return "", errHTTP(http.StatusBadRequest, "path is required", "Put the path of the file in the vault after "+prefix+"/.")
	}
	if !strings.HasPrefix(escaped, prefix+"/") {
		return "", errHTTP(http.StatusNotFound, "not found", "")
	}
	raw, err := url.PathUnescape(strings.TrimPrefix(escaped, prefix+"/"))
	if err != nil {
		return "", errHTTP(http.StatusBadRequest, "invalid path encoding", "URL-encode only the path bytes that require escaping, and keep the vault path slash-separated.")
	}
	if !allowRoot && strings.Trim(raw, "/") == "" {
		return "", errHTTP(http.StatusBadRequest, "path is required", "Put the path of the file in the vault after "+prefix+"/.")
	}
	return validateVaultPath(raw, allowRoot)
}

func validateVaultPath(raw string, allowRoot bool) (string, error) {
	value := strings.Trim(raw, "/")
	if value == "" {
		if allowRoot {
			return "", nil
		}
		return "", errHTTP(http.StatusBadRequest, "path is required", "Give a path in the vault, such as projects/note.md.")
	}
	switch err := syncengine.CheckPath(value); {
	case errors.Is(err, syncengine.ErrPathSyntax):
		return "", errHTTP(http.StatusBadRequest, "invalid path", "Use a slash-separated vault-relative path; absolute paths, backslashes, and NUL bytes are not allowed.")
	case errors.Is(err, syncengine.ErrPathSegment):
		return "", errHTTP(http.StatusBadRequest, "invalid path", "Remove empty, '.', and '..' path segments and retry with a normal vault-relative path.")
	case errors.Is(err, syncengine.ErrPathState):
		return "", errHTTP(http.StatusBadRequest, "paths with a .ob1 segment are not allowed", "The .ob1 directory is private ob1 state and is never part of the vault. Other dot folders such as .obsidian are allowed.")
	case err != nil:
		return "", err
	}
	return value, nil
}

// escapePath returns a vault path as it is written in a URL.
func escapePath(vaultPath string) string {
	parts := strings.Split(vaultPath, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

func directChild(prefix string, entry syncengine.Entry) (syncengine.Entry, bool) {
	if prefix == "" {
		if strings.Contains(entry.Path, "/") {
			childName := strings.Split(entry.Path, "/")[0]
			return syncengine.Entry{Path: childName, Folder: true}, true
		}
		return entry, true
	}
	if !strings.HasPrefix(entry.Path, prefix+"/") {
		return syncengine.Entry{}, false
	}
	rest := strings.TrimPrefix(entry.Path, prefix+"/")
	if rest == "" {
		return syncengine.Entry{}, false
	}
	if strings.Contains(rest, "/") {
		childName := strings.Split(rest, "/")[0]
		return syncengine.Entry{Path: prefix + "/" + childName, Folder: true}, true
	}
	return entry, true
}

func dtoFromEntry(entry syncengine.Entry) EntryDTO {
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

func quoteETag(hash string) string {
	return `"` + strings.TrimSpace(hash) + `"`
}

func unquoteETag(etag string) string {
	return strings.Trim(strings.TrimSpace(etag), `"`)
}

func ifMatchContains(header string, etag string) bool {
	bare := unquoteETag(etag)
	if bare == "" {
		return false
	}
	for _, part := range strings.Split(header, ",") {
		candidate := strings.TrimSpace(part)
		if candidate == etag || candidate == bare {
			return true
		}
	}
	return false
}

// inRange returns the value of a parameter, or preset if there is none.
func inRange(value *int, preset int, least int, most int) (int, bool) {
	if value == nil {
		return preset, true
	}
	return *value, *value >= least && *value <= most
}

func errHTTP(status int, message string, hint ...string) httpError {
	httpErr := httpError{status: status, message: message}
	if len(hint) != 0 {
		httpErr.hint = strings.TrimSpace(hint[0])
	}
	return httpErr
}

// tools sets the words for the MCP server. An empty one stays the same.
func (e httpError) tools(message string, hint string) httpError {
	e.toolMessage, e.toolHint = message, hint
	return e
}

func (e httpError) Error() string {
	return e.message
}

const authRejectedHint = "The sync server does not accept the account token of the API. Tell the operator to run `ob1 login` and to restart `ob1 api`; until then only reading works, from the copy of the last sync. Retrying does not help before that."

// fromEngine translates the errors of the sync engine that have a status of
// their own.
func fromEngine(err error) error {
	var (
		renaming    *syncengine.RenameError
		contended   *syncengine.ContendedError
		otherName   *syncengine.OtherNameError
		parent      *syncengine.ParentIsFileError
		tooLarge    *syncengine.TooLargeError
		notReady    *syncengine.NotReadyError
		unknown     *syncengine.UnknownOutcomeError
		notMirrored *syncengine.NotMirroredError
		initial     *syncengine.InitialSyncError
		gone        *syncengine.MirrorGoneError
	)
	switch {
	case errors.As(err, &renaming): // before all others, because it can contain one
		return errRename(renaming)
	case errors.As(err, &contended):
		return httpError{
			status:     http.StatusServiceUnavailable,
			message:    contended.Error(),
			hint:       "Nothing was changed. Somebody is editing the file. Wait for the time in retry_after_seconds and send the same request again.",
			retryAfter: 5 * time.Second,
		}
	case errors.As(err, &otherName):
		return errHTTP(http.StatusConflict, otherName.Error(), "Nothing was changed. If you mean the existing one, GET /api/notes/"+escapePath(otherName.Existing)+" and use exactly that path, with its ETag. If not, choose a name that differs in more than letter case or accents.").
			tools("", "Nothing was changed. If you mean the existing one, use exactly its path, after reading it. If not, choose a name that differs in more than letter case or accents.")
	case errors.As(err, &parent):
		return errHTTP(http.StatusConflict, parent.Error(), "Choose a different path; files cannot contain child paths.")
	case errors.As(err, &tooLarge):
		return errHTTP(http.StatusRequestEntityTooLarge, tooLarge.Error(), "Nothing was sent. The sync server does not take files of this size; write a smaller file.")
	case errors.As(err, &initial):
		out := httpError{
			status:     http.StatusServiceUnavailable,
			message:    initial.Error(),
			toolHint:   "There is no complete copy of the vault yet, so it is not known what exists. Do not conclude that something is missing. Wait for the time in retry_after_seconds and make the same call again; notes_status shows the progress.",
			hint:       "The API has no complete copy of the vault yet, so it cannot tell what exists. Do not conclude that something is missing. Follow the progress with GET /api/status, wait for the time in Retry-After, and send the same request again.",
			retryAfter: initial.RetryAfter,
		}
		if initial.AuthRejected {
			out.hint, out.toolHint = authRejectedHint, ""
		}
		return out
	case errors.As(err, &notReady):
		out := httpError{
			status:     http.StatusServiceUnavailable,
			message:    notReady.Error(),
			hint:       "The file was not changed. Writes are only possible while the API is connected and up to date. Wait for the time in retry_after_seconds and send the same request again.",
			retryAfter: notReady.RetryAfter,
		}
		if notReady.AuthRejected {
			out.hint = "The file was not changed. " + authRejectedHint
		}
		return out
	case errors.As(err, &unknown):
		status := http.StatusBadGateway
		if unknown.Timeout {
			status = http.StatusGatewayTimeout
		}
		// The tools have hints of their own, see mcpTool.unknown.
		return errHTTP(status, unknown.Error(), "Do not repeat the request blindly. Wait about ten seconds for the API to reconnect, then GET the file. If it has your change, or is gone after a DELETE, the write was stored. If it has the old text, or does not exist after a PUT that creates it, send the same request again. If it has other text, somebody else changed it: merge your change and use the ETag of that GET.")
	case errors.As(err, &notMirrored):
		out := httpError{
			status:     http.StatusServiceUnavailable,
			message:    notMirrored.Error(),
			hint:       "The file exists, but the API has no copy of it yet. Nothing was changed. Wait for the time in retry_after_seconds and send the same request again. Do not write this file before reading it succeeds.",
			retryAfter: 2 * time.Second,
		}
		if notMirrored.Problem != "" {
			out.hint = "The file exists, but downloading it failed. The API tries again by itself, at the latest after the time in retry_after_seconds. Do not write this file before reading it succeeds; tell the operator if it stays unavailable."
			out.retryAfter = max(time.Until(notMirrored.RetryAt), out.retryAfter)
		}
		return out
	case errors.As(err, &gone):
		return errMirrorGone(gone)
	case errors.Is(err, syncengine.ErrKeyReused):
		return errHTTP(http.StatusConflict, "the Idempotency-Key was used for another request", "Nothing was changed. Use a new key for each change, and the same key only to repeat exactly the same request.").
			tools("the idempotency_key was used for another call", "Nothing was changed. Use a new key for each change, and the same key only to repeat exactly the same call.")
	case errors.Is(err, syncengine.ErrKeyNotSaved):
		return httpError{
			status:  http.StatusServiceUnavailable,
			message: err.Error(),
			hint:    "Nothing was changed. The API cannot write to its own directory, so after a restart it could not tell that this request was repeated. Tell the operator. Without an Idempotency-Key the change is possible, but then look whether it was stored before you repeat it.",
			// The message has the name of a file of the API.
			toolMessage: "the idempotency_key cannot be recorded",
			toolHint:    "Nothing was changed. The server cannot write its own records, so after a restart it could not tell that this call was repeated. Tell the user. Without idempotency_key the change is possible, but if its outcome is not known then, use read_note to see whether it was stored before you repeat it.",
			retryAfter:  time.Minute,
		}
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return httpError{
			status:     http.StatusServiceUnavailable,
			message:    "the request was cancelled before the change was sent",
			hint:       "The file was not changed. Send the same request again if you still want the change.",
			retryAfter: time.Second,
		}
	case errors.Is(err, syncengine.ErrDamaged):
		return httpError{
			status:     http.StatusServiceUnavailable,
			message:    err.Error(),
			hint:       "The API downloads the file again. Wait briefly and read it again. Do not write this file before reading it succeeds.",
			retryAfter: 2 * time.Second,
		}
	}
	return err
}

func errMirrorGone(gone *syncengine.MirrorGoneError) error {
	return httpError{
		status:      http.StatusServiceUnavailable,
		message:     gone.Error(),
		hint:        "Tell the operator, who has to put the folder with the local copy back. Do not conclude that something is missing, and do not write until this is solved. Retrying helps only after that.",
		retryAfter:  time.Minute,
		toolMessage: "the server has lost its copy of the notes",
		toolHint:    "Tell the user, who has to repair that on the server. Do not conclude that something is missing, and change nothing until this is solved. Retrying helps only after that.",
	}
}

// keepFolders makes an error that takes the place of another one name the folders that
// the write had created before it failed.
func keepFolders(err error, from error) error {
	var had, has *syncengine.CreatedFoldersError
	if err == nil || !errors.As(from, &had) || errors.As(err, &has) {
		return err
	}
	return &syncengine.CreatedFoldersError{Folders: had.Folders, Err: err}
}

const createdFoldersHint = "The parent folders in created_folders were created before that, and stay."

// describe returns what to answer for any error, over REST and MCP.
func describe(err error) httpError {
	out := describeOne(err)
	extra := map[string]any{}
	if out.retryAfter > 0 {
		extra["retry_after_seconds"] = int(math.Ceil(out.retryAfter.Seconds()))
	}
	var created *syncengine.CreatedFoldersError
	if errors.As(err, &created) {
		extra["created_folders"] = created.Folders
		out.hint = strings.TrimSpace(out.hint + " " + createdFoldersHint)
		if out.toolHint != "" {
			out.toolHint += " " + createdFoldersHint
		}
	}
	maps.Copy(extra, out.extra)
	out.extra = extra
	return out
}

func describeOne(err error) httpError {
	var httpErr httpError
	if errors.As(fromEngine(err), &httpErr) {
		return httpErr
	}
	if errors.Is(err, os.ErrNotExist) {
		return errHTTP(http.StatusNotFound, "path does not exist", "Look for the path with GET /api/list?ignore_case=true&regexp=<part of the name>; letter case matters in paths. The note can have been renamed or deleted.").
			tools("", "Look for it with find_notes; letter case matters in paths. The note can have been renamed or deleted.")
	}
	return errHTTP(http.StatusInternalServerError, err.Error(), "The request failed, and repeating it at once will most likely fail again. GET the file to see what is there before you try again, and tell the operator if the error repeats.").
		tools("", "The call failed, and repeating it at once will most likely fail again. Use read_note to see what is there before you try again, and tell the user if the error repeats.")
}

func writeHTTPError(w http.ResponseWriter, err error) {
	httpErr := describe(err)
	if seconds, ok := httpErr.extra["retry_after_seconds"].(int); ok {
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
	}
	writeErrorWith(w, httpErr.status, httpErr.message, httpErr.hint, httpErr.extra)
}

func writeError(w http.ResponseWriter, status int, message string, hint string) {
	writeErrorWith(w, status, message, hint, nil)
}

func writeErrorWith(w http.ResponseWriter, status int, message string, hint string, extra map[string]any) {
	payload := map[string]any{
		"error": strings.TrimSpace(message),
	}
	maps.Copy(payload, extra)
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
		return "Get the bearer token from the API operator or configured environment and send Authorization: Bearer <token> on every request. Never read or modify .ob1/ state directly."
	case http.StatusMethodNotAllowed:
		return "Use GET for /api, /api/status, /api/notes, /api/list, /api/ripgrep, and /api/properties; use PUT or DELETE only with /api/notes/<path>, and POST only with /api/append/<path>, /api/edit/<path>, /api/properties and /api/rename."
	case http.StatusNotFound:
		return "There is no such endpoint. The endpoints are GET /api (the instructions), /api/status, /api/notes/<path>, /api/list, /api/ripgrep (search in the text) and /api/properties (find notes by their properties), PUT and DELETE /api/notes/<path>, and POST /api/append/<path>, /api/edit/<path>, /api/properties (change them) and /api/rename."
	default:
		return ""
	}
}

// writeReply is the reply to a request that would change something. An agent that also
// changes files in the mirror has to find out that this has no effect, so writeJSON adds
// that to the payload.
type writeReply struct {
	http.ResponseWriter
	rejected func() int // the number of changes in the last 24 hours
}

const rejectedToolHint = "Somebody edited files of the server without these tools. That was undone and is not in the notes: make every change with these tools. notes_status lists the files, and the operator has the rejected versions."

const rejectedHint = "Files that were changed directly in the mirror folder were put back as they are in the vault; send changes through this API only. GET /api/status lists them in mirror.foreign_changes, and the operator has the rejected versions."

func setRejected(header http.Header, count int) {
	if count != 0 {
		header.Set("X-Ob1-Rejected-Changes", strconv.Itoa(count))
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	if reply, ok := w.(*writeReply); ok {
		fields, _ := payload.(map[string]any)
		// Again, because the request itself can have found some.
		if count := reply.rejected(); count != 0 && fields != nil {
			setRejected(w.Header(), count)
			fields["rejected_changes"] = map[string]any{"count": count, "hint": rejectedHint}
		}
	}
	body, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		http.Error(w, "encode response", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(append(body, '\n'))
}
