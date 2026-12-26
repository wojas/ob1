package gitjournal

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

// maxMessagePaths is the number of paths that Message lists.
const maxMessagePaths = 20

// Message builds a commit message from a list of changes: "sync: update a.md"
// or "sync: delete a.md" for one change, otherwise "sync: 12 files" with the
// first paths in the body.
func Message(changes []Change) string {
	if len(changes) == 1 {
		return "sync: " + describe(changes[0]) + "\n"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "sync: %d files\n", len(changes))
	for i, c := range changes {
		if i == 0 {
			b.WriteByte('\n')
		}
		if i == maxMessagePaths {
			fmt.Fprintf(&b, "and %d more\n", len(changes)-i)
			break
		}
		b.WriteString(describe(c) + "\n")
	}
	return b.String()
}

func describe(c Change) string {
	p := c.Path
	if strings.ContainsFunc(p, unicode.IsControl) {
		p = strconv.Quote(p)
	}
	if c.Delete {
		return "delete " + p
	}
	return "update " + p
}
