package apiserver

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	searchTimeout = 30 * time.Second
	maxMatches    = 1000    // in all files together
	defaultLimit  = 100     // of matches, without the parameter limit
	maxMatchFiles = 10_000  // with files_only
	maxMatchBytes = 4 << 20 // of text in a reply
	maxLineBytes  = 4096    // of text of one match
	maxGlobs      = 20
	maxWarnings   = 20
)

// RipgrepMatch is a matching line, several lines with multiline, or a line around
// one.
type RipgrepMatch struct {
	Path    string `json:"path"`
	Line    int    `json:"line"`
	EndLine int    `json:"end_line,omitempty"` // if there is more than one line
	Column  int    `json:"column,omitempty"`   // of the first match, in bytes, from 1
	Text    string `json:"text"`
	Context bool   `json:"context,omitempty"` // not a match itself
	Cut     bool   `json:"cut,omitempty"`     // the text goes on
	// Base64 has the bytes if they are not UTF-8. Text then has a replacement
	// character for each wrong one.
	Base64 []byte `json:"text_base64,omitempty"`
}

// SearchResult is the reply to GET /api/ripgrep. It has either Matches or Files.
type SearchResult struct {
	Matches []RipgrepMatch `json:"matches,omitzero"`
	Files   []string       `json:"files,omitzero"`
	// Truncated says that there is more, which was not returned.
	Truncated bool     `json:"truncated"`
	Hint      string   `json:"hint,omitempty"` // what to do if truncated
	Warnings  []string `json:"warnings,omitempty"`
}

// search is a request to ripgrep. Nothing in it is ever taken for a flag.
type search struct {
	pattern   string
	path      string // file or folder to search in; empty for everything
	globs     []string
	filesOnly bool
	all       bool // not only Markdown
	hidden    bool

	ignoreCase, fixed, word, multiline bool

	context  int
	maxCount int // per file; 0 for no limit
	limit    int // of matches in all files together, or of files with filesOnly
	maxBytes int // of text in the result; 0 for maxMatchBytes
}

func (s *Server) handleRipgrep(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "")
		return
	}
	query, err := parseSearch(r)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	result, err := s.manager.search(r.Context(), query)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func parseSearch(r *http.Request) (search, error) {
	params := newParams(r, "q", "path", "glob", "files_only", "all", "hidden", "ignore_case", "fixed", "word", "multiline", "context", "max_count", "limit")
	query := search{
		pattern:    params.one("q"),
		globs:      params.values["glob"],
		filesOnly:  params.bool("files_only"),
		all:        params.bool("all"),
		hidden:     params.bool("hidden"),
		ignoreCase: params.bool("ignore_case"),
		fixed:      params.bool("fixed"),
		word:       params.bool("word"),
		multiline:  params.bool("multiline"),
	}
	context, maxCount, limit := params.int("context"), params.int("max_count"), params.int("limit")
	query.path = params.one("path")
	if params.err != nil {
		return search{}, params.err
	}
	return query, query.check(context, maxCount, limit)
}

// check validates everything that comes from the client, and sets the numbers, for which
// nil means the default.
func (q *search) check(context *int, maxCount *int, limit *int) (err error) {
	if q.pattern == "" {
		return errHTTP(http.StatusBadRequest, "q is required", "Pass the search text in q. Do not pass ripgrep flags there; use the documented query parameters instead.").
			tools("query is empty", "Give the text to search for in query.")
	}
	if strings.ContainsRune(q.pattern, 0) {
		return errHTTP(http.StatusBadRequest, "q has a NUL byte", "Search for text.").tools("query has a NUL byte", "")
	}
	if q.path != "" {
		if q.path, err = validateVaultPath(q.path, false); err != nil {
			return err
		}
	}
	if len(q.globs) > maxGlobs {
		return errHTTP(http.StatusBadRequest, fmt.Sprintf("more than %d globs", maxGlobs), "Use fewer globs, or path to search in one folder.")
	}
	for _, glob := range q.globs {
		if strings.TrimLeft(glob, "!") == "" || len(glob) > 500 || strings.ContainsFunc(glob, func(c rune) bool { return c < 0x20 || c == 0x7f }) {
			return errHTTP(http.StatusBadRequest, "invalid glob", "Send a glob such as projects/** or *.canvas, or !archive/** to leave files out. Repeat the parameter for more than one.").
				tools("", "Give a glob such as projects/**, or !archive/** to leave files out.")
		}
	}
	var ok bool
	if q.context, ok = inRange(context, 0, 0, 5); !ok {
		return errHTTP(http.StatusBadRequest, "context must be between 0 and 5", "Retry with context set to an integer from 0 through 5.")
	}
	if q.maxCount, ok = inRange(maxCount, 0, 1, 1000); !ok {
		return errHTTP(http.StatusBadRequest, "max_count must be between 1 and 1000", "Retry with max_count set to an integer from 1 through 1000.")
	}
	preset := defaultLimit
	if q.filesOnly {
		preset = maxMatchFiles
	}
	if q.limit, ok = inRange(limit, preset, 1, maxMatches); !ok {
		return errHTTP(http.StatusBadRequest, "limit must be between 1 and 1000", "Retry with limit set to an integer from 1 through 1000. For more, search in one folder after the other with path.").
			tools("", "Retry with limit set to an integer from 1 through 1000. For more, search in one folder after the other.")
	}
	return nil
}

