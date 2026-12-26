package apiserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/wojas/ob1/internal/syncengine"
)

const (
	maxBodySize = 64 << 20
	maxKeySize  = 200
)

// Need says what a file must have after a change of its text. A file without any is nearly
// always a mistake, such as a failed command before curl.
type Need int

const (
	NeedBytes Need = iota // at least one byte
	NeedText              // more than whitespace
	NeedNothing
)

func (n Need) met(body []byte) bool {
	switch n {
	case NeedText:
		return len(bytes.TrimSpace(body)) != 0
	case NeedNothing:
		return true
	}
	return len(body) != 0
}

// needOf reads the parameter that allows empty files.
func needOf(p *params) Need {
	if p.bool("empty") {
		return NeedNothing
	}
	return NeedBytes
}

// errNoText refuses a change that Need forbids. advice is for REST.
func errNoText(advice string) error {
	return errHTTP(http.StatusBadRequest, "the note would have no text", "Nothing was changed. "+advice+"Only if you mean to leave an empty file, repeat the request with ?empty=true. To delete a file, use DELETE.").
		tools("", "Nothing was changed. After this change, it would be empty or only have whitespace. An empty note is a mistake, so these tools never leave one. Give the text that the note should have. If the user wants the note to be gone, use delete_note.")
}

func readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodySize))
	if err != nil {
		return nil, errBody(err, "Send the text or the file as the raw request body.")
	}
	return body, nil
}

// errBody translates an error of reading a request body that may have a limit.
func errBody(err error, hint string) error {
	var tooLong *http.MaxBytesError
	if errors.As(err, &tooLong) {
		limit := fmt.Sprintf("%d KiB", tooLong.Limit>>10)
		if tooLong.Limit >= 1<<20 {
			limit = fmt.Sprintf("%d MiB", tooLong.Limit>>20)
		}
		return errHTTP(http.StatusRequestEntityTooLarge, "the request body is larger than "+limit, "Nothing was changed. The API takes at most "+limit+" in the body of this request. Repeating it does not help.")
	}
	return errHTTP(http.StatusBadRequest, "invalid request body: "+err.Error(), hint)
}

// pendingHint is for a change that is stored, but not in the mirror.
const pendingHint = "The file is stored in the vault. Do not send it again. Reading and searching show the previous version until the local copy is repaired, which happens automatically."

// writeStored reports a file that the server has stored. payload gets the fields
// that all kinds of writes have.
func writeStored(w http.ResponseWriter, result syncengine.PutResult, payload map[string]any) {
	payload["ok"] = true
	payload["etag"] = result.Hash
	payload["size"] = result.Size
	if result.MirrorPending {
		payload["mirror"] = "pending"
		payload["hint"] = pendingHint
	}
	if over := result.Overwrote; over != nil {
		payload["overwrote"] = overwroteReply(over, overwroteHint(over, result.Path))
	}
	w.Header().Set("ETag", quoteETag(result.Hash))
	w.Header().Set("X-Ob1-Path", escapePath(result.Path))
	writeJSON(w, http.StatusOK, payload)
}

// overwroteReply describes a version of another device that a change has replaced.
func overwroteReply(over *syncengine.Overwritten, hint string) map[string]any {
	return map[string]any{"path": over.Path, "uid": over.UID, "device": over.Device, "time": over.Time, "deleted": over.Deleted, "hint": hint}
}

// deletedUnreadHint is for a deletion.
const deletedUnreadHint = "Another device changed this note at the same moment, just before it was deleted, so you have deleted a version that you have not read. It is still in the version history of the note in Obsidian. Tell the user, who can restore it there."

func overwroteHint(over *syncengine.Overwritten, stored string) string {
	const recover = " Their version is still in the version history of the note in Obsidian. Tell the user, who can look there."
	switch {
	case over.Path != stored: // the source of a rename
		return "Another device changed the note at the same moment under its old name, " + over.Path + ". The renamed note does not have that change." + recover
	case over.Deleted:
		return "Another device deleted this note at the same moment. Your change was stored after that, so the note exists again. Tell the user."
	}
	return "Another device changed this note at the same moment. Your version was stored after theirs and replaced it, so the note does not have their change." + recover
}

