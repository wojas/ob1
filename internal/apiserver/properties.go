package apiserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/wojas/ob1/internal/syncengine"
)

const maxConditions = 100 // names and values together

// QueryNote is a note with those of its properties that were asked for.
type QueryNote struct {
	Path       string     `json:"path"`
	Properties Properties `json:"properties"`
	text       string     // the same for query_notes
}

// QueryResult is the reply to GET /api/properties.
type QueryResult struct {
	Notes []QueryNote `json:"notes"`
	// Truncated says that there can be more, which was not returned.
	Truncated bool     `json:"truncated"`
	Hint      string   `json:"hint,omitempty"` // what to do if truncated
	Warnings  []string `json:"warnings,omitempty"`
}

// noteQuery finds notes by their properties. All conditions have to hold.
type noteQuery struct {
	scope    search // of this, only path counts
	glob     func(vaultPath string) bool
	where    []condition
	not      []condition // none of these may match
	has      []string
	missing  []string
	fields   []string // to return; empty for all
	limit    int      // of notes
	maxBytes int      // of the result as text; 0 for maxMatchBytes
}

func (s *Server) handleProperties(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		s.handleSetProperties(w, r)
		return
	}
	query, err := parseNoteQuery(r)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	result, err := s.manager.queryNotes(r.Context(), query)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func parseNoteQuery(r *http.Request) (noteQuery, error) {
	params := newParams(r, "folder", "glob", "where", "not", "has", "missing", "field", "limit")
	query := noteQuery{
		scope:   search{path: params.one("folder")},
		has:     params.values["has"],
		missing: params.values["missing"],
		fields:  params.values["field"],
	}
	glob, limit := params.one("glob"), params.int("limit")
	query.where, query.not = params.conditions("where"), params.conditions("not")
	if params.err != nil {
		return noteQuery{}, params.err
	}
	return query, query.check(glob, limit)
}

// conditions reads name=value. The same name again adds another value.
func (p *params) conditions(param string) []condition {
	var out []condition
	for _, raw := range p.values[param] {
		name, value, ok := strings.Cut(raw, "=")
		if !ok {
			p.fail(param+" must be name=value", "Send for example "+param+"=status=reading, percent-encoded, such as with curl --data-urlencode.")
			return nil
		}
		name = strings.TrimSpace(name)
		at := slices.IndexFunc(out, func(c condition) bool { return strings.EqualFold(c.name, name) })
		if at < 0 {
			at = len(out)
			out = append(out, condition{name: name})
		}
		out[at].values = append(out[at].values, newWantedValue(name, value))
	}
	return out
}

// conditionsOf is for the tool. what is the name of its argument.
func conditionsOf(what string, in map[string]any) ([]condition, error) {
	var out []condition
	for name, given := range in {
		name = strings.TrimSpace(name)
		values, ok := given.([]any)
		if !ok {
			values = []any{given}
		}
		at := slices.IndexFunc(out, func(c condition) bool { return strings.EqualFold(c.name, name) })
		if at < 0 {
			at = len(out)
			out = append(out, condition{name: name})
		}
		for _, value := range values {
			var text string
			switch value := value.(type) {
			case string:
				text = value
			case bool:
				text = strconv.FormatBool(value)
			case float64:
				if math.Abs(value) >= 1<<53 {
					return nil, errHTTP(http.StatusBadRequest, fmt.Sprintf("the number for %q in %s is too large to be exact", name, what), "Give it as a string.")
				}
				text = strconv.FormatFloat(value, 'f', -1, 64)
			case nil: // refused as empty
			default:
				return nil, errHTTP(http.StatusBadRequest, fmt.Sprintf("wrong value for %q in %s", name, what), "Give a string, a number, a boolean, or a list of these.")
			}
			out[at].values = append(out[at].values, newWantedValue(name, text))
		}
	}
	return out, nil
}

// check validates everything that comes from the client, and sets glob and limit, for which
// nil means the default.
func (q *noteQuery) check(glob string, limit *int) (err error) {
	if q.scope.path != "" {
		if q.scope.path, err = validateVaultPath(q.scope.path, false); err != nil {
			return err
		}
	}
	if q.glob, err = newSearchGlob(glob); err != nil {
		return err
	}
	names := slices.Concat(q.has, q.missing, q.fields)
	count := 0
	for _, condition := range slices.Concat(q.where, q.not) {
		names = append(names, condition.name)
		count += len(condition.values)
		if len(condition.values) == 0 || slices.ContainsFunc(condition.values, func(value wantedValue) bool { return value.text == "" }) {
			return errHTTP(http.StatusBadRequest, fmt.Sprintf("no value to compare %q with", condition.name), "To find notes in which a property is empty or absent, use missing. For all notes that have it, use has.")
		}
	}
	if slices.ContainsFunc(names, func(name string) bool { return strings.TrimSpace(name) == "" }) {
		return errHTTP(http.StatusBadRequest, "a property has no name", "Give the name of the property as it is in the notes, such as status.")
	}
	if count += len(names); count > maxConditions {
		return errHTTP(http.StatusBadRequest, fmt.Sprintf("more than %d names and values", maxConditions), "Use fewer conditions, and look at the properties in the result yourself.")
	}
	for _, list := range []*[]string{&q.has, &q.missing, &q.fields} {
		trimmed := make([]string, len(*list))
		for i, name := range *list {
			trimmed[i] = strings.TrimSpace(name)
		}
		*list = trimmed
	}
	var ok bool
	if q.limit, ok = inRange(limit, defaultLimit, 1, maxMatches); !ok {
		return errHTTP(http.StatusBadRequest, "limit must be between 1 and 1000", "Retry with limit set to an integer from 1 through 1000. For more, query one folder after the other.")
	}
	return nil
}

