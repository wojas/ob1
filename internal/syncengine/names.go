package syncengine

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"strings"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"github.com/wojas/ob1/internal/vaultstore"
)

// Reasons why CheckPath refuses a path.
var (
	ErrPathSyntax  = errors.New("path is absolute, or contains a backslash or NUL byte")
	ErrPathSegment = errors.New("path has an empty, '.' or '..' segment")
	ErrPathState   = errors.New("path has a .ob1 segment")
)

// CheckPath reports whether a vault path may be mirrored and written.
func CheckPath(vaultPath string) error {
	if strings.Contains(vaultPath, "\\") || strings.ContainsRune(vaultPath, 0) || path.IsAbs(vaultPath) {
		return ErrPathSyntax
	}
	for _, part := range strings.Split(vaultPath, "/") {
		if part == "" || part == "." || part == ".." {
			return ErrPathSegment
		}
	}
	if vaultstore.IsStatePath(vaultPath) {
		return ErrPathState
	}
	return nil
}

// NameRules says which different names a filesystem takes for the same file.
type NameRules struct {
	FoldsCase    bool // note.md is Note.md
	FoldsUnicode bool // é is e followed by a combining accent
}

// key returns the same string for all vault paths that share one local name.
func (r NameRules) key(vaultPath string) string {
	if r.FoldsUnicode {
		vaultPath = norm.NFC.String(vaultPath)
	}
	if r.FoldsCase {
		vaultPath = cases.Fold().String(vaultPath)
		if r.FoldsUnicode {
			vaultPath = norm.NFC.String(vaultPath)
		}
	}
	return vaultPath
}

// probeNameRules finds out by creating a file in dir.
func probeNameRules(dir *os.Root) (NameRules, error) {
	name := tempName("probe") + "-a\u00e9"
	file, err := dir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, filePerm)
	if err != nil {
		return NameRules{}, fmt.Errorf("probe file names: %w", err)
	}
	defer dir.Remove(name)
	if err := file.Close(); err != nil {
		return NameRules{}, fmt.Errorf("probe file names: %w", err)
	}

	finds := func(suffix string) bool {
		_, err := dir.Lstat(strings.TrimSuffix(name, "a\u00e9") + suffix)
		return err == nil
	}
	return NameRules{FoldsCase: finds("A\u00e9"), FoldsUnicode: finds("ae\u0301")}, nil
}

func tempName(purpose string) string {
	var random [8]byte
	_, _ = rand.Read(random[:]) // never fails
	return ".ob1-" + purpose + "-" + hex.EncodeToString(random[:])
}

// parents returns the parent folders of a path, outermost first.
func parents(vaultPath string) []string {
	var out []string
	for i, c := range vaultPath {
		if c == '/' {
			out = append(out, vaultPath[:i])
		}
	}
	return out
}
