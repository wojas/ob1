package gitjournal

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// maxMessagePaths is the number of paths that Message lists.
const maxMessagePaths = 20

// originReconcile is the Origin of changes that were found by comparing
// everything.
const originReconcile = "reconcile"

// Message builds a commit message from a list of changes: "sync: update a.md",
// "api: delete a.md" or "api: leave out a.md" for one change, otherwise "sync: 12
// files" with the first paths in the body. The first word is the Origin. If there
// are several, it has all of them and every line of the body has its own.
func Message(changes []Change) string {
	var origins []string
	for _, c := range changes {
		origins = append(origins, orDefault(c.Origin, "sync"))
	}
	slices.Sort(origins)
	origins = slices.Compact(origins)
	prefix := orDefault(strings.Join(origins, "+"), "sync") + ": "
	if len(changes) == 1 {
		return prefix + describe(changes[0]) + "\n"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s%d files\n", prefix, len(changes))
	for i, c := range changes {
		if i == 0 {
			b.WriteByte('\n')
		}
		if i == maxMessagePaths {
			fmt.Fprintf(&b, "and %d more\n", len(changes)-i)
			break
		}
		if len(origins) > 1 {
			b.WriteString(orDefault(c.Origin, "sync") + ": ")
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
	if c.Delete && c.LeftOut {
		return "leave out " + p
	}
	if c.Delete {
		return "delete " + p
	}
	return "update " + p
}
