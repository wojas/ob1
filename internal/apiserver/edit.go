package apiserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wojas/ob1/internal/syncengine"
	"github.com/wojas/ob1/internal/vaultcrypto"
)

const (
	// editAttempts limits how often an edit starts again because another device
	// changed the file.
	editAttempts = 5
	// editWait is how long an edit waits for the one before it, and for the newest
	// version of the file to be downloaded.
	editWait = 30 * time.Second
	// maxEditRecords is how many keys are remembered.
	maxEditRecords = 256
	// maxOccurrences ends the counting, which could take long in a file of one
	// repeated letter.
	maxOccurrences = 100
)

// EditOptions says how Edit works.
type EditOptions struct {
	AllowEmpty bool // the result may be empty
	// Key makes a repeated call with the same key and arguments safe, as for
	// syncengine.AppendOptions.
	Key     string
	IfMatch string // optional
}

// EditResult describes a version that the server has stored.
type EditResult struct {
	syncengine.PutResult
	// Repeated says that an earlier call with the same key has made the change.
	Repeated bool
}

// editRecord is what an edit with a key has done, or may have done.
type editRecord struct {
	request string // hash of the arguments
	done    bool
	result  syncengine.PutResult // what it is, or would be
	base    string               // hash of the file before
	// mtime is that of the file before. If somebody else wrote the same contents
	// again after the edit, it is another one.
	mtime int64
	had   bool // the file contained the new text before
}

// editor serializes edits, so that a repeated one waits for the first to end.
type editor struct {
	turn    chan struct{}
	records map[string]*editRecord
	order   []string // keys, oldest first
}

func newEditor() *editor {
	return &editor{turn: make(chan struct{}, 1), records: make(map[string]*editRecord)}
}

func (e *editor) add(key string, record *editRecord) {
	if e.records[key] == nil {
		e.order = append(e.order, key)
	}
	e.records[key] = record
	if len(e.order) > maxEditRecords {
		delete(e.records, e.order[0])
		e.order = e.order[1:]
	}
}

var (
	errEditChanged = errors.New("the file is not the version that the edit was made from")
	errEditDone    = errors.New("an earlier request has made the edit")
)

func (s *Server) handleEdit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "")
		return
	}
	vaultPath, err := apiPath(r, "/api/edit", false)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	params := newParams(r, "empty")
	opts := EditOptions{AllowEmpty: params.bool("empty"), IfMatch: r.Header.Get("If-Match")}
	if params.err != nil {
		writeHTTPError(w, params.err)
		return
	}
	if opts.Key, err = idempotencyKey(r); err != nil {
		writeHTTPError(w, err)
		return
	}
	body, err := readBody(w, r)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	old, new, err := parseEdit(body)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	result, err := s.manager.Edit(r.Context(), vaultPath, old, new, opts)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	payload := map[string]any{"path": result.Path}
	if result.Repeated {
		payload["repeated"] = true
	}
	writeStored(w, result.PutResult, payload)
}

func parseEdit(body []byte) (old string, new string, err error) {
	const usage = `Send JSON such as {"old": "text that is in the note once", "new": "text to put in its place"}, for example made with jq -n --arg old "$old" --arg new "$new" '$ARGS.named'.`
	// The JSON package replaces wrong bytes without an error.
	if !utf8.Valid(body) {
		return "", "", errHTTP(http.StatusBadRequest, "the request body is not valid UTF-8", usage)
	}
	var request struct {
		Old *string `json:"old"`
		New *string `json:"new"`
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return "", "", errHTTP(http.StatusBadRequest, "invalid request body: "+err.Error(), usage)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return "", "", errHTTP(http.StatusBadRequest, "invalid request body: more than one JSON value", usage)
	}
	switch {
	case request.Old == nil || request.New == nil:
		// A forgotten "new" must not delete the text.
		return "", "", errHTTP(http.StatusBadRequest, "old and new are both required", usage+` To delete the text, send "new": "".`)
	case *request.Old == "":
		return "", "", errHTTP(http.StatusBadRequest, "old is empty", "Send the text to replace, exactly as it is in the note. To add text at the end, use POST /api/append/<path>.")
	case *request.Old == *request.New:
		return "", "", errHTTP(http.StatusBadRequest, "old and new are the same", "Nothing was changed. Send the changed text in new.")
	}
	// Half of a surrogate pair, such as \ud83d alone, is replaced too.
	if strings.ContainsRune(*request.Old+*request.New, utf8.RuneError) && !bytes.Contains(body, []byte("\ufffd")) && !bytes.Contains(bytes.ToLower(body), []byte(`\ufffd`)) {
		return "", "", errHTTP(http.StatusBadRequest, `invalid \u escape in the JSON`, "Send the characters themselves in UTF-8 instead of \\u escapes.")
	}
	return *request.Old, *request.New, nil
}

// occurrences counts how often old is in body, up to maxOccurrences. Places that
// overlap count too, because then it is not clear which one is meant.
func occurrences(body []byte, old []byte) int {
	count := 0
	for at := 0; count < maxOccurrences; count++ {
		next := bytes.Index(body[at:], old)
		if next < 0 {
			break
		}
		at += next + 1
	}
	return count
}

