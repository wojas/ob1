package apiserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/wojas/ob1/internal/syncengine"
)

// Results go into the context of an agent, so they are smaller than those of the REST API.
const (
	maxFound       = 200      // paths from find_notes
	maxSearchBytes = 48 << 10 // of text from search_notes
	maxReadLines   = 2000     // from read_note, without limit
	maxReadBytes   = 64 << 10 // from read_note
	maxImageBytes  = 2 << 20  // from read_note
	maxNoteBytes   = 8 << 20  // read_note loads all of a note, to be sure that it is the version it reports
)

type findInput struct {
	Regexp string `json:"regexp,omitempty" jsonschema:"Go regular expression for the path, ignoring letter case"`
	Folder string `json:"folder,omitempty"`
	Glob   string `json:"glob,omitempty" jsonschema:"such as *.pdf or photos/**"`
	Sizes  bool   `json:"sizes,omitempty" jsonschema:"show the size of .md files too"`
}

type searchInput struct {
	Query   string `json:"query"`
	Fixed   bool   `json:"fixed,omitempty" jsonschema:"query is literal text"`
	Folder  string `json:"folder,omitempty"`
	Glob    string `json:"glob,omitempty" jsonschema:"such as daily/** or !archive/**"`
	Context *int   `json:"context,omitempty" jsonschema:"lines around each match, 0-5"`
	Limit   *int   `json:"limit,omitempty" jsonschema:"matches, 1-1000, default 100"`
}

type queryInput struct {
	Folder  string         `json:"folder,omitempty"`
	Glob    string         `json:"glob,omitempty" jsonschema:"such as daily/** or !archive/**"`
	Where   map[string]any `json:"where,omitempty" jsonschema:"property: value, or a list for any of these values"`
	Not     map[string]any `json:"not,omitempty" jsonschema:"like where, leaves out the notes that match"`
	Has     []string       `json:"has,omitempty" jsonschema:"properties that must not be empty"`
	Missing []string       `json:"missing,omitempty" jsonschema:"properties that must be absent or empty"`
	Fields  []string       `json:"fields,omitempty" jsonschema:"properties to show, default all"`
	Limit   *int           `json:"limit,omitempty" jsonschema:"notes, 1-1000, default 100"`
}

type readInput struct {
	Path   string `json:"path"`
	Offset *int   `json:"offset,omitempty" jsonschema:"first line, from 1"`
	Limit  *int   `json:"limit,omitempty" jsonschema:"number of lines"`
}

type appendInput struct {
	Path      string `json:"path"`
	Text      string `json:"text"`
	MustExist bool   `json:"must_exist,omitempty" jsonschema:"do not create the note"`
	Key       string `json:"idempotency_key,omitempty"`
}

type editInput struct {
	Path string `json:"path"`
	Old  string `json:"old"`
	New  string `json:"new"`
	Key  string `json:"idempotency_key,omitempty"`
}

type setInput struct {
	Path   string         `json:"path"`
	Set    map[string]any `json:"set,omitempty" jsonschema:"property: string, number, boolean or list of these"`
	Remove []string       `json:"remove,omitempty" jsonschema:"properties to take out"`
}

type createInput struct {
	Path string `json:"path"`
	Text string `json:"text"`
}

type replaceInput struct {
	Path    string `json:"path"`
	Text    string `json:"text" jsonschema:"the complete new text"`
	Version string `json:"version"`
}

type renameInput struct {
	From    string `json:"from"`
	To      string `json:"to" jsonschema:"complete new path"`
	Version string `json:"version"`
}

type deleteInput struct {
	Path    string `json:"path"`
	Version string `json:"version,omitempty" jsonschema:"required for a file"`
}