func (q *noteQuery) matches(properties Properties) bool {
	matches := func(c condition) bool { return c.matches(properties) }
	return !slices.ContainsFunc(q.where, func(c condition) bool { return !matches(c) }) &&
		!slices.ContainsFunc(q.not, matches) &&
		!slices.ContainsFunc(q.has, func(name string) bool { return !properties.has(name) }) &&
		!slices.ContainsFunc(q.missing, properties.has)
}

// newNote takes only the properties in fields.
func (q *noteQuery) newNote(vaultPath string, properties Properties) QueryNote {
	if len(q.fields) != 0 {
		properties = slices.DeleteFunc(properties, func(p property) bool {
			return !slices.ContainsFunc(q.fields, func(name string) bool { return strings.EqualFold(strings.TrimSpace(p.name), name) })
		})
	}
	var text strings.Builder
	text.WriteString(vaultPath)
	for _, property := range properties {
		text.WriteString(strings.TrimRight("\n  "+inlineText(property.name, false)+": "+property.value.inline(false), " "))
	}
	return QueryNote{Path: vaultPath, Properties: properties, text: text.String()}
}

func (m *Manager) queryNotes(ctx context.Context, query noteQuery) (*QueryResult, error) {
	if err := m.Searchable(); err != nil {
		return nil, err
	}
	absent, _, err := m.findScope(&query.scope, errHTTP(http.StatusNotFound, "folder does not exist", "Letter case matters. Call GET /api/list?ignore_case=true&regexp=... to look for the folder, or leave folder out to query all notes.").
		tools("", "Letter case matters. Use find_notes to look for the folder, or leave folder out to query all notes."))
	if err != nil {
		return nil, err
	}
	wants := func(vaultPath string) bool { return query.scope.wants(vaultPath) && query.glob(vaultPath) }
	absent = slices.DeleteFunc(absent, func(vaultPath string) bool { return !query.glob(vaultPath) })
	gone := map[string]bool{}
	for _, vaultPath := range absent {
		gone[vaultPath] = true
	}
	var paths, missing, notClosed, bad []string
	for _, entry := range m.engine.Entries() {
		switch {
		case entry.Folder || !wants(entry.Path) || gone[entry.Path]:
		case entry.Hash == "":
			missing = append(missing, entry.Path)
		default:
			paths = append(paths, entry.Path)
		}
	}

	ctx, cancel := context.WithTimeout(ctx, m.searchTimeout)
	defer cancel()
	result := &QueryResult{Notes: []QueryNote{}}
	maxBytes := query.maxBytes
	if maxBytes == 0 {
		maxBytes = maxMatchBytes
	}
	size := 0
	for _, vaultPath := range paths {
		if err := ctx.Err(); errors.Is(err, context.DeadlineExceeded) {
			result.Truncated = true
			result.Warnings = append(result.Warnings, fmt.Sprintf("the query was stopped after %s; query one folder after the other", m.searchTimeout))
			break
		} else if err != nil {
			return nil, err
		}
		var properties Properties
		var invalid error
		err := m.engine.ReadHead(vaultPath, func(r io.Reader) (err error) {
			if properties, err = readProperties(r); errors.Is(err, errNotClosed) || errors.Is(err, errBadProperties) {
				invalid, err = err, nil // the file itself is fine
			}
			return err
		})
		var notMirrored *syncengine.NotMirroredError
		switch {
		case errors.Is(err, syncengine.ErrDamaged):
			absent = append(absent, vaultPath) // it is downloaded again, too
			continue
		case errors.As(err, &notMirrored):
			missing = append(missing, vaultPath)
			continue
		case err == os.ErrNotExist: // deleted since; a missing mirror is another error
			continue
		case err != nil:
			return nil, err
		case errors.Is(invalid, errNotClosed):
			notClosed = append(notClosed, vaultPath)
			continue
		case invalid != nil:
			bad = append(bad, vaultPath)
			continue
		}
		if !query.matches(properties) {
			continue
		}
		note := query.newNote(vaultPath, properties)
		if len(note.text) > maxBytes { // nothing else would ever get past it
			note = QueryNote{Path: vaultPath, text: vaultPath + "\n  (too large to show; use fields)"}
		}
		if size += len(note.text) + 1; len(result.Notes) == query.limit || size > maxBytes {
			result.Truncated = true
			break
		}
		result.Notes = append(result.Notes, note)
	}

	for _, group := range []struct {
		paths []string
		why   string
	}{
		{missing, notDownloaded + seeStatus},
		{absent, notThere},
		{notClosed, fmt.Sprintf("left out, because their first line is --- but no other line --- follows within %d KiB, so it is not known whether they match", maxFrontmatter>>10)},
		{bad, "left out, because the YAML of their properties is not valid, so it is not known whether they match"},
	} {
		if len(group.paths) != 0 {
			result.Warnings = append(result.Warnings, group.why+": "+firstNames(group.paths))
		}
	}
	if result.Truncated {
		result.Hint = "There can be more than this. Narrow the query with folder, glob or more conditions, or return fewer properties with field."
		if query.limit < maxMatches {
			result.Hint += " limit=N returns up to 1000 notes."
		}
	}
	return result, nil
}