func (s *Server) handleAppend(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "")
		return
	}
	vaultPath, err := apiPath(r, "/api/append", false)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	params := newParams(r, "newline", "must_exist", "empty")
	opts := syncengine.AppendOptions{MustExist: params.bool("must_exist")}
	switch params.one("newline") {
	case "", "auto":
	case "none":
		opts.NoNewline = true
	default:
		params.fail("newline must be auto or none", "Leave newline out to get a line break between the existing text and yours, or send newline=none.")
	}
	need := needOf(params)
	if params.err != nil {
		writeHTTPError(w, params.err)
		return
	}
	opts.Key = r.Header.Get("Idempotency-Key")
	text, err := readBody(w, r)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	result, err := s.manager.Append(r.Context(), vaultPath, text, opts, r.Header.Get("If-Match"), need)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	payload := map[string]any{"path": result.Path, "created": result.Created}
	if result.Repeated {
		payload["repeated"] = true
	}
	if result.Merged {
		payload["merged_with_concurrent_change"] = true
	}
	writeStored(w, result.PutResult, payload)
}

// checkKey checks a key that makes a repeated request safe. It may be empty.
func checkKey(key string) error {
	if len(key) > maxKeySize || strings.ContainsFunc(key, func(c rune) bool { return c < 0x20 || c > 0x7e }) {
		return errHTTP(http.StatusBadRequest, "invalid Idempotency-Key", "Send at most 200 printable ASCII characters, for example a UUID.").
			tools("invalid idempotency_key", "")
	}
	return nil
}

const renameUsage = `Send JSON such as {"from": "old/path.md", "to": "new/path.md"} and the ETag of the source in If-Match.`