func (s *Server) addTools(server *mcp.Server) {
	m := s.manager
	addTool(s, server, reads("find_notes", "Find notes, other files and folders by name. Without regexp and glob, lists everything in folder. Folders end with a slash. Files other than .md show their size."), m.toolFind)
	addTool(s, server, reads("search_notes", "Search in the text of Markdown notes, line by line. query is a Rust regular expression, unless fixed is set. Letter case matters: start query with (?i) to ignore it."), m.toolSearch)
	addTool(s, server, reads("query_notes", `List the .md notes whose properties (YAML frontmatter) match all conditions, and show the properties. Example: {"where": {"status": ["reading", "next"], "tags": "book"}, "missing": ["rating"], "fields": ["author"]}. A list matches if one of its elements is equal. Letter case does not matter. A link matches by its target, note name or alias. Not possible: ranges of dates or numbers, tags in the text (use search_notes).`), m.toolQuery)
	addTool(s, server, reads("read_note", "Read a note. Also returns its version, which other tools need, and says if there is more to read with offset. Shows PNG, JPEG, GIF and WebP images of up to 2 MiB. For other files that are not text, use get_download_url."), m.toolRead)
	addTool(s, server, changes("append_to_note", "Add text at the end of a note, on a new line. Creates the note if needed. A repeated call adds the text again, unless both have the same idempotency_key (any unique text).", false, false, ""), m.toolAppend)
	addTool(s, server, changes("edit_note", "Replace old by new in a note. old must be in the note exactly once, with the same spaces and line breaks: include text around it if needed. An empty new deletes old. idempotency_key (any unique text) makes it safe to repeat the call.", true, false, ""), m.toolEdit)
	addTool(s, server, changes("set_properties", `Set or remove properties (YAML frontmatter) of a note, and leave everything else in it as it is. Example: {"path": "books/a.md", "set": {"status": "done", "tags": ["book", "poetry"]}, "remove": ["rating"]}. A list replaces the whole list. Safe to repeat. Refuses what it cannot change safely, such as nested properties and values on several lines: use edit_note for those.`, true, true, ""), m.toolSet)
	addTool(s, server, changes("create_note", "Create a note, and its folders. Never replaces an existing note.", false, true,
		"Wait about ten seconds, then use read_note. If the note has your text, it was stored. If it does not exist, make the same call again. If it has other text, somebody else created it: do not replace that."), m.toolCreate)
	addTool(s, server, changes("replace_note", "Replace the whole text of a note. Prefer edit_note or append_to_note, which cannot lose the rest of it. version is from read_note, after reading all of the note; refused if the note has changed since.", true, true,
		"Wait about ten seconds, then use read_note. If the note has your text, it was stored. If it still has the old version, make the same call again. If it has other text, somebody else changed it: make your change to that text."), m.toolReplace)
	addTool(s, server, changes("rename_note", "Rename or move one file. version is from read_note. An existing target is refused. Links in other notes are NOT updated: find them with search_notes.", true, true, ""), m.toolRename)
	addTool(s, server, changes("delete_note", "Delete a file. version is from read_note: look at the text first. Without version, deletes an empty folder.", true, true,
		"Wait about ten seconds, then look for it with find_notes. If it is gone, it was deleted. If it is still there, delete it again only if it has the same version."), m.toolDelete)
	s.addTransferTools(server)
	addTool(s, server, reads("notes_status", "Show whether the notes are up to date, what may be changed, and files that were edited without these tools."), m.toolStatus)
}

func (m *Manager) toolFind(_ context.Context, in findInput) (answer, error) {
	entries, err := m.findFiles(in.Folder, strings.TrimSpace(in.Regexp), in.Glob)
	if err != nil {
		return answer{}, err
	}
	if len(entries) == 0 {
		return answer{text: "Nothing found."}, nil
	}
	var lines []string
	if len(entries) > maxFound {
		lines = append(lines, fmt.Sprintf("INCOMPLETE: only the first %d of %d. Use a more specific regexp, or folder.", maxFound, len(entries)))
		entries = entries[:maxFound]
	}
	for _, entry := range entries {
		if entry.Type == "folder" {
			entry.Path += "/"
		} else if in.Sizes || !strings.EqualFold(path.Ext(entry.Path), ".md") {
			entry.Path += "  " + shortSize(entry.Size)
		}
		lines = append(lines, entry.Path)
	}
	return answer{text: strings.Join(lines, "\n")}, nil
}

