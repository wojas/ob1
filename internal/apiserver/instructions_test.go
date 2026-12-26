package apiserver

import (
	"net/http"
	"os"
	"strings"
	"testing"
)

func TestGuideIsWhatTheAPIReturns(t *testing.T) {
	guide, err := os.ReadFile("../../doc/safe-notes-api-agent-guide.md")
	requireNoError(t, err)
	if string(guide) != agentInstructions {
		t.Fatal("copy internal/apiserver/instructions.md to doc/safe-notes-api-agent-guide.md")
	}
	h := newAPIHarness(t, nil)
	if resp := h.request(http.MethodGet, "/api", nil, testAPIToken); resp.body != agentInstructions || !strings.HasPrefix(resp.header.Get("Content-Type"), "text/markdown") {
		t.Fatalf("GET /api: %v %.200s", resp.header, resp.body)
	}
}
