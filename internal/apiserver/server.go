package apiserver

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	"time"

	"github.com/wojas/ob1/internal/remotelist"
	"github.com/wojas/ob1/internal/vaultstore"
)

const (
	authFileName  = "api-auth.json"
	cacheDirName  = "api-cache"
	filesDirName  = "files"
	logsDirName   = "logs"
	configDirName = ".ob1"
	dirPerm       = 0o700
	filePerm      = 0o600
)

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

var errMirrorMismatch = errHTTP(http.StatusServiceUnavailable, "local copy does not match the synchronized version", "Wait briefly and retry the GET. If it repeats, ask the operator to restart the API, which downloads damaged copies again. Do not write this file until a GET succeeds.")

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

func (r *statusRecorder) Write(body []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(body)
	r.bytes += n
	return n, err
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
		started := time.Now()
		recorder := &statusRecorder{ResponseWriter: w}
		defer func() {
			status := recorder.status
			if status == 0 {
				status = http.StatusOK
			}
			s.logger.Info("api request completed", "method", r.Method, "path", r.URL.Path, "status", status, "bytes", recorder.bytes, "duration", time.Since(started))
		}()
		if r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") {
			s.withAuth(s.handleAPI)(recorder, r)
			return
		}
		writeError(recorder, http.StatusNotFound, "not found", "")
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
		ifMatch := r.Header.Get("If-Match")
		ifNoneMatch := strings.TrimSpace(strings.Join(r.Header.Values("If-None-Match"), ","))
		if ifNoneMatch != "" && (ifNoneMatch != "*" || strings.TrimSpace(ifMatch) != "") {
			writeError(w, http.StatusBadRequest, "unsupported If-None-Match", "Send If-None-Match: * without If-Match to create a file only if it does not exist, or If-Match with an ETag to update an existing file.")
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64*1024*1024))
		if err != nil {
			writeError(w, http.StatusBadRequest, "read request body", "Send the raw file bytes as the request body; the maximum accepted size is 64 MiB.")
			return
		}
		etag, err := s.manager.ConditionalPut(r.Context(), vaultPath, body, ifMatch, ifNoneMatch == "*")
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
	if vaultstore.IsStatePath(value) {
		return "", errHTTP(http.StatusBadRequest, "paths with a .ob1 segment are not allowed", "The .ob1 directory is private ob1 state and is never part of the vault. Other dot folders such as .obsidian are allowed.")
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

- New files: ` + "`PUT /api/notes/path.md`" + ` with the raw body. Add ` + "`If-None-Match: *`" + ` to be sure you create it: the API returns ` + "`412`" + ` if the file exists.
- Existing files: first ` + "`GET`" + ` the file, then ` + "`PUT`" + ` with ` + "`If-Match: <etag-from-get>`" + `.
- If ` + "`PUT`" + ` returns ` + "`412`" + `, refetch the file and merge manually before trying again. If the refetch returns ` + "`404`" + `, the note was deleted or renamed: look for it with ` + "`GET /api/list`" + ` and do not recreate it at the old path unless that is what you want.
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
- A path with a ` + "`.ob1`" + ` segment, in any letter case, is always refused. Other dot folders such as ` + "`.obsidian/`" + ` can be read and written; changes there affect the Obsidian apps, so make them only when asked.
`