func (m *Manager) toolSearch(ctx context.Context, in searchInput) (answer, error) {
	query := search{pattern: in.Query, fixed: in.Fixed, path: in.Folder, maxBytes: maxSearchBytes}
	if in.Glob != "" {
		query.globs = []string{in.Glob}
	}
	if err := query.check(in.Context, nil, in.Limit); err != nil {
		return answer{}, err
	}
	result, err := m.search(ctx, query)
	if err != nil {
		return answer{}, err
	}
	var lines []string
	if result.Truncated {
		lines = append(lines, "INCOMPLETE: there is more than this. Search for something more specific, or in one folder, or set a higher limit.")
	}
	lines = append(lines, m.warningLines(result.Warnings)...)
	if len(result.Matches) == 0 {
		lines = append(lines, "No matches.")
	}
	for i, match := range result.Matches {
		if i > 0 && query.context > 0 {
			if before := result.Matches[i-1]; before.Path != match.Path || before.Line+1 != match.Line {
				lines = append(lines, "--")
			}
		}
		mark := ":"
		if match.Context {
			mark = "-"
		}
		line := fmt.Sprintf("%s%s%d%s %s", match.Path, mark, match.Line, mark, strings.TrimSuffix(match.Text, "\r"))
		if match.Cut {
			line += " [the line goes on]"
		}
		lines = append(lines, line)
	}
	return answer{text: strings.Join(lines, "\n")}, nil
}

func (m *Manager) warningLines(warnings []string) []string {
	var lines []string
	for _, warning := range warnings {
		if strings.HasPrefix(warning, notDownloaded) {
			_, paths, _ := strings.Cut(warning, ": ")
			warning = notDownloaded + " (notes_status says why): " + paths
		}
		lines = append(lines, "Warning: "+m.withoutPlaces(warning))
	}
	return lines
}

func (m *Manager) toolQuery(ctx context.Context, in queryInput) (answer, error) {
	query := noteQuery{scope: search{path: in.Folder}, has: in.Has, missing: in.Missing, fields: in.Fields, maxBytes: maxSearchBytes}
	var err error
	if query.where, err = conditionsOf("where", in.Where); err != nil {
		return answer{}, err
	}
	if query.not, err = conditionsOf("not", in.Not); err != nil {
		return answer{}, err
	}
	if err := query.check(in.Glob, in.Limit); err != nil {
		return answer{}, err
	}
	result, err := m.queryNotes(ctx, query)
	if err != nil {
		return answer{}, err
	}
	var lines []string
	if result.Truncated {
		lines = append(lines, "INCOMPLETE: there can be more notes than these. Use folder, glob or more conditions, show fewer properties with fields, or set a higher limit.")
	}
	lines = append(lines, m.warningLines(result.Warnings)...)
	if len(result.Notes) == 0 {
		lines = append(lines, "No notes match.")
	}
	for _, note := range result.Notes {
		lines = append(lines, note.text)
	}
	return answer{text: strings.Join(lines, "\n")}, nil
}