// args returns the arguments of rg. The values of the client are the pattern and
// the path, which come after "--", and globs, which are part of an argument that
// starts with "--glob=".
func (q *search) args() []string {
	args := []string{
		"--json", "--no-config", "--sort=path",
		// Nothing in the vault or around the mirror may hide notes.
		"--no-ignore",
	}
	for _, option := range []struct {
		set  bool
		flag string
	}{
		{q.hidden, "--hidden"},
		{q.ignoreCase, "--ignore-case"},
		{q.fixed, "--fixed-strings"},
		{q.word, "--word-regexp"},
		{q.multiline, "--multiline"},
		// A note is text, also if it has a NUL byte. Of other files, rg skips the
		// binary ones.
		{!q.all, "--text"},
	} {
		if option.set {
			args = append(args, option.flag)
		}
	}
	switch {
	case q.filesOnly:
		args = append(args, "--max-count=1")
	case q.maxCount > 0:
		args = append(args, "--max-count="+strconv.Itoa(q.maxCount))
	}
	if q.context > 0 && !q.filesOnly {
		args = append(args, "--context="+strconv.Itoa(q.context))
	}
	// rg searches what matches any of the globs, so *.md cannot be combined with
	// those of the client. That is why wants looks at each file, too.
	if !q.all && !slices.ContainsFunc(q.globs, func(glob string) bool { return !strings.HasPrefix(glob, "!") }) {
		args = append(args, "--glob=*.[mM][dD]")
	}
	for _, glob := range q.globs {
		args = append(args, "--glob="+glob)
	}
	// The last glob that matches wins. rg takes --iglob after every --glob, so that
	// would not do.
	args = append(args, "--glob=!.[oO][bB]1", "--glob=!.ob1-tmp-*", "--glob=!.ob1-probe-*", "--glob=!.ob1-aside-*")
	// The "./" keeps rg from reading "-" as standard input.
	return append(args, "--", q.pattern, "./"+q.path)
}

// wants reports whether a file of the vault is to be searched, apart from globs.
func (q *search) wants(vaultPath string) bool {
	if !q.all && !strings.EqualFold(path.Ext(vaultPath), ".md") {
		return false
	}
	rest := vaultPath
	if q.path != "" {
		if vaultPath == q.path {
			return true
		}
		var inside bool
		if rest, inside = strings.CutPrefix(vaultPath, q.path+"/"); !inside {
			return false
		}
	}
	// A hidden folder that path names is meant to be searched.
	return q.hidden || !strings.HasPrefix(rest, ".") && !strings.Contains(rest, "/.")
}

func (m *Manager) search(ctx context.Context, query search) (*SearchResult, error) {
	if err := m.Searchable(); err != nil {
		return nil, err
	}
	rg, err := findRipgrep()
	if err != nil {
		return nil, errHTTP(http.StatusServiceUnavailable, "search is not available: "+err.Error(), "Tell the operator to install ripgrep, so that rg is in the PATH of the API. Until then, use GET /api/list?regexp=... to find notes by path, and GET to read them.").
			tools("", "Tell the user that ripgrep has to be installed, so that rg is in the PATH of ob1 api. Until then, use find_notes and read_note.")
	}
	result := &SearchResult{}
	if query.filesOnly {
		result.Files = []string{}
	} else {
		result.Matches = []RipgrepMatch{}
	}

	absent, mirrored, err := m.findScope(&query, errHTTP(http.StatusNotFound, "path does not exist", "Letter case matters in path. Call GET /api/list?ignore_case=true&regexp=... to find the folder or file to search in, or leave path out to search everything.").
		tools("folder does not exist", "Letter case matters. Use find_notes to look for the folder, or leave folder out to search everything."))
	if err != nil {
		return nil, err
	}
	m.warnUnsearched(&query, absent, result)
	if !mirrored {
		return result, nil
	}
	err = m.runRipgrep(ctx, rg, &query, result)
	if result.Truncated {
		result.Hint = "There is more than this. Narrow the search with path, glob, word=true or a more specific q, or send files_only=true to see which files match."
		if !query.filesOnly && query.limit < maxMatches {
			result.Hint += " limit=N returns up to 1000 matches."
		}
	}
	return result, err
}

