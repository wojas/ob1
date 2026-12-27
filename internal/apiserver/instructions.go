package apiserver

import (
	_ "embed"
	"strings"
)

// agentInstructions is the reply to GET /api without a write limit. doc/safe-notes-api-agent-guide.md is
// a copy of it; a test checks that they are the same.
//
//go:embed instructions.md
var agentInstructions string

// instructions returns the reply to GET /api. A write limit is stated below the title.
func instructions(limit WriteLimit) string {
	if !limit.ReadOnly() && len(limit.Folders()) == 0 {
		return agentInstructions
	}
	title, rest, _ := strings.Cut(agentInstructions, "\n\n")
	return title + "\n\n**" + limit.Sentence() + "** See \"What you may change\".\n\n" + rest
}