func (m *Manager) toolRead(_ context.Context, in readInput) (answer, error) {
	vaultPath, err := validateVaultPath(in.Path, false)
	if err != nil {
		return answer{}, err
	}
	var kind, reason string // of a file that is not read
	file, err := m.ReadFileIf(vaultPath, func(path string, size int64) bool {
		kind, reason = notShown(path, size)
		return reason == ""
	})
	if errors.Is(err, os.ErrNotExist) && m.isFolder(vaultPath) {
		err = errHTTP(http.StatusConflict, "path is a folder", "find_notes with folder lists what is in it.")
	}
	if err != nil {
		return answer{}, err
	}
	head := []string{"path: " + file.Path, "version: " + file.Hash}
	size := fmt.Sprintf("size: %d bytes", file.Size)
	if reason != "" {
		if kind != "" {
			head = append(head, "type: "+kind)
		}
		return answer{text: strings.Join(append(head, size, reason), "\n")}, nil
	}
	if kind, image := fileType(file.Body); kind != "" {
		head = append(head, "type: "+kind, size)
		out := answer{}
		switch {
		case !image:
			head = append(head, notTextReason)
		case len(file.Body) > maxImageBytes: // without the extension of one
			head = append(head, bigImageReason)
		default:
			out.image = &mcp.ImageContent{Data: file.Body, MIMEType: kind}
		}
		out.text = strings.Join(head, "\n")
		return out, nil
	}

	part, err := cutLines(file.Body, in.Offset, in.Limit)
	if err != nil {
		return answer{}, err
	}
	if part.first > 1 || part.last < part.total || part.lineCut {
		note := fmt.Sprintf("PART of the note: lines %d to %d of %d.", part.first, part.last, part.total)
		if part.last < part.total {
			note += fmt.Sprintf(" Go on with offset %d.", part.last+1)
		}
		if part.lineCut {
			note += fmt.Sprintf(" Line %d is too long and was cut. get_download_url gives you the whole file.", part.last)
		}
		head = append(head, note+" Never use a part as the text for replace_note.")
	}
	if bytes.Contains(part.text, []byte("\r\n")) {
		head = append(head, `The lines end with \r\n. old and new of edit_note need that too.`)
	}
	if len(file.Body) == 0 {
		return answer{text: strings.Join(append(head, "The note is empty."), "\n")}, nil
	}
	return answer{text: strings.Join(append(head, "text:", string(part.text)), "\n")}, nil
}

const (
	notTextReason  = "This file is not text. Use get_download_url to get it."
	bigImageReason = "This image is larger than 2 MiB. Use get_download_url to get it."
)

// mediaTypes has the types of the attachments that Obsidian knows, by extension.
var mediaTypes = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp",
	".avif": "image/avif", ".bmp": "image/bmp", ".pdf": "application/pdf",
	".flac": "audio/flac", ".m4a": "audio/mp4", ".mp3": "audio/mpeg", ".ogg": "audio/ogg", ".wav": "audio/wav",
	".3gp": "video/3gpp", ".mkv": "video/x-matroska", ".mov": "video/quicktime", ".mp4": "video/mp4", ".ogv": "video/ogg", ".webm": "video/webm",
}

// notShown decides from the name and the size of a file whether its content is not
// returned in any case, so that it is not read. reason is empty if it has to be read.
func notShown(vaultPath string, size int64) (kind string, reason string) {
	kind = mediaTypes[strings.ToLower(path.Ext(vaultPath))]
	switch {
	case canShow(kind) && size > maxImageBytes:
		return kind, bigImageReason
	case kind != "" && !canShow(kind):
		return kind, notTextReason
	case size > maxNoteBytes:
		return kind, fmt.Sprintf("This file is too large for this tool: it has %d bytes, the limit is %d. Nothing of it was read. If it is a note, search_notes finds lines in it. get_download_url gives you the whole file. Do not use replace_note on it.", size, maxNoteBytes)
	}
	return kind, ""
}

func canShow(kind string) bool {
	switch kind {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return true
	}
	return false
}

// fileType returns the media type of a file that is not text, or "", and whether it is an
// image that can be shown. An image can be valid UTF-8, but then it has a NUL byte.
func fileType(body []byte) (kind string, image bool) {
	if utf8.Valid(body) && bytes.IndexByte(body, 0) < 0 {
		return "", false
	}
	kind = http.DetectContentType(body)
	if canShow(kind) {
		return kind, true
	}
	if utf8.Valid(body) {
		return "", false
	}
	if strings.HasPrefix(kind, "text/") { // a guess, from the first bytes only
		kind = "application/octet-stream"
	}
	return kind, false
}