// findScope makes query.path exact, and returns the files to search in that something removed
// from the mirror, and whether the mirror has anything at query.path. unknown is the error for
// a path that does not exist.
func (m *Manager) findScope(query *search, unknown error) (absent []string, mirrored bool, err error) {
	mirrored = true
	if query.path != "" {
		if query.path, mirrored, err = m.engine.Find(query.path); errors.Is(err, os.ErrNotExist) {
			return nil, false, unknown
		} else if err != nil {
			return nil, false, err
		}
	}
	absent, err = m.engine.Absent(query.wants)
	if err != nil {
		return nil, false, err
	}
	if !mirrored && len(absent) != 0 {
		return nil, false, httpError{
			status:     http.StatusServiceUnavailable,
			message:    fmt.Sprintf("the local copy of %q is missing, so it cannot be searched", query.path),
			hint:       "Do not conclude that nothing matches. The API restores the copy now. Wait for the time in retry_after_seconds and send the same request again.",
			retryAfter: 2 * time.Second,
		}
	}
	return absent, mirrored, nil
}

// findRipgrep never returns a program in the current directory.
func findRipgrep() (string, error) {
	return exec.LookPath("rg")
}

const (
	notDownloaded = "not searched, because they are not downloaded"
	seeStatus     = "; see mirror.pending and mirror.unavailable in the status"
	notThere      = "not searched, because something removed their local copies; the API restores them now, so search again in a few seconds"
)

// warnUnsearched names the files that ripgrep cannot find. absent is what
// syncengine.Engine.Absent returned.
func (m *Manager) warnUnsearched(query *search, absent []string, result *SearchResult) {
	collisions, missing := m.engine.Unsearched()
	for _, group := range []struct {
		paths []string
		why   string
	}{
		{collisions, "not searched, because the filesystem of the API cannot keep their names next to similar ones; reading them works"},
		{missing, notDownloaded + seeStatus},
		{absent, notThere},
	} {
		var paths []string
		for _, vaultPath := range group.paths {
			if query.wants(vaultPath) {
				paths = append(paths, vaultPath)
			}
		}
		if len(paths) == 0 {
			continue
		}
		result.Warnings = append(result.Warnings, group.why+": "+firstNames(paths))
	}
}

// firstNames is for a warning.
func firstNames(paths []string) string {
	slices.Sort(paths)
	names := strings.Join(paths[:min(len(paths), 5)], ", ")
	if more := len(paths) - 5; more > 0 {
		names += fmt.Sprintf(" and %d more", more)
	}
	return names
}

func (m *Manager) runRipgrep(ctx context.Context, rg string, query *search, result *SearchResult) error {
	ctx, cancel := context.WithTimeout(ctx, m.searchTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, rg, query.args()...)
	cmd.Dir = m.engine.FilesDir()
	cmd.WaitDelay = 5 * time.Second
	var stderr limitedBuffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	finished, readErr := false, err
	if err == nil {
		finished, readErr = m.readMatches(stdout, query, result)
	}
	timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
	if !finished && !errors.Is(readErr, io.EOF) {
		cancel() // there is more, but nobody wants it
	}
	var waitErr error
	if err == nil {
		waitErr = cmd.Wait()
	}

	switch {
	case timedOut && !finished:
		result.Truncated = true
		result.Warnings = append(result.Warnings, fmt.Sprintf("the search was stopped after %s; search in one folder, or for something simpler", m.searchTimeout))
		return nil
	case result.Truncated:
		return nil
	}
	messages := stderr.lines()
	var exit *exec.ExitError
	errors.As(waitErr, &exit)
	if finished {
		// 1 means that nothing matched, 2 that some files could not be read.
		if waitErr == nil || exit != nil && exit.ExitCode() == 1 {
			return nil
		}
		if len(messages) > maxWarnings {
			messages = append(messages[:maxWarnings], "...")
		}
		result.Warnings = append(result.Warnings, messages...)
		return nil
	}
	message := strings.Join(messages, "\n")
	if exit != nil && exit.ExitCode() == 2 && (strings.Contains(message, "regex") || strings.Contains(message, "glob")) {
		hint := "Fix the pattern in q, or send fixed=true to search for it literally. The syntax is that of Rust regular expressions, without look-around and backreferences."
		switch {
		case strings.Contains(message, "glob"):
			hint = "Fix the glob. Examples are projects/**, *.canvas and !archive/**."
		case strings.Contains(message, `\n`) && !query.multiline:
			hint = "Send multiline=true to search for text that spans lines."
		}
		toolHint := "Fix query, or set fixed to search for it literally. The syntax is that of Rust regular expressions, without look-around and backreferences."
		switch {
		case strings.Contains(message, "glob"):
			toolHint = "" // the same
		case strings.Contains(message, `\n`):
			toolHint = "Search for text within one line. Matches across lines are not possible."
		}
		return errHTTP(http.StatusBadRequest, message, hint).tools("", toolHint)
	}
	return errHTTP(http.StatusInternalServerError, strings.TrimSpace(fmt.Sprintf("ripgrep failed: %v\n%s", errors.Join(readErr, waitErr), message)), "Retry the search. If it fails again, tell the operator, and use GET /api/list and GET /api/notes/<path> to look for the text.").
		tools("", "Search again. If it fails again, tell the user, and use find_notes and read_note to look for the text.")
}