// replaceOnce returns body with the only occurrence of old replaced by new.
func replaceOnce(body []byte, old string, new string, allowEmpty bool) ([]byte, error) {
	if !utf8.Valid(body) {
		return nil, errHTTP(http.StatusConflict, "file is not UTF-8 text", "Nothing was changed. Only text files can be edited. To replace the file, use PUT with If-Match.")
	}
	switch count := occurrences(body, []byte(old)); {
	case count == 0:
		hint := "Nothing was changed. GET the note and copy the text to replace from it exactly, with its spaces, line breaks and letter case. Perhaps somebody changed it, or your change is there already."
		if strings.Contains(old, "\n") && !strings.Contains(old, "\r\n") && bytes.Contains(body, []byte("\r\n")) {
			hint += ` The lines of this note end with \r\n, so old and new need \r\n too.`
		}
		return nil, errOccurrences("the text in old is not in the note", hint, 0)
	case count > 1:
		times := strconv.Itoa(count)
		if count == maxOccurrences {
			times = "at least " + times
		}
		return nil, errOccurrences("the text in old is in the note "+times+" times", "Nothing was changed. Include more of the text around the place that you mean in both old and new, so that old is in the note only once.", count)
	}
	out := bytes.Replace(body, []byte(old), []byte(new), 1)
	if len(out) == 0 && !allowEmpty {
		return nil, errHTTP(http.StatusBadRequest, "the note would be empty", "Nothing was changed. Only if you mean to empty the note, repeat the request with ?empty=true. To delete it, use DELETE.")
	}
	return out, nil
}

func errOccurrences(message string, hint string, count int) error {
	return httpError{status: http.StatusConflict, message: message, hint: hint, extra: map[string]any{"occurrences": count}}
}

// Edit replaces old by new in a text file, if the version that the server has now
// contains old exactly once. If another device changes the file at the same time,
// it starts again from the new version.
func (m *Manager) Edit(ctx context.Context, vaultPath string, old string, new string, opts EditOptions) (EditResult, error) {
	m.logAction("edit_start", "path", vaultPath, "old_bytes", len(old), "new_bytes", len(new), "has_key", opts.Key != "", "has_if_match", strings.TrimSpace(opts.IfMatch) != "")
	result, err := m.edit(ctx, vaultPath, old, new, opts)
	var unknown *syncengine.UnknownOutcomeError
	switch {
	case errors.Is(err, syncengine.ErrIsFolder):
		err = errHTTP(http.StatusConflict, "path is a folder", "Nothing was changed. GET /api/notes/"+escapePath(vaultPath)+" lists the files in it.")
	case errors.As(err, &unknown):
		hint := "Wait about ten seconds for the API to reconnect, then GET the note. Send the request again only if your change is not there. With an Idempotency-Key, you could just repeat the request."
		if opts.Key != "" {
			hint = "Wait about ten seconds for the API to reconnect, then send the same request with the same Idempotency-Key again. The change will not be made twice."
		}
		status := http.StatusBadGateway
		if unknown.Timeout {
			status = http.StatusGatewayTimeout
		}
		err = errHTTP(status, unknown.Error(), hint)
	}
	if err != nil {
		m.logger.Warn("api edit failed", "path", vaultPath, "error", err)
		m.logAction("edit_error", "path", vaultPath, "error", err.Error())
		return EditResult{}, err
	}
	m.logger.Info("api edit completed", "path", result.Path, "etag", result.Hash, "repeated", result.Repeated)
	m.logAction("edit_complete", "path", result.Path, "etag", result.Hash, "repeated", result.Repeated, "mirror_pending", result.MirrorPending)
	return result, nil
}

