package apiserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"golang.org/x/text/unicode/norm"

	"github.com/wojas/ob1/internal/syncengine"
)

// WriteLimit says which files the API may change. The zero value allows all.
type WriteLimit struct {
	readOnly bool
	folders  []string // without a slash at the end; empty for all
}

// NewWriteLimit returns the limit for --read-only and --write-path.
func NewWriteLimit(readOnly bool, folders []string) (WriteLimit, error) {
	if readOnly && len(folders) != 0 {
		return WriteLimit{}, errors.New("--read-only and --write-path cannot be combined")
	}
	limit := WriteLimit{readOnly: readOnly}
	for _, folder := range folders {
		name := strings.TrimRight(folder, "/")
		if err := syncengine.CheckPath(name); err != nil {
			return WriteLimit{}, fmt.Errorf("--write-path %q: %w; give the path of a folder in the vault, such as inbox or projects/agent", folder, err)
		}
		if !slices.Contains(limit.folders, name) {
			limit.folders = append(limit.folders, name)
		}
	}
	return limit, nil
}

// ReadOnly reports whether every change is refused.
func (l WriteLimit) ReadOnly() bool { return l.readOnly }

// Folders returns the folders that changes are limited to. It is empty if all changes
// are allowed, or none.
func (l WriteLimit) Folders() []string { return slices.Clone(l.folders) }

// Sentence describes the limit for people and agents.
func (l WriteLimit) Sentence() string {
	switch {
	case l.readOnly:
		return "This API is read-only by configuration: it refuses every change."
	case len(l.folders) != 0:
		return "This API is configured to only change files inside " + l.names() + "."
	}
	return "This API can change all files."
}

func (l WriteLimit) names() string {
	quoted := make([]string, len(l.folders))
	for i, folder := range l.folders {
		quoted[i] = `"` + folder + `/"`
	}
	return strings.Join(quoted, ", ")
}

// MarshalJSON returns "all", "none", or the list of folders.
func (l WriteLimit) MarshalJSON() ([]byte, error) {
	switch {
	case l.readOnly:
		return json.Marshal("none")
	case len(l.folders) != 0:
		return json.Marshal(l.folders)
	}
	return json.Marshal("all")
}

// Check returns an error unless all paths may be changed. As everywhere in the API,
// letter case matters and the Unicode form does not.
func (l WriteLimit) Check(paths ...string) error {
	if l.readOnly {
		return errHTTP(http.StatusForbidden, "the API is read-only", l.Sentence()+" Nothing was changed. Do not retry, and do not change the files in another way; tell the operator if a change is needed.")
	}
	if len(l.folders) == 0 {
		return nil
	}
	for _, path := range paths {
		if !slices.ContainsFunc(l.folders, func(folder string) bool {
			return strings.HasPrefix(norm.NFC.String(path), norm.NFC.String(folder)+"/")
		}) {
			return errHTTP(http.StatusForbidden, fmt.Sprintf("the API may not change %q", path), l.Sentence()+" Letter case matters. For a rename, both paths must be inside. Nothing was changed. Choose a path there, or tell the operator if this one has to be changed.")
		}
	}
	return nil
}
