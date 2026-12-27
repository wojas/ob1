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
	"unicode/utf16"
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
	// maxOccurrences ends the counting, which could take long in a file of one
	// repeated letter.
	maxOccurrences = 100
)

// EditOptions says how Edit works.
type EditOptions struct {
	Need Need // what the result must have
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
	// Merged is explained in syncengine.AppendResult.
	Merged bool
	// Unchanged says that the file was as it should be, and nothing was stored.
	Unchanged bool
}

// textChange is a change that can be made in any version of a file.
type textChange struct {
	operation string // for the logs, and the record of a key
	arguments string // for that record
	// apply returns the new text, or errNothingToChange.
	apply func(body []byte) ([]byte, error)
	// again reports whether apply could make the change a second time in a text that has it.
	// Nil if it never does.
	again func(body []byte) bool
}

// editor serializes edits, so that a repeated one waits for the first to end.
type editor struct {
	turn chan struct{}
}

func newEditor() *editor {
	return &editor{turn: make(chan struct{}, 1)}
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
	opts := EditOptions{Need: needOf(params), IfMatch: r.Header.Get("If-Match")}
	if params.err != nil {
		writeHTTPError(w, params.err)
		return
	}
	opts.Key = r.Header.Get("Idempotency-Key")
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
	if result.Merged {
		payload["merged_with_concurrent_change"] = true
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
	if request.Old == nil || request.New == nil {
		// A forgotten "new" must not delete the text.
		return "", "", errHTTP(http.StatusBadRequest, "old and new are both required", usage+` To delete the text, send "new": "".`)
	}
	return *request.Old, *request.New, checkEscapes(body)
}

// checkEscapes looks for half of a surrogate pair, such as \ud83d alone, in the strings of
// a valid JSON object. The JSON packages replace it without an error, and the result cannot
// be told from a U+FFFD that was meant.
func checkEscapes(encoded []byte) error {
	depth, name := 0, ""
	for at := 0; at < len(encoded); at++ {
		switch encoded[at] {
		case '{', '[':
			depth++
		case '}', ']':
			depth--
		case '"':
			start := at
			half := ""
			for at++; at < len(encoded) && encoded[at] != '"'; at++ {
				if encoded[at] != '\\' {
					continue
				}
				first := escapedUnit(encoded[at:])
				switch {
				case !utf16.IsSurrogate(first):
					at++ // the character after the backslash can be a quote
				case utf16.DecodeRune(first, escapedUnit(encoded[at+6:])) != utf8.RuneError:
					at += 11
				default:
					half = string(encoded[at : at+6])
					at += 5
				}
			}
			end := min(at+1, len(encoded))
			if rest := bytes.TrimLeft(encoded[end:], " \t\r\n"); depth == 1 && len(rest) != 0 && rest[0] == ':' {
				_ = json.Unmarshal(encoded[start:end], &name)
			}
			if half != "" {
				return errHTTP(http.StatusBadRequest, fmt.Sprintf(`invalid \u escape in %s: %s is half of a surrogate pair`, name, half), "Nothing was changed. Send the characters themselves in UTF-8 instead of \\u escapes.")
			}
		}
	}
	return nil
}

// escapedUnit returns the UTF-16 unit of an escape such as \ud83d at the start of encoded,
// or -1.
func escapedUnit(encoded []byte) rune {
	if len(encoded) < 6 || encoded[0] != '\\' || encoded[1] != 'u' {
		return -1
	}
	unit, err := strconv.ParseUint(string(encoded[2:6]), 16, 16)
	if err != nil {
		return -1
	}
	return rune(unit)
}

func checkEdit(old string, new string) error {
	switch {
	case old == "":
		return errHTTP(http.StatusBadRequest, "old is empty", "Send the text to replace, exactly as it is in the note. To add text at the end, use POST /api/append/<path>.").
			tools("", "Give the text to replace, exactly as it is in the note. To add text at the end, use append_to_note.")
	case old == new:
		return errHTTP(http.StatusBadRequest, "old and new are the same", "Nothing was changed. Send the changed text in new.")
	case !utf8.ValidString(old + new):
		return errHTTP(http.StatusBadRequest, "the text is not valid UTF-8", "Send the text in UTF-8, without any other encoding.")
	}
	return nil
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
func replaceOnce(body []byte, old string, new string, need Need) ([]byte, error) {
	if !utf8.Valid(body) {
		return nil, errNotUTF8()
	}
	switch count := occurrences(body, []byte(old)); {
	case count == 0:
		hint, toolHint := "Nothing was changed. GET the note and copy the text to replace from it exactly, with its spaces, line breaks and letter case. Perhaps somebody changed it, or your change is there already.", "Nothing was changed. Use read_note and copy the text to replace from it exactly, with its spaces, line breaks and letter case. Perhaps somebody changed it, or your change is there already."
		if strings.Contains(old, "\n") && !strings.Contains(old, "\r\n") && bytes.Contains(body, []byte("\r\n")) {
			const lineEnds = ` The lines of this note end with \r\n, so old and new need \r\n too.`
			hint += lineEnds
			toolHint += lineEnds
		}
		return nil, errOccurrences("the text in old is not in the note", hint, toolHint, 0)
	case count > 1:
		times := strconv.Itoa(count)
		if count == maxOccurrences {
			times = "at least " + times
		}
		return nil, errOccurrences("the text in old is in the note "+times+" times", "Nothing was changed. Include more of the text around the place that you mean in both old and new, so that old is in the note only once.", "", count)
	}
	out := bytes.Replace(body, []byte(old), []byte(new), 1)
	if !need.met(out) {
		return nil, errNoText("")
	}
	return out, nil
}

func errNotUTF8() error {
	return errHTTP(http.StatusConflict, "file is not UTF-8 text", "Nothing was changed. Only text files can be edited. To replace the file, use PUT with If-Match.").
		tools("", "Nothing was changed. Only text files can be edited.")
}

func errOccurrences(message string, hint string, toolHint string, count int) error {
	return httpError{status: http.StatusConflict, message: message, hint: hint, toolHint: toolHint, extra: map[string]any{"occurrences": count}}
}

// Edit replaces old by new in a text file, if the version that the server has now
// contains old exactly once. If another device changes the file at the same time,
// it starts again from the new version.
func (m *Manager) Edit(ctx context.Context, vaultPath string, old string, new string, opts EditOptions) (EditResult, error) {
	vaultPath, err := m.changePath(vaultPath)
	if err == nil {
		err = checkEdit(old, new)
	}
	if err == nil {
		err = checkKey(opts.Key)
	}
	if err != nil {
		return EditResult{}, err
	}
	m.logAction("edit_start", "path", vaultPath, "old_bytes", len(old), "new_bytes", len(new), "has_key", opts.Key != "", "has_if_match", strings.TrimSpace(opts.IfMatch) != "")
	return m.runEdit(ctx, vaultPath, textChange{
		operation: "edit",
		arguments: fmt.Sprintf("%q %q", old, new),
		apply:     func(body []byte) ([]byte, error) { return replaceOnce(body, old, new, opts.Need) },
		again:     func(body []byte) bool { return occurrences(body, []byte(old)) != 0 },
	}, opts)
}

// runEdit makes a change, and logs and explains how that ends.
func (m *Manager) runEdit(ctx context.Context, vaultPath string, change textChange, opts EditOptions) (EditResult, error) {
	result, err := m.edit(ctx, vaultPath, change, opts)
	cause := err
	var unknown *syncengine.UnknownOutcomeError
	switch {
	case errors.Is(err, syncengine.ErrIsFolder):
		err = errHTTP(http.StatusConflict, "path is a folder", "Nothing was changed. GET /api/notes/"+escapePath(vaultPath)+" lists the files in it.").
			tools("", "Nothing was changed. find_notes with folder lists the files in it.")
	case errors.As(err, &unknown):
		hint := "Wait about ten seconds for the API to reconnect, then GET the note. Send the request again only if your change is not there. With an Idempotency-Key, you could just repeat the request."
		toolHint := "Wait about ten seconds, then use read_note. Make the call again only if your change is not there. With an idempotency_key, you could just repeat the call."
		if opts.Key != "" {
			hint = "Wait about ten seconds for the API to reconnect, then send the same request with the same Idempotency-Key again. The change will not be made twice."
			toolHint = "Wait about ten seconds, then make the same call with the same idempotency_key again. The change will not be made twice."
		} else if change.again == nil {
			hint = "Wait about ten seconds for the API to reconnect, then send the same request again. That is safe: what is there already is not changed again."
			toolHint = "Wait about ten seconds, then make the same call again. That is safe: what is there already is not changed again."
		}
		status := http.StatusBadGateway
		if unknown.Timeout {
			status = http.StatusGatewayTimeout
		}
		err = errHTTP(status, unknown.Error(), hint).tools("", toolHint)
	}
	err = keepFolders(err, cause)
	if err != nil {
		m.logger.Warn("api edit failed", "path", vaultPath, "error", err)
		m.logAction(change.operation+"_error", "path", vaultPath, "error", err.Error())
		return EditResult{}, err
	}
	m.logger.Info("api edit completed", "path", result.Path, "etag", result.Hash, "repeated", result.Repeated, "unchanged", result.Unchanged)
	m.logAction(change.operation+"_complete", "path", result.Path, "etag", result.Hash, "repeated", result.Repeated, "unchanged", result.Unchanged, "mirror_pending", result.MirrorPending)
	return result, nil
}

func (m *Manager) edit(ctx context.Context, vaultPath string, change textChange, opts EditOptions) (EditResult, error) {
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

	arguments := fmt.Appendf(nil, "%q %s %v", vaultPath, change.arguments, opts.Need == NeedNothing)
	if opts.Need == NeedText {
		// Or the record of a REST request could stand for a result that is not allowed here.
		arguments = append(arguments, " text"...)
	}
	request := vaultcrypto.PlaintextHash(arguments)
	keys := m.engine.Keys()
	var earlier *syncengine.KeyRecord
	if opts.Key != "" {
		var err error
		if earlier, err = keys.Find(opts.Key, change.operation, request); err != nil {
			return EditResult{}, err
		}
		if earlier != nil && earlier.Done {
			return repeatedEdit(earlier), nil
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
		before := m.engine.Snapshot(vaultPath)
		// What to answer if this is the current version.
		var body []byte
		verdict := resolveEdit(earlier, file, before)
		if verdict == nil {
			body, verdict = change.apply(file.Body)
		}

		record := syncengine.KeyRecord{Operation: change.operation, Request: request, Path: vaultPath, Base: file.Hash, Before: before, Result: vaultcrypto.PlaintextHash(body), Size: int64(len(body))}
		begun := opts.Key != "" && verdict == nil && file.Hash != ""
		if begun {
			// Before the check, so that writing the file does not come between that and the
			// upload.
			if err := keys.Begin(opts.Key, record); err != nil {
				return EditResult{}, err
			}
		}

		var newest *syncengine.Version
		result, err := m.engine.Put(ctx, vaultPath, body, func(current *syncengine.Version) error {
			if current == nil {
				switch {
				case earlier != nil:
					return errHTTP(http.StatusConflict, "the note was deleted or renamed after the earlier request", "Nothing was changed now. It is not known whether the earlier request was stored before that. Look for the note under another path with GET /api/list, and for your text with GET /api/ripgrep.").
						tools("", "Nothing was changed now. It is not known whether the earlier call was stored before that. Look for the note under another path with find_notes, and for your text with search_notes.")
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
			if file.Hash == "" || current.Hash != file.Hash || opts.Key != "" && !before.Same(current.Snapshot) {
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
		switch {
		case !begun:
		case err == nil:
			record.Done, record.Overwrote = true, result.Overwrote
			m.endKey(opts.Key, &record)
		case !errors.As(err, &unknown):
			m.endKey(opts.Key, earlier) // this attempt has stored nothing
		}
		switch {
		case err == nil:
			edited := EditResult{PutResult: result}
			if result.Overwrote != nil {
				edited = m.mergeEdit(context.WithoutCancel(ctx), edited, body, change)
				if begun && edited.Merged {
					record.Result, record.Size, record.Overwrote, record.Merged = edited.Hash, edited.Size, edited.Overwrote, true
					m.endKey(opts.Key, &record)
				}
			}
			return edited, nil
		case errors.Is(err, errEditDone):
			earlier.Done = true
			m.endKey(opts.Key, earlier)
			return repeatedEdit(earlier), nil
		case errors.Is(err, errNothingToChange):
			return EditResult{PutResult: syncengine.PutResult{Path: file.Path, Hash: file.Hash, Size: file.Size}, Unchanged: true}, nil
		case !errors.Is(err, errEditChanged):
			return EditResult{}, err
		}
		m.logAction(change.operation+"_again", "path", vaultPath, "attempt", attempt+1)
		if err := m.waitForVersion(ctx, vaultPath, file.Hash, newest.Hash); err != nil {
			return EditResult{}, err
		}
	}
	return EditResult{}, &syncengine.ContendedError{Path: vaultPath}
}

// mergeEdit repairs an edit that has replaced a version of another device: it makes the
// edit in that version and stores the result. The edit itself is stored already, so a
// problem leaves the file as it is and Overwrote in the result. body is what was stored.
func (m *Manager) mergeEdit(ctx context.Context, result EditResult, body []byte, change textChange) EditResult {
	device := result.Overwrote.Device
	for range syncengine.MergeRounds {
		over := result.Overwrote
		theirs, err := m.engine.Revision(ctx, over)
		// A version from after the edit can be based on it. If old is still in the text
		// after the edit, that cannot be told, and the edit could be made twice. A version of
		// a third device can miss what was merged before.
		if err == nil && result.Merged && (over.Device != device || change.again != nil && change.again(body)) {
			err = errors.New("it is not known what the version is based on")
		}
		var merged []byte
		if err == nil {
			if merged, err = change.apply(theirs); errors.Is(err, errNothingToChange) {
				merged, err = theirs, nil
			}
		}
		var stored syncengine.PutResult
		if err == nil {
			stored, err = m.engine.Put(ctx, result.Path, merged, func(current *syncengine.Version) error {
				if current == nil || current.Hash != result.Hash {
					return errEditChanged
				}
				return nil
			})
		}
		if err != nil {
			m.logger.Warn("cannot merge the replaced version of another device", "path", result.Path, "uid", over.UID, "error", err)
			m.logAction("overwrote_merge_error", "path", result.Path, "uid", over.UID, "error", err.Error())
			return result
		}
		m.engine.NoteMerged(over)
		body = merged
		result.PutResult, result.Merged = stored, true
		if stored.Overwrote == nil {
			return result
		}
	}
	return result
}

func repeatedEdit(record *syncengine.KeyRecord) EditResult {
	return EditResult{PutResult: syncengine.PutResult{Path: record.Path, Hash: record.Result, Size: record.Size, Overwrote: record.Overwrote}, Repeated: true, Merged: record.Merged}
}

// endKey records the outcome of a change. If that fails, the record of its beginning stays,
// which is enough for a repeated request.
func (m *Manager) endKey(key string, record *syncengine.KeyRecord) {
	if err := m.engine.Keys().End(key, record); err != nil {
		m.logger.Warn("cannot update the record of an idempotency key", "error", err)
	}
}

func checkEditMatch(current *syncengine.Version, ifMatch string) error {
	if strings.TrimSpace(ifMatch) != "" && !ifMatchContains(ifMatch, quoteETag(current.Hash)) {
		return errStale(current, "Refetch the file and decide whether your change still fits, then retry with the new ETag. An edit does not need If-Match if the rest of the file does not matter.", "")
	}
	return nil
}

// resolveEdit finds out whether an earlier edit with an unknown outcome was stored,
// from the current version of the file. It returns nil if it was not, or if there
// was none, errEditDone if it was, and another error if that cannot be known. That the
// new text is in the file proves nothing: another device can have written it elsewhere.
func resolveEdit(earlier *syncengine.KeyRecord, file syncengine.File, now syncengine.Snapshot) error {
	switch {
	case earlier == nil:
		return nil
	case file.Hash == earlier.Result:
		return errEditDone
	case file.Hash == earlier.Base && earlier.Before.Same(now):
		return nil
	}
	return errHTTP(http.StatusConflict, "it cannot be determined whether the earlier edit was stored, because the note was changed since", "Nothing was changed now. GET the note and look for your change at the place where you wanted it. If it is not there and still fits, send it again with a new Idempotency-Key.").
		tools("", "Nothing was changed now. Use read_note and look for your change at the place where you wanted it. If it is not there and still fits, make it again with a new idempotency_key.")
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
				hint:       "Nothing was changed. Wait for the time in retry_after_seconds and send the same request again. Tell the operator if this lasts.",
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