func (m *Manager) edit(ctx context.Context, vaultPath string, old string, new string, opts EditOptions) (EditResult, error) {
	timer := time.NewTimer(m.editWait)
	defer timer.Stop()
	select {
	case m.edits.turn <- struct{}{}:
		defer func() { <-m.edits.turn }()
	case <-timer.C:
		return EditResult{}, &syncengine.NotReadyError{Reason: "another edit is still in progress", RetryAfter: 5 * time.Second}
	case <-ctx.Done():
		return EditResult{}, ctx.Err()
	}

	request := vaultcrypto.PlaintextHash(fmt.Appendf(nil, "%q %q %q %v", vaultPath, old, new, opts.AllowEmpty))
	var earlier *editRecord
	if opts.Key != "" {
		if earlier = m.edits.records[opts.Key]; earlier != nil {
			if earlier.request != request {
				return EditResult{}, errHTTP(http.StatusConflict, "the Idempotency-Key was used for another request", "Nothing was changed. Use a new key for each change, and the same key only to repeat exactly the same request.")
			}
			if earlier.done {
				return EditResult{PutResult: earlier.result, Repeated: true}, nil
			}
		}
	}

	for attempt := range editAttempts {
		// The mirror can be behind. The check below, which runs when everything that
		// the server sent is known, decides whether this is the current version.
		file, err := m.engine.Read(vaultPath)
		var notMirrored *syncengine.NotMirroredError
		if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syncengine.ErrDamaged) && !errors.As(err, &notMirrored) {
			return EditResult{}, err
		}
		record := &editRecord{request: request, base: file.Hash, had: bytes.Contains(file.Body, []byte(new))}
		if opts.Key != "" {
			record.mtime = m.mtimeOf(file.Path)
		}
		// What to answer if this is the current version.
		var body []byte
		verdict := earlier.resolve(file, record.mtime, new)
		if verdict == nil {
			body, verdict = replaceOnce(file.Body, old, new, opts.AllowEmpty)
		}

		var newest *syncengine.Version
		result, err := m.engine.Put(ctx, vaultPath, body, func(current *syncengine.Version) error {
			if current == nil {
				switch {
				case earlier != nil:
					return errHTTP(http.StatusConflict, "the note was deleted or renamed after the earlier request", "Nothing was changed now. It is not known whether the earlier request was stored before that. Look for the note under another path with GET /api/list, and for your text with GET /api/ripgrep.")
				case strings.TrimSpace(opts.IfMatch) != "":
					return errHTTP(http.StatusPreconditionFailed, "If-Match was sent but the file does not exist", "The note was deleted or renamed since you read it. Look for its new path with GET /api/list.")
				}
				return os.ErrNotExist
			}
			// After an earlier request the ETag can be old because of that one.
			if earlier == nil {
				if err := checkEditMatch(current, opts.IfMatch); err != nil {
					return err
				}
			}
			if file.Hash == "" || current.Hash != file.Hash {
				copied := *current
				newest = &copied
				return errEditChanged
			}
			if verdict != nil {
				return verdict
			}
			return checkEditMatch(current, opts.IfMatch)
		})
		var unknown *syncengine.UnknownOutcomeError
		if opts.Key != "" && (err == nil || errors.As(err, &unknown)) {
			record.done = err == nil
			record.result = syncengine.PutResult{Path: vaultPath, Hash: vaultcrypto.PlaintextHash(body), Size: int64(len(body))}
			m.edits.add(opts.Key, record)
		}
		switch {
		case err == nil:
			return EditResult{PutResult: result}, nil
		case errors.Is(err, errEditDone):
			earlier.done = true
			earlier.result = syncengine.PutResult{Path: file.Path, Hash: file.Hash, Size: int64(len(file.Body))}
			return EditResult{PutResult: earlier.result, Repeated: true}, nil
		case !errors.Is(err, errEditChanged):
			return EditResult{}, err
		}
		m.logAction("edit_again", "path", vaultPath, "attempt", attempt+1)
		if err := m.waitForVersion(ctx, vaultPath, file.Hash, newest.Hash); err != nil {
			return EditResult{}, err
		}
	}
	return EditResult{}, &syncengine.ContendedError{Path: vaultPath}
}

func checkEditMatch(current *syncengine.Version, ifMatch string) error {
	if strings.TrimSpace(ifMatch) != "" && !ifMatchContains(ifMatch, quoteETag(current.Hash)) {
		return errStale(current, "Refetch the file and decide whether your change still fits, then retry with the new ETag. An edit does not need If-Match if the rest of the file does not matter.")
	}
	return nil
}

// resolve finds out whether an earlier edit with an unknown outcome was stored,
// from the current version of the file. It returns nil if it was not, or if there
// was none, errEditDone if it was, and another error if that cannot be known.
func (r *editRecord) resolve(file syncengine.File, mtime int64, new string) error {
	switch {
	case r == nil:
		return nil
	case file.Hash == r.result.Hash:
		return errEditDone
	case file.Hash == r.base && mtime == r.mtime:
		return nil
	case file.Hash != r.base && new != "" && !r.had && bytes.Contains(file.Body, []byte(new)):
		return errEditDone // and somebody has changed something else since
	}
	return errHTTP(http.StatusConflict, "it cannot be determined whether the earlier edit was stored, because the file was changed since", "Nothing was changed now. GET the note and look for your change. If it is not there and still fits, send it again with a new Idempotency-Key.")
}

func (m *Manager) mtimeOf(vaultPath string) int64 {
	for _, entry := range m.engine.Entries() {
		if entry.Path == vaultPath {
			return entry.MTime
		}
	}
	return 0
}

// waitForVersion returns when the mirror has another version of a file than have,
// or the wanted one. That one can come over a new connection.
func (m *Manager) waitForVersion(ctx context.Context, vaultPath string, have string, want string) error {
	deadline := time.Now().Add(m.editWait)
	for {
		file, err := m.engine.Read(vaultPath)
		switch {
		case err == nil && (file.Hash == want || file.Hash != have):
			return nil
		case errors.Is(err, os.ErrNotExist):
			return nil // the next attempt says so
		case time.Now().After(deadline):
			var missing *syncengine.NotMirroredError
			if errors.As(err, &missing) {
				return err
			}
			return httpError{
				status:     http.StatusServiceUnavailable,
				message:    "the newest version of the file is not downloaded yet",
				hint:       "Nothing was changed. Wait for the time in Retry-After and send the same request again. Tell the operator if this lasts.",
				retryAfter: 10 * time.Second,
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}