// textPart is a part of a text. first and last are line numbers from 1.
type textPart struct {
	text               []byte
	first, last, total int
	lineCut            bool // the last line goes on
}

// cutLines returns complete lines, as many as fit in maxReadBytes. If not even one does,
// that is cut.
func cutLines(body []byte, offset *int, limit *int) (textPart, error) {
	total := bytes.Count(body, []byte("\n"))
	if len(body) != 0 && !bytes.HasSuffix(body, []byte("\n")) {
		total++
	}
	first, ok := inRange(offset, 1, 1, max(total, 1))
	if !ok {
		return textPart{}, errHTTP(http.StatusBadRequest, "there is no such line", fmt.Sprintf("offset is the first line to read, counted from 1. The note has %d lines.", total))
	}
	count, ok := inRange(limit, maxReadLines, 1, math.MaxInt)
	if !ok {
		return textPart{}, errHTTP(http.StatusBadRequest, "limit must be at least 1", "Give the number of lines to read, or leave limit out.")
	}
	for range first - 1 {
		body = body[bytes.IndexByte(body, '\n')+1:]
	}
	out := textPart{first: first, last: first - 1, total: total}
	size := 0
	for size < len(body) && out.last-first+1 < count {
		end := bytes.IndexByte(body[size:], '\n') + 1
		if end == 0 {
			end = len(body) - size
		}
		if size+end > maxReadBytes {
			if size == 0 {
				for size = maxReadBytes; !utf8.RuneStart(body[size]); {
					size--
				}
				out.last++
				out.lineCut = true
			}
			break
		}
		size += end
		out.last++
	}
	out.text = body[:size]
	return out, nil
}

const mergedToolHint = "Another device changed this note at the same moment. Your change was made again on top of that version. Use read_note if you need the text as it is now."

// stored describes a file that the server has stored. merged is explained in
// syncengine.AppendResult.
func stored(what string, result syncengine.PutResult, repeated bool, merged bool) answer {
	out := answer{text: what + " " + result.Path + "\nversion: " + result.Hash}
	if repeated {
		out.text += "\nAn earlier call with this idempotency_key has already made the change. It was not made again. The version is the one of that call: the note can have changed since."
	}
	if result.MirrorPending {
		out.text += "\n" + pendingHint
	}
	if merged {
		out.text += "\nmerged_with_concurrent_change: " + mergedToolHint
	}
	if over := result.Overwrote; over != nil {
		out.addOverwrote(over, overwroteHint(over, result.Path))
	}
	return out
}

// addOverwrote says that a change has replaced a version of another device.
func (a *answer) addOverwrote(over *syncengine.Overwritten, hint string) {
	a.text += fmt.Sprintf("\noverwrote: %s (Device %q, %s.)", hint, over.Device, over.Time.Format(time.RFC3339))
}

func (m *Manager) toolAppend(ctx context.Context, in appendInput) (answer, error) {
	result, err := m.Append(ctx, in.Path, []byte(in.Text), syncengine.AppendOptions{MustExist: in.MustExist, Key: in.Key}, "", NeedText)
	if err != nil {
		return answer{}, err
	}
	what := "Appended to"
	if result.Created {
		what = "Created"
	}
	return stored(what, result.PutResult, result.Repeated, result.Merged), nil
}

func (m *Manager) toolEdit(ctx context.Context, in editInput) (answer, error) {
	result, err := m.Edit(ctx, in.Path, in.Old, in.New, EditOptions{Key: in.Key, Need: NeedText})
	if err != nil {
		return answer{}, err
	}
	return stored("Edited", result.PutResult, result.Repeated, result.Merged), nil
}

