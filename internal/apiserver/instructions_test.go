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

	if !strings.Contains(agentInstructions, "\n## What you may change\n") {
		t.Fatal("the text about the limit names a section that does not exist")
	}
	for _, readOnly := range []bool{true, false} {
		if readOnly {
			h.limitWrites(true)
		} else {
			h.limitWrites(false, "in", "projects/agent")
		}
		sentence := h.manager.WriteLimit().Sentence()
		body := h.request(http.MethodGet, "/api", nil, testAPIToken).body
		lines := strings.Split(body, "\n")
		if !strings.HasPrefix(lines[0], "# ") || !strings.Contains(lines[2], sentence) {
			t.Fatalf("no %q near the top: %.300s", sentence, body)
		}
		// Nothing else is different.
		if strings.Join(append(lines[:2:2], lines[4:]...), "\n") != agentInstructions {
			t.Fatalf("GET /api: %s", body)
		}
	}
}
