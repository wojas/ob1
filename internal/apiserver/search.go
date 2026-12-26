package apiserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

type RipgrepMatch struct {
	Path   string `json:"path"`
	Line   int    `json:"line"`
	Column int    `json:"column"`
	Text   string `json:"text"`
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

	// Ignore files around the mirror are none of its business.
	args := []string{"--json", "--no-ignore-parent", "--glob", "*.md"}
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

	if err := s.manager.Searchable(); err != nil {
		writeHTTPError(w, err)
		return
	}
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

func boolParam(values url.Values, key string) bool {
	value := strings.ToLower(strings.TrimSpace(values.Get(key)))
	return value == "1" || value == "true" || value == "yes"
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