func (m *Manager) toolSet(ctx context.Context, in setInput) (answer, error) {
	result, changes, err := m.SetProperties(ctx, in.Path, in.Set, in.Remove, "")
	if err != nil {
		return answer{}, err
	}
	if result.Unchanged {
		return stored("Nothing to change: the properties are as asked already in", result.PutResult, false, false), nil
	}
	out := stored("Changed", result.PutResult, false, result.Merged)
	if len(changes) != 0 {
		out.text += "\n" + strings.Join(changes, "\n")
	}
	return out, nil
}

func (m *Manager) toolCreate(ctx context.Context, in createInput) (answer, error) {
	result, err := m.ConditionalPut(ctx, in.Path, []byte(in.Text), "", true, NeedText)
	if err != nil {
		return answer{}, err
	}
	return stored("Created", result, false, false), nil
}

func (m *Manager) toolReplace(ctx context.Context, in replaceInput) (answer, error) {
	if strings.TrimSpace(in.Version) == "" {
		// Without a version, ConditionalPut would create a note that does not exist.
		if _, err := m.changePath(in.Path); err != nil {
			return answer{}, err
		}
		return answer{}, errVersionRequired()
	}
	result, err := m.ConditionalPut(ctx, in.Path, []byte(in.Text), in.Version, false, NeedText)
	if err != nil {
		return answer{}, err
	}
	return stored("Replaced", result, false, false), nil
}

func (m *Manager) toolRename(ctx context.Context, in renameInput) (answer, error) {
	result, err := m.Rename(ctx, in.From, in.To, false, in.Version)
	if err != nil {
		return answer{}, err
	}
	out := stored("Renamed "+result.From+" to", result.PutResult, false, false)
	out.text += "\nLinks in other notes were not updated."
	return out, nil
}

func (m *Manager) toolDelete(ctx context.Context, in deleteInput) (answer, error) {
	over, err := m.ConditionalDelete(ctx, in.Path, in.Version)
	if err != nil {
		return answer{}, err
	}
	out := answer{text: "Deleted " + in.Path}
	if over != nil {
		out.addOverwrote(over, deletedUnreadHint)
	}
	return out, nil
}

func (m *Manager) toolStatus(context.Context, struct{}) (answer, error) {
	report := m.Report()
	lines := []string{"state: " + string(report.State)}
	if last := report.Sync.LastSync; !last.IsZero() {
		lines = append(lines, "last sync: "+last.Format(time.RFC3339))
	}
	if report.Sync.LastError != "" {
		lines = append(lines, "last error: "+report.Sync.LastError)
	}
	mirror := report.Mirror
	lines = append(lines, m.writes.Sentence(), fmt.Sprintf("The vault has %d files and %d folders.", mirror.Files, mirror.Folders))
	if mirror.Error != "" {
		lines = append(lines, "The server cannot update its copy of the notes. The operator can see why in the status of the API.")
	}
	for _, group := range []struct {
		what     string
		problems ProblemReport
	}{{"still being downloaded", mirror.Pending}, {"cannot be downloaded", mirror.Unavailable}, {"not searched, because of their names", mirror.Collisions}} {
		if group.problems.Count == 0 {
			continue
		}
		lines = append(lines, fmt.Sprintf("%d files are %s:", group.problems.Count, group.what))
		for _, file := range group.problems.Files {
			lines = append(lines, "  "+strings.TrimSuffix(file.Path+": "+file.Error, ": "))
		}
	}
	if !report.Search.Available {
		lines = append(lines, "search_notes does not work: "+report.Search.Error)
	}
	if foreign := mirror.Foreign; foreign.LastDay == 0 {
		lines = append(lines, "rejected changes in the last 24 hours: none")
	} else {
		lines = append(lines, fmt.Sprintf("rejected changes in the last 24 hours: %d. %s", foreign.LastDay, rejectedToolHint))
		for _, change := range foreign.Recent {
			lines = append(lines, fmt.Sprintf("  %s: %s (%s)", change.At.Format(time.RFC3339), change.Path, change.Kind))
		}
	}
	return answer{text: m.withoutPlaces(strings.Join(lines, "\n"))}, nil
}
