package gitjournal

import (
	"fmt"
	"strings"
)

// CheckPath rejects anything that is not a plain, slash-separated, relative
// path, and any path that has a segment named .git or .ob1.
func CheckPath(p string) error {
	for seg := range strings.SplitSeq(p, "/") {
		if err := checkSegment(seg); err != nil {
			return fmt.Errorf("%w %q: %w", ErrInvalidPath, p, err)
		}
	}
	return nil
}

func checkSegment(seg string) error {
	switch {
	case seg == "":
		return fmt.Errorf("empty segment")
	case seg == "." || seg == "..":
		return fmt.Errorf("segment %q", seg)
	case strings.ContainsAny(seg, "\\\x00"):
		return fmt.Errorf("backslash or NUL")
	case isReserved(seg):
		return fmt.Errorf("reserved name %q", seg)
	}
	return nil
}

// isReserved reports whether a filesystem could take seg for .git or .ob1.
// Besides letter case, this covers the aliases that git itself refuses: code
// points that HFS+ ignores, trailing dots and spaces, streams and short names
// on NTFS. Servers reject a push that contains such names for .git, and that
// could never be repaired on a branch that only moves forward.
func isReserved(seg string) bool {
	seg = strings.Map(func(r rune) rune {
		switch {
		case r >= 0x200c && r <= 0x200f, r >= 0x202a && r <= 0x202e,
			r >= 0x206a && r <= 0x206f, r == 0xfeff:
			return -1
		}
		return r
	}, seg)
	seg, _, _ = strings.Cut(seg, ":")
	switch strings.ToLower(strings.TrimRight(seg, ". ")) {
	case ".git", "git~1", ".ob1":
		return true
	}
	return false
}