func (s *Server) handleRename(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "")
		return
	}
	if params := newParams(r); params.err != nil {
		writeHTTPError(w, params.err)
		return
	}
	var request struct {
		From string `json:"from"`
		To   string `json:"to"`
		// Resume says that the target is there because of an earlier attempt.
		Resume bool `json:"resume"`
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err == nil && !utf8.Valid(body) {
		err = errors.New("it is not valid UTF-8")
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err == nil {
		err = decoder.Decode(&request)
	}
	if err != nil {
		writeHTTPError(w, errBody(err, renameUsage))
		return
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid request body: more than one JSON value", renameUsage)
		return
	}
	if err := checkEscapes(body); err != nil {
		writeHTTPError(w, err)
		return
	}
	result, err := s.manager.Rename(r.Context(), request.From, request.To, request.Resume, r.Header.Get("If-Match"))
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	payload := map[string]any{"from": result.From, "to": result.Path}
	if result.Resumed {
		payload["resumed"] = true
	}
	writeStored(w, result.PutResult, payload)
}

var errNothingToAppend = errHTTP(http.StatusBadRequest, "nothing to append", "Nothing was changed. Send the text to append as the raw request body. Only to create an empty file, repeat the request with ?empty=true.").
	tools("", "Nothing was changed. text is empty. Give the text to append.")

// Append adds text to a file, see syncengine.Engine.Append. ifMatch is optional. need says
// what the file must have after that. Only with NeedNothing can text be empty, and only to
// create a file.
func (m *Manager) Append(ctx context.Context, vaultPath string, text []byte, opts syncengine.AppendOptions, ifMatch string, need Need) (syncengine.AppendResult, error) {
	vaultPath, err := m.changePath(vaultPath)
	switch {
	case err != nil:
	case len(text) == 0 && need != NeedNothing:
		err = errNothingToAppend
	case !utf8.Valid(text):
		err = errHTTP(http.StatusBadRequest, "the text is not valid UTF-8", "Send the text in UTF-8, without any other encoding.")
	default:
		err = checkKey(opts.Key)
	}
	if err != nil {
		return syncengine.AppendResult{}, err
	}
	if need == NeedText {
		opts.Rule = "text"
	}
	opts.Accept = func(body []byte, exists bool) error {
		switch {
		case len(text) == 0 && exists:
			return errNothingToAppend
		case !need.met(body):
			return errNoText("")
		}
		return nil
	}
	m.logAction("append_start", "path", vaultPath, "bytes", len(text), "has_key", opts.Key != "")
	result, err := m.engine.Append(ctx, vaultPath, text, opts, func(current *syncengine.Version) error {
		switch {
		case strings.TrimSpace(ifMatch) == "":
			return nil
		case current == nil:
			return errHTTP(http.StatusPreconditionFailed, "If-Match was sent but the file does not exist", "The note was deleted or renamed since you read it. Call GET /api/list to look for its new path. An append does not need If-Match; without it, the file is created unless you send must_exist=true.")
		case !ifMatchContains(ifMatch, quoteETag(current.Hash)):
			return errStale(current, "Refetch the file and decide whether your text still fits, then retry with the new ETag. An append does not need If-Match if the rest of the file does not matter.", "")
		}
		return nil
	})
	cause := err
	var unknown *syncengine.UnknownOutcomeError
	switch {
	case errors.Is(err, syncengine.ErrIsFolder):
		err = errHTTP(http.StatusConflict, "path is a folder", "Choose a file path, for example "+vaultPath+"/note.md.").
			tools("", "Give the path of a file, for example "+vaultPath+"/note.md.")
	case errors.Is(err, syncengine.ErrNotText):
		err = errHTTP(http.StatusConflict, "file is not UTF-8 text", "Nothing was changed. Text can only be appended to a text file. To replace the file, use PUT with If-Match.").
			tools("", "Nothing was changed. Text can only be appended to a text file.")
	case errors.Is(err, syncengine.ErrUnresolvedMissing):
		err = errHTTP(http.StatusConflict, err.Error(), "Nothing was changed now, and the note was not created again. Look for the note under another path with GET /api/list, and for your text with GET /api/ripgrep. If your text is in no note, append it to the note that you find, or to this path if you mean to create it again, with a new Idempotency-Key.").
			tools("", "Nothing was changed now, and the note was not created again. Look for the note under another path with find_notes, and for your text with search_notes. If your text is in no note, append it to the note that you find, or to this path if you mean to create it again, with a new idempotency_key.")
	case errors.Is(err, syncengine.ErrUnresolved):
		err = errHTTP(http.StatusConflict, err.Error(), "Nothing was changed now. GET the file and look for your text. If it is not there, append it again with a new Idempotency-Key.").
			tools("", "Nothing was changed now. Use read_note and look for your text. If it is not there, append it again with a new idempotency_key.")
	case errors.As(err, &unknown):
		hint := "Wait about ten seconds for the API to reconnect, then GET the file and look for your text. Append it again only if it is not there. With an Idempotency-Key, you could just repeat the request."
		toolHint := "Wait about ten seconds, then use read_note and look for your text at the end. Append it again only if it is not there. With an idempotency_key, you could just repeat the call."
		if opts.Key != "" {
			hint = "Wait about ten seconds for the API to reconnect, then send the same request with the same Idempotency-Key again. The text will not be appended twice."
			toolHint = "Wait about ten seconds, then make the same call with the same idempotency_key again. The text will not be appended twice."
		}
		status := http.StatusBadGateway
		if unknown.Timeout {
			status = http.StatusGatewayTimeout
		}
		err = errHTTP(status, unknown.Error(), hint).tools("", toolHint)
	}
	err = keepFolders(err, cause)
	if err != nil {
		m.logger.Warn("api append failed", "path", vaultPath, "error", err)
		m.logAction("append_error", "path", vaultPath, "error", err.Error())
		return result, err
	}
	m.logger.Info("api append completed", "path", result.Path, "etag", result.Hash, "created", result.Created, "repeated", result.Repeated)
	m.logAction("append_complete", "path", result.Path, "etag", result.Hash, "bytes", len(text), "created", result.Created, "repeated", result.Repeated, "mirror_pending", result.MirrorPending)
	return result, nil
}

// Rename moves a file, see syncengine.Engine.Rename. ifMatch is for the source.
func (m *Manager) Rename(ctx context.Context, from string, to string, resume bool, ifMatch string) (syncengine.RenameResult, error) {
	for _, param := range []struct{ name, value string }{{"from", from}, {"to", to}} {
		if param.value == "" {
			return syncengine.RenameResult{}, errHTTP(http.StatusBadRequest, param.name+" is required", renameUsage).
				tools("", "Give the complete paths of the file in from and to.")
		}
		// Not cut off as in a URL: "archive/" most likely means the folder.
		if strings.HasPrefix(param.value, "/") || strings.HasSuffix(param.value, "/") {
			return syncengine.RenameResult{}, errHTTP(http.StatusBadRequest, param.name+" starts or ends with a slash", "Give the complete path of the file in the vault, including the file name, for example archive/note.md.")
		}
		if _, err := validateVaultPath(param.value, false); err != nil {
			return syncengine.RenameResult{}, err
		}
	}
	if err := m.writes.Check(from, to); err != nil {
		return syncengine.RenameResult{}, err // rather than ask for an ETag first
	}
	if strings.TrimSpace(ifMatch) == "" {
		if m.isFolder(from) { // which has no ETag to send
			return syncengine.RenameResult{}, errFolderRename(from)
		}
		return syncengine.RenameResult{}, errHTTP(http.StatusPreconditionRequired, "If-Match is required for a rename", "GET the source first, then retry with its ETag in If-Match.").
			tools("version is required", "Nothing was changed. Use read_note on the source first, and give the version that it returns.")
	}
	m.logAction("rename_start", "from", from, "to", to, "resume", resume)
	result, err := m.engine.Rename(ctx, from, to, resume, func(current *syncengine.Version) error {
		if !ifMatchContains(ifMatch, quoteETag(current.Hash)) {
			return errStale(current, "Refetch the source and only retry the rename if you still want it for the current version.", "Nothing was changed. Use read_note on the source again, and rename it only if you still want that for the text that is there now.")
		}
		return nil
	})
	cause := err
	var partial *syncengine.RenameError
	switch {
	case errors.As(err, &partial):
	case errors.Is(err, syncengine.ErrIsFolder):
		err = errFolderRename(from)
	case errors.Is(err, syncengine.ErrTargetExists) && m.isFolder(to):
		err = errHTTP(http.StatusConflict, "the target is a folder", "Nothing was changed. To move the file into that folder, add the file name: \"to\": \""+to+"/"+path.Base(from)+"\".").
			tools("", "Nothing was changed. To move the file into that folder, add the file name: "+to+"/"+path.Base(from))
	case errors.Is(err, syncengine.ErrTargetExists):
		err = errHTTP(http.StatusConflict, "the target exists with other contents", "Nothing was changed. Choose another target. To replace the existing file, PUT the text there with its ETag and then DELETE the source.").
			tools("", "Nothing was changed. Choose another target, or tell the user that a note is there already.")
	case errors.Is(err, syncengine.ErrTargetSame):
		err = errHTTP(http.StatusConflict, err.Error(), "Nothing was changed. If the source is a copy that is not needed, DELETE it with its ETag. If an earlier rename of these two paths was interrupted, send the request again with \"resume\": true in the JSON, which deletes the source. Otherwise choose another target.").
			tools("", "Nothing was changed. If the source is a copy that is not needed, or an earlier rename of these two paths was interrupted, use read_note on both. If both have the same version, delete_note the source. Otherwise choose another target.")
	case errors.Is(err, syncengine.ErrSourceGone):
		err = errHTTP(http.StatusNotFound, "the source does not exist (any more), but the target does, with the same contents", "Nothing was changed, and the API does not know of a rename that made the target: it can be another note with the same text. GET the target to see whether it is the note that you want. Only if you know that an earlier request for this rename was interrupted, send it again with \"resume\": true, which accepts the target.").
			tools("", "Nothing was changed, and no rename is known that made the target: it can be another note with the same text. Use read_note on the target to see whether it is the note that you want, and tell the user that the source is gone.")
	case errors.Is(err, syncengine.ErrSamePath):
		err = errHTTP(http.StatusConflict, "source and target are the same path", "Nothing was changed. Accented letters in new names are always composed (NFC), so a rename to the decomposed form is not possible.")
	}
	err = keepFolders(err, cause)
	if err != nil {
		m.logger.Warn("api rename failed", "from", from, "to", to, "error", err)
		m.logAction("rename_error", "from", from, "to", to, "error", err.Error())
		return result, err
	}
	m.logger.Info("api rename completed", "from", from, "to", result.Path, "resumed", result.Resumed)
	m.logAction("rename_complete", "from", from, "to", result.Path, "etag", result.Hash, "resumed", result.Resumed, "mirror_pending", result.MirrorPending)
	return result, nil
}

func errFolderRename(folder string) error {
	return errHTTP(http.StatusConflict, "folder renames are not supported", "Nothing was changed. Rename the files in the folder one by one; GET /api/list?path="+url.QueryEscape(folder)+" lists them. Then DELETE the empty folder.").
		tools("", "Nothing was changed. Rename the files in the folder one by one; find_notes with folder lists them. Then delete the empty folder with delete_note.")
}

// errRename says which files there are after a rename that stopped halfway.
func errRename(partial *syncengine.RenameError) error {
	out := httpError{
		status:  http.StatusInternalServerError,
		message: partial.Error(),
		hint:    "Nothing is lost. Wait about ten seconds and send the same request with the same If-Match again, with \"resume\": true added to the JSON: that completes the rename. The source is only deleted if the target has the same contents.",
		// The engine knows which rename was interrupted, also after a restart.
		toolHint: "Nothing is lost. Wait about ten seconds and make the same call again: that completes the rename.",
		extra: map[string]any{"paths": map[string]syncengine.Existence{
			partial.From: partial.FromExists,
			partial.To:   partial.ToExists,
		}},
	}
	var (
		unknown   *syncengine.UnknownOutcomeError
		notReady  *syncengine.NotReadyError
		contended *syncengine.ContendedError
		stale     httpError
	)
	switch {
	case errors.As(partial.Err, &unknown):
		out.status = http.StatusBadGateway
		if unknown.Timeout {
			out.status = http.StatusGatewayTimeout
		}
	case errors.As(partial.Err, &notReady):
		out.status = http.StatusBadGateway // 503 would mean that nothing was changed
	case errors.As(partial.Err, &stale), errors.Is(partial.Err, syncengine.ErrTargetExists):
		out.status = http.StatusConflict
		out.hint = "Nothing is lost, but another device changed one of the two files during the rename, so both were kept. GET both and compare them. Delete the one that is not needed with its own ETag, after merging what is missing in the other."
		out.toolHint = "Nothing is lost, but another device changed one of the two files during the rename, so both were kept. Use read_note on both and compare them. Delete the one that is not needed with its own version, after merging what is missing in the other."
	case errors.As(partial.Err, &contended):
		out.status = http.StatusConflict
		out.hint = "Another device deleted the target during the rename, so the source was kept. Send the same request again if you still want the rename."
		out.toolHint = ""
	}
	return out
}

// params reads the query parameters of a request, and remembers the first problem.
// Unknown ones are refused: ignoring them would give a result that the caller does
// not expect.
type params struct {
	values url.Values
	err    error
}

func newParams(r *http.Request, allowed ...string) *params {
	values, err := url.ParseQuery(r.URL.RawQuery)
	p := &params{values: values}
	if err != nil {
		p.fail("invalid query string", "Percent-encode the values of the parameters, for example with curl --get --data-urlencode.")
	}
	for _, name := range slices.Sorted(maps.Keys(values)) {
		if !slices.Contains(allowed, name) {
			hint := "This endpoint takes no parameters."
			if len(allowed) != 0 {
				hint = "The parameters are " + strings.Join(allowed, ", ") + "."
			}
			p.fail(fmt.Sprintf("unknown parameter %q", name), hint)
		}
	}
	return p
}

func (p *params) fail(message string, hint string) {
	if p.err == nil {
		p.err = errHTTP(http.StatusBadRequest, message, hint)
	}
}

// one returns the value of a parameter that may be given only once.
func (p *params) one(name string) string {
	if len(p.values[name]) > 1 {
		p.fail(name+" is given more than once", "Send it once.")
	}
	return p.values.Get(name)
}

// int returns nil if the parameter is not given, and -1, which no parameter allows, if
// it is not a number.
func (p *params) int(name string) *int {
	value := strings.TrimSpace(p.one(name))
	if value == "" {
		return nil
	}
	n, err := strconv.ParseInt(value, 10, 32)
	if err != nil {
		n = -1
	}
	number := int(n)
	return &number
}

func (p *params) bool(name string) bool {
	switch strings.ToLower(strings.TrimSpace(p.one(name))) {
	case "", "false", "0", "no":
		return false
	case "true", "1", "yes":
		return true
	}
	p.fail(name+" must be true or false", "Send "+name+"=true, or leave it out.")
	return false
}
