package apiserver

import _ "embed"

// agentInstructions is the reply to GET /api. doc/safe-notes-api-agent-guide.md is
// a copy of it; a test checks that they are the same.
//
//go:embed instructions.md
var agentInstructions string
