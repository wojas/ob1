package mirrorjournal

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
)

const (
	// seenFileName is in .ob1 and not in the cache, which can be deleted.
	seenFileName = "git-journal.json"
	seenSchema   = 1
)

// seenBranch remembers in a file at which commit the branch was. If the branch, or the
// repository, is not there at a later start, it can be half restored, or on a disk that is
// not mounted. Without this, that would look like a new repository, and get a second history.
type seenBranch struct {
	file         string
	repo, branch string
}

type seenFile struct {
	SchemaVersion int            `json:"schema_version"`
	Branches      []seenAtCommit `json:"branches"`
}

type seenAtCommit struct {
	Repo   string `json:"repo"`
	Branch string `json:"branch"`
	Commit string `json:"commit"`
}

func (s seenBranch) load() (file seenFile, at int, err error) {
	body, err := os.ReadFile(s.file)
	if errors.Is(err, fs.ErrNotExist) {
		return seenFile{}, -1, nil
	}
	if err == nil {
		err = json.Unmarshal(body, &file)
	}
	if err == nil && file.SchemaVersion != seenSchema {
		err = fmt.Errorf("schema version %d is not known to this program", file.SchemaVersion)
	}
	if err != nil {
		return seenFile{}, -1, fmt.Errorf("read the record of the branch in %s: %w", s.file, err)
	}
	at = slices.IndexFunc(file.Branches, func(b seenAtCommit) bool { return b.Repo == s.repo && b.Branch == s.branch })
	return file, at, nil
}

// last returns the commit, or "" if the branch never had one.
func (s seenBranch) last() (string, error) {
	file, at, err := s.load()
	if err != nil || at < 0 {
		return "", err
	}
	return file.Branches[at].Commit, nil
}

func (s seenBranch) save(commit string) error {
	file, at, err := s.load()
	if err != nil {
		return err
	}
	if at < 0 {
		at = len(file.Branches)
		file.Branches = append(file.Branches, seenAtCommit{Repo: s.repo, Branch: s.branch})
	}
	if file.Branches[at].Commit == commit {
		return nil
	}
	file.Branches[at].Commit = commit
	file.SchemaVersion = seenSchema
	body, err := json.MarshalIndent(file, "", " ")
	if err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(s.file), seenFileName+".*.tmp") // with mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name()) // fails after the rename
	_, err = temp.Write(append(body, '\n'))
	if err == nil {
		err = temp.Sync()
	}
	if err := errors.Join(err, temp.Close()); err != nil {
		return err
	}
	return os.Rename(temp.Name(), s.file)
}