// rgText is text in the output of rg, which can be any bytes.
type rgText struct {
	Text  *string `json:"text"`
	Bytes []byte  `json:"bytes"`
}

func (t rgText) bytes() []byte {
	if t.Text != nil {
		return []byte(*t.Text)
	}
	return t.Bytes
}

type rgEvent struct {
	Type string `json:"type"`
	Data struct {
		Path       rgText `json:"path"`
		Lines      rgText `json:"lines"`
		LineNumber int    `json:"line_number"`
		Submatches []struct {
			Start int `json:"start"`
		} `json:"submatches"`
		BinaryOffset *int64 `json:"binary_offset"`
	} `json:"data"`
}

// readMatches adds what rg finds to result. It reports true if it has read
// everything, and stops as soon as the result is full. Whatever is in the mirror
// but not in the vault is left out: temporary files, and those of others.
func (m *Manager) readMatches(output io.Reader, query *search, result *SearchResult) (finished bool, err error) {
	reader := bufio.NewReaderSize(output, 64<<10)
	var current string // the file that rg is at; empty if it is not wanted
	var found []RipgrepMatch
	matches, size := 0, 0
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			return false, err // the summary did not come
		}
		var event rgEvent
		if err := json.Unmarshal(line, &event); err != nil {
			return false, err
		}
		switch event.Type {
		case "summary":
			return true, nil
		case "begin":
			current, found = "", nil
			name := strings.TrimPrefix(string(event.Data.Path.bytes()), "./")
			if vaultPath, ok := m.engine.MirrorPath(name); ok && query.wants(vaultPath) {
				current = vaultPath
			}
		case "match", "context":
			if current == "" {
				continue
			}
			match := newMatch(current, &event)
			if !match.Context {
				if matches == query.limit && !query.filesOnly {
					result.Matches = append(result.Matches, found...)
					result.Truncated = true
					return false, nil
				}
				matches++
			}
			size += len(match.Text) + len(match.Base64)
			if size > cmp.Or(query.maxBytes, maxMatchBytes) && !query.filesOnly {
				result.Matches = append(result.Matches, found...)
				result.Truncated = true
				return false, nil
			}
			found = append(found, match)
		case "end":
			if current == "" || len(found) == 0 || event.Data.BinaryOffset != nil {
				continue
			}
			if !query.filesOnly {
				result.Matches = append(result.Matches, found...)
				continue
			}
			if len(result.Files) == query.limit {
				result.Truncated = true
				return false, nil
			}
			result.Files = append(result.Files, current)
		}
	}
}

func newMatch(vaultPath string, event *rgEvent) RipgrepMatch {
	body := bytes.TrimSuffix(event.Data.Lines.bytes(), []byte("\n"))
	match := RipgrepMatch{Path: vaultPath, Line: event.Data.LineNumber, Context: event.Type == "context"}
	if breaks := bytes.Count(body, []byte("\n")); breaks != 0 {
		match.EndLine = match.Line + breaks
	}
	if !match.Context {
		match.Column = 1
		if len(event.Data.Submatches) != 0 {
			match.Column = event.Data.Submatches[0].Start + 1
		}
	}
	valid := utf8.Valid(body)
	if len(body) > maxLineBytes {
		match.Cut = true
		body = body[:maxLineBytes]
		for valid && !utf8.Valid(body) {
			body = body[:len(body)-1] // not in the middle of a character
		}
	}
	if !valid {
		match.Base64 = bytes.Clone(body)
	}
	match.Text = strings.ToValidUTF8(string(body), "\ufffd")
	return match
}

// limitedBuffer keeps the beginning of the error messages.
type limitedBuffer struct {
	buf bytes.Buffer
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := 64<<10 - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

func (b *limitedBuffer) lines() []string {
	var out []string
	for line := range strings.Lines(b.buf.String()) {
		line = strings.TrimPrefix(strings.TrimRight(line, "\r\n"), "rg: ")
		line = strings.TrimPrefix(line, "./")
		if strings.TrimSpace(line) != "" && !strings.HasPrefix(line, "No files were searched") {
			out = append(out, line)
		}
	}
	return out
}
